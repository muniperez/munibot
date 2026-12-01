package config

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Route roles. Routes are configured per role.
const (
	RolePlanner     = "planner"
	RoleImplementer = "implementer"
	RoleReviewer    = "reviewer"
	RoleChat        = "chat"
)

// Roles lists the valid route roles.
var Roles = []string{RolePlanner, RoleImplementer, RoleReviewer, RoleChat}

// TransportACP is the preferred transport. Any other transport value names a
// provider-specific headless mode (lowercase letters, digits, "-" and "_").
const TransportACP = "acp"

const providerOpenCode = "opencode"

var (
	idPattern        = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)
	transportPattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9_-]*[a-z0-9])?$`)
)

// Account is one isolated provider account. Credentials live only in HomeDir
// (never in this file) and are mounted read-only into sandboxes at
// CredentialMount.
type Account struct {
	// ID is unique across all accounts and is what routes and attestations
	// reference.
	ID string `koanf:"id"`
	// Provider is a worker registry ID such as "claude" or "copilot".
	Provider string `koanf:"provider"`
	// Executable is the absolute path of the pinned provider CLI.
	Executable string `koanf:"executable"`
	// Version is the pinned CLI version; it must match the attested version.
	Version string `koanf:"version"`
	// HomeDir is the account's isolated host home/config directory (absolute).
	// Providers use it as Claude ConfigDir, Copilot Home, or per-account HOME.
	HomeDir string `koanf:"home_dir"`
	// CredentialMount is the absolute read-only mount target inside the sandbox.
	// Empty means the sandbox gets no credentials for this account.
	CredentialMount string `koanf:"credential_mount"`
	// Concurrency caps concurrent sessions for the account. Defaults to
	// workers.capacity.work.account.
	Concurrency int `koanf:"concurrency"`
}

// Attestation records that one provider, version, account and transport
// combination was verified on a date for the listed claims.
type Attestation struct {
	Provider  string `koanf:"provider"`
	Version   string `koanf:"version"`
	Account   string `koanf:"account"`
	Transport string `koanf:"transport"`
	// VerifiedAt is an RFC 3339 timestamp or a YYYY-MM-DD date.
	VerifiedAt string `koanf:"verified_at"`
	// Claims lists what was verified, such as "auth", "streaming" or "cancel".
	Claims []string `koanf:"claims"`
}

// VerifiedTime parses VerifiedAt. The zero time means it is invalid.
func (a Attestation) VerifiedTime() time.Time {
	if t, err := time.Parse(time.RFC3339, a.VerifiedAt); err == nil {
		return t
	}
	if t, err := time.Parse(time.DateOnly, a.VerifiedAt); err == nil {
		return t
	}
	return time.Time{}
}

// Candidate is one ordered route entry. Later candidates are explicit
// fallbacks; consumers must record which candidate was used and why, never
// fall back silently.
type Candidate struct {
	Provider  string `koanf:"provider"`
	Transport string `koanf:"transport"`
	Model     string `koanf:"model"`
	Account   string `koanf:"account"`
}

// OpenCodeModel explicitly maps a requested model that no native CLI covers to
// OpenCode. It is the only way OpenCode is selectable: OpenCode never appears
// in Candidate lists and is never a fallback for a native CLI.
type OpenCodeModel struct {
	// RequestedModel is the model a job asks for; it must not be a model
	// configured on any native route candidate.
	RequestedModel string `koanf:"requested_model"`
	Account        string `koanf:"account"`
	Transport      string `koanf:"transport"`
	// Model is the OpenCode-side model ID; defaults to RequestedModel.
	Model string `koanf:"model"`
}

// RoleRoutes maps each role to its ordered candidates.
type RoleRoutes struct {
	Planner     []Candidate `koanf:"planner"`
	Implementer []Candidate `koanf:"implementer"`
	Reviewer    []Candidate `koanf:"reviewer"`
	Chat        []Candidate `koanf:"chat"`
}

// For returns the candidates for a role, or nil for an unknown role.
func (r RoleRoutes) For(role string) []Candidate {
	switch role {
	case RolePlanner:
		return r.Planner
	case RoleImplementer:
		return r.Implementer
	case RoleReviewer:
		return r.Reviewer
	case RoleChat:
		return r.Chat
	}
	return nil
}

// Routes holds the workspace default routes and per-project overrides keyed by
// project name. An override replaces the default candidates for that role only.
type Routes struct {
	Default  RoleRoutes            `koanf:"default"`
	Projects map[string]RoleRoutes `koanf:"projects"`
	// ReviewerDistinctProvider asks routing to prefer a reviewer candidate whose
	// provider differs from the implementer's (default true).
	ReviewerDistinctProvider bool `koanf:"reviewer_distinct_provider"`
	// OpenCodeModels maps uncovered requested models to OpenCode accounts.
	OpenCodeModels []OpenCodeModel `koanf:"opencode_models"`
}

// OpenCodeFor returns the OpenCode mapping for a requested model, if any.
func (r Routes) OpenCodeFor(model string) (OpenCodeModel, bool) {
	for _, m := range r.OpenCodeModels {
		if m.RequestedModel == model {
			if m.Model == "" {
				m.Model = m.RequestedModel
			}
			return m, true
		}
	}
	return OpenCodeModel{}, false
}

// Configured reports whether any route is defined.
func (r Routes) Configured() bool {
	if len(r.Projects) > 0 || len(r.OpenCodeModels) > 0 {
		return true
	}
	for _, role := range Roles {
		if len(r.Default.For(role)) > 0 {
			return true
		}
	}
	return false
}

// For returns the ordered candidates for a project and role. The project
// override wins when it defines the role; otherwise the workspace default.
func (r Routes) For(project, role string) []Candidate {
	if o, ok := r.Projects[project]; ok {
		if c := o.For(role); len(c) > 0 {
			return c
		}
	}
	return r.Default.For(role)
}

// Account returns the account with the given ID.
func (w Workers) Account(id string) (Account, bool) {
	for _, a := range w.Accounts {
		if a.ID == id {
			return a, true
		}
	}
	return Account{}, false
}

// Attested reports whether the combination has an attestation. Unattested
// combinations must not be selected.
func (w Workers) Attested(provider, version, account, transport string) bool {
	for _, a := range w.Attestations {
		if a.Provider == provider && a.Version == version && a.Account == account && a.Transport == transport {
			return true
		}
	}
	return false
}

// AttestedCandidate reports whether the candidate's account exists with the
// candidate's provider and the combination is attested at the account's pinned
// version.
func (w Workers) AttestedCandidate(c Candidate) bool {
	a, ok := w.Account(c.Account)
	return ok && a.Provider == c.Provider && w.Attested(a.Provider, a.Version, a.ID, c.Transport)
}

func applyWorkerDefaults(c *Config) {
	for i := range c.Workers.Accounts {
		if c.Workers.Accounts[i].Concurrency == 0 {
			c.Workers.Accounts[i].Concurrency = c.Workers.Capacity.Work.Account
		}
	}
}

func (v *validator) workerConfig(w Workers, projects []Project) {
	enabled := map[string]bool{}
	for _, name := range w.Enabled {
		enabled[name] = true
	}

	accounts := map[string]Account{}
	var homes []accountHome
	for i, a := range w.Accounts {
		path := fmt.Sprintf("workers.accounts[%d]", i)
		if !idPattern.MatchString(a.ID) {
			v.add(path+".id", "must be a lowercase identifier")
		} else {
			if _, dup := accounts[a.ID]; dup {
				v.add(path+".id", "duplicates an earlier account id")
			}
			accounts[a.ID] = a
		}
		switch {
		case !knownProviders[a.Provider]:
			v.add(path+".provider", "unknown provider")
		case !enabled[a.Provider]:
			v.add(path+".provider", "provider is not in workers.enabled")
		}
		v.cleanAbsPath(path+".executable", a.Executable, false)
		v.nonEmpty(path+".version", a.Version)
		v.cleanAbsPath(path+".home_dir", a.HomeDir, false)
		if a.HomeDir != "" {
			h := accountHome{index: i, clean: filepath.Clean(a.HomeDir)}
			h.real = h.clean
			if real, err := filepath.EvalSymlinks(h.clean); err == nil {
				h.real = real
			}
			for _, other := range homes {
				if pathsOverlap(h.clean, other.clean) || pathsOverlap(h.real, other.real) {
					v.add(path+".home_dir", "must be isolated; it is, contains, or is inside another account's home (accounts[%d])", other.index)
					break
				}
			}
			homes = append(homes, h)
		}
		if a.CredentialMount != "" {
			v.cleanAbsPath(path+".credential_mount", a.CredentialMount, true)
		}
		if a.Concurrency < 1 {
			v.add(path+".concurrency", "must be at least 1")
		}
	}

	attested := map[string]bool{}
	for i, at := range w.Attestations {
		path := fmt.Sprintf("workers.attestations[%d]", i)
		a, ok := accounts[at.Account]
		switch {
		case !ok:
			v.add(path+".account", "references an unknown account")
		case a.Provider != at.Provider:
			v.add(path+".provider", "does not match the referenced account's provider")
		case a.Version != at.Version:
			v.add(path+".version", "does not match the referenced account's pinned version")
		}
		if !transportPattern.MatchString(at.Transport) {
			v.add(path+".transport", "must be %q or a headless mode name", TransportACP)
		}
		if at.VerifiedTime().IsZero() {
			v.add(path+".verified_at", "must be an RFC 3339 timestamp or YYYY-MM-DD date")
		}
		if len(at.Claims) == 0 {
			v.add(path+".claims", "must list at least one verified claim")
		}
		for j, claim := range at.Claims {
			if strings.TrimSpace(claim) == "" {
				v.add(fmt.Sprintf("%s.claims[%d]", path, j), "must not be empty")
			}
		}
		key := strings.Join([]string{at.Provider, at.Version, at.Account, at.Transport}, "\x00")
		if attested[key] {
			v.add(path, "duplicates an attestation for the same provider, version, account and transport")
		}
		attested[key] = true
	}

	v.routes(w, projects)
}

func (v *validator) routes(w Workers, projects []Project) {
	r := w.Routes
	if !r.Configured() {
		return
	}
	for _, role := range []string{RolePlanner, RoleImplementer, RoleReviewer} {
		if len(r.Default.For(role)) == 0 {
			v.add("workers.routes.default."+role, "is required when routes are configured")
		}
	}
	v.roleRoutes("workers.routes.default", w, r.Default)
	native := map[string]bool{}
	collect := func(rr RoleRoutes) {
		for _, role := range Roles {
			for _, c := range rr.For(role) {
				native[c.Model] = true
			}
		}
	}
	collect(r.Default)
	for _, o := range r.Projects {
		collect(o)
	}
	v.openCodeModels(w, native)
	known := map[string]bool{}
	for _, p := range projects {
		known[p.Name] = true
	}
	for name, o := range r.Projects {
		if !known[name] {
			v.add("workers.routes.projects."+name, "is not a configured project name")
		}
		v.roleRoutes("workers.routes.projects."+name, w, o)
	}
}

func (v *validator) openCodeModels(w Workers, native map[string]bool) {
	seen := map[string]bool{}
	for i, m := range w.Routes.OpenCodeModels {
		p := fmt.Sprintf("workers.routes.opencode_models[%d]", i)
		v.nonEmpty(p+".requested_model", m.RequestedModel)
		if seen[m.RequestedModel] {
			v.add(p+".requested_model", "duplicates an earlier mapping")
		}
		seen[m.RequestedModel] = true
		if native[m.RequestedModel] {
			v.add(p+".requested_model", "is covered by a native route; OpenCode is only for uncovered models")
		}
		if m.Model != "" && native[m.Model] {
			v.add(p+".model", "is covered by a native route; OpenCode is only for uncovered models")
		}
		if !transportPattern.MatchString(m.Transport) {
			v.add(p+".transport", "must be %q or a headless mode name", TransportACP)
		}
		a, ok := w.Account(m.Account)
		switch {
		case !ok:
			v.add(p+".account", "references an unknown account")
		case a.Provider != providerOpenCode:
			v.add(p+".account", "must reference an opencode account")
		case !w.Attested(a.Provider, a.Version, a.ID, m.Transport):
			v.add(p, "provider, version, account and transport are not attested; add a workers.attestations entry")
		}
	}
}

func (v *validator) roleRoutes(path string, w Workers, rr RoleRoutes) {
	for _, role := range Roles {
		for i, c := range rr.For(role) {
			p := fmt.Sprintf("%s.%s[%d]", path, role, i)
			v.nonEmpty(p+".model", c.Model)
			if !transportPattern.MatchString(c.Transport) {
				v.add(p+".transport", "must be %q or a headless mode name", TransportACP)
			}
			a, ok := w.Account(c.Account)
			switch {
			case !ok:
				v.add(p+".account", "references an unknown account")
			case a.Provider != c.Provider:
				v.add(p+".provider", "does not match the referenced account's provider")
			case !w.AttestedCandidate(c):
				v.add(p, "provider, version, account and transport are not attested; add a workers.attestations entry")
			}
			if c.Provider == providerOpenCode {
				v.add(p+".provider", "opencode cannot be a route candidate; map the model under workers.routes.opencode_models")
			}
		}
	}
}

// cleanAbsPath requires a clean absolute path (no "..", ".", doubled or
// trailing separators). Mount targets must also not be the filesystem root.
func (v *validator) cleanAbsPath(path, value string, notRoot bool) {
	switch {
	case value == "":
		v.add(path, "is required")
	case !filepath.IsAbs(value):
		v.add(path, "must be an absolute path")
	case filepath.Clean(value) != value:
		v.add(path, "must be a clean path without \"..\", \".\", or repeated or trailing separators")
	case notRoot && value == string(filepath.Separator):
		v.add(path, "must not be the filesystem root")
	}
}

// accountHome is a validated account home_dir, lexically clean and with
// symlinks resolved when it exists.
type accountHome struct {
	index       int
	clean, real string
}

// pathsOverlap reports whether a and b are the same directory or one
// contains the other.
func pathsOverlap(a, b string) bool { return within(a, b) || within(b, a) }

func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
