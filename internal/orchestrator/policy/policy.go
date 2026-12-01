// Package policy decides worker permission requests against MuniBot's
// default-deny rules. Adapters propose operations; this package grants or
// refuses them. Unknown operations, missing IDs, expired requests, and
// unrecognized policy values all fail closed. See docs/specs/orchestration.md
// (dispatch and permission policy) and docs/specs/workers.md.
//
// This package is a policy gate, not an isolation boundary. Shell command
// forms are screened lexically, so the sandbox (#44) with its filesystem,
// process, and network controls remains the real enforcement boundary.
//
// Local Git resources have the form "<absolute checkout> refs/heads/<task
// branch>". Shell resources are a single simple command line.
package policy

import (
	"log/slog"
	"net"
	"net/url"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

// Operation is the normalized category of a worker permission request.
type Operation string

const (
	OpFileRead       Operation = "file.read"
	OpFileWrite      Operation = "file.write"
	OpShellExec      Operation = "shell.exec"
	OpNetworkConnect Operation = "network.connect"
	OpGitLocalWrite  Operation = "git.local_write"
	OpGitRemoteWrite Operation = "git.remote_write"
	OpSecretRead     Operation = "secret.read"
	OpConfigWrite    Operation = "config.write"
)

// Verdict is the policy outcome. Ask means a human decision is required. No
// approval channel exists for worker permissions yet, so Ask is refused.
type Verdict string

const (
	VerdictAllow Verdict = "allow"
	VerdictDeny  Verdict = "deny"
	VerdictAsk   Verdict = "ask"
)

// Decision is an auditable policy result. Resource text is intentionally not
// copied here because it can contain command arguments or tokens. The caller
// persists the decision keyed by AuditKey, which is idempotent per attempt and
// request.
type Decision struct {
	AuditKey  string
	Operation Operation
	Verdict   Verdict
	Required  bool
	Reason    string
}

// WorkerDecision maps the verdict to the adapter contract. Only an explicit
// allow is granted; ask and deny both refuse.
func (d Decision) WorkerDecision() workers.PermissionDecision {
	if d.Verdict == VerdictAllow {
		return workers.PermissionAllow
	}
	return workers.PermissionDeny
}

// FailsAttempt reports whether a refusal must fail the attempt. Optional
// refusals may let the session continue.
func (d Decision) FailsAttempt() bool {
	return d.Verdict != VerdictAllow && d.Required
}

// ProjectPolicy holds trusted, operator-configured rules. Plans cannot widen
// it. Path patterns accept a trailing "/" for a subtree, a "dir/**" subtree,
// a path.Match glob, or an exact path. Protected-path matching is
// case-insensitive.
type ProjectPolicy struct {
	// ProtectedPaths adds project CI or policy paths to the built-in set.
	ProtectedPaths []string
	// AllowedProtectedPaths opts protected paths (built-in or configured) in
	// for writes. Protected paths are denied without a matching entry.
	AllowedProtectedPaths []string
	// AllowedNetworkHosts lists exact hosts, IP literals, or "*.suffix"
	// wildcards. IP literals match only exact entries.
	AllowedNetworkHosts []string
	// AllowedShellCommands lists command forms as whitespace-separated token
	// prefixes, for example "go test" or "gofmt -l". Remaining arguments are
	// still screened.
	AllowedShellCommands []string
}

// TaskScope is the authorized boundary of one attempt.
type TaskScope struct {
	AttemptID string
	// WorktreeRoot is the absolute path of the task checkout.
	WorktreeRoot string
	// OwnedPaths uses the orchestration format: a trailing "/" is a subtree,
	// otherwise the entry names one file.
	OwnedPaths []string
	// TaskBranch is the short name of the attempt's task branch, for example
	// "munibot/task/<job-id>/<task-id>". It is the only ref a delegated worker
	// may write locally. Local Git resources name the checkout and full ref.
	TaskBranch string
}

// Request is one permission proposal with the context needed to decide it.
type Request struct {
	Permission workers.PermissionRequest
	Policy     workers.PolicyContext
	Task       TaskScope
	Project    ProjectPolicy
	// Now is the evaluation time, used for expiry checks.
	Now time.Time
}

// Evaluator decides requests and logs each decision without the resource.
type Evaluator struct {
	// Logger defaults to slog.Default when nil.
	Logger *slog.Logger
}

// Evaluate returns a decision for req. It grants nothing outside the rules
// below.
func (e Evaluator) Evaluate(req Request) Decision {
	d := evaluate(req)
	logger := e.Logger
	if logger == nil {
		logger = slog.Default()
	}
	logger.Info("worker permission decided",
		slog.String("audit_key", d.AuditKey),
		slog.String("operation", string(d.Operation)),
		slog.String("verdict", string(d.Verdict)),
		slog.Bool("required", d.Required),
		slog.String("reason", d.Reason),
	)
	return d
}

func evaluate(req Request) Decision {
	d := Decision{
		AuditKey: req.Task.AttemptID + ":" + req.Permission.ID,
		Required: req.Permission.Required,
	}
	if req.Permission.ID == "" {
		return refusal(d, "", "missing request ID")
	}
	if req.Task.AttemptID == "" {
		return refusal(d, "", "missing attempt ID")
	}
	switch req.Policy.Role {
	case workers.RoleManager, workers.RoleDelegated:
	default:
		return refusal(d, "", "unrecognized session role")
	}
	switch req.Policy.ApprovalMode {
	case "", workers.ApprovalNone, workers.ApprovalPlan, workers.ApprovalPlanAndPublish:
	default:
		return refusal(d, "", "unrecognized approval mode")
	}
	if req.Now.IsZero() {
		return refusal(d, "", "evaluation time unavailable")
	}
	if !req.Permission.ExpiresAt.IsZero() && !req.Now.Before(req.Permission.ExpiresAt) {
		return refusal(d, "", "permission request expired")
	}

	op, ok := parseOperation(req.Permission.Operation)
	if !ok {
		return refusal(d, "", "unknown operation")
	}
	res := req.Permission.Resource
	var r verdict
	switch op {
	case OpFileRead:
		r = checkFileRead(req, res)
	case OpFileWrite:
		r = checkFileWrite(req, res)
	case OpShellExec:
		r = checkShell(req, res)
	case OpNetworkConnect:
		r = checkNetwork(req, res)
	case OpGitLocalWrite:
		r = checkGitLocalWrite(req, res)
	case OpGitRemoteWrite:
		r = refuse("remote Git writes are never permitted to workers")
	case OpSecretRead:
		r = refuse("secret reads are never permitted")
	case OpConfigWrite:
		r = refuse("global or system configuration writes are never permitted")
	default:
		r = refuse("unhandled operation")
	}
	d.Operation = op
	d.Verdict = r.v
	d.Reason = r.reason
	return d
}

// verdict is an internal result of one rule check.
type verdict struct {
	v      Verdict
	reason string
}

func refusal(d Decision, op Operation, reason string) Decision {
	d.Operation = op
	d.Verdict = VerdictDeny
	d.Reason = reason
	return d
}

func allow(reason string) verdict  { return verdict{VerdictAllow, reason} }
func refuse(reason string) verdict { return verdict{VerdictDeny, reason} }
func ask(reason string) verdict    { return verdict{VerdictAsk, reason} }

func parseOperation(s string) (Operation, bool) {
	switch op := Operation(s); op {
	case OpFileRead, OpFileWrite, OpShellExec, OpNetworkConnect, OpGitLocalWrite,
		OpGitRemoteWrite, OpSecretRead, OpConfigWrite:
		return op, true
	}
	return "", false
}

func checkFileRead(req Request, resource string) verdict {
	p, err := resolveInWorktree(req.Task.WorktreeRoot, resource)
	if err != nil {
		return refuse("read outside worktree refused: " + err.Error())
	}
	for _, rel := range p.paths() {
		if hasGitComponent(rel) {
			return refuse("reads of Git internals are refused")
		}
		if isSecretLike(rel) {
			return refuse("secret-like file read refused")
		}
	}
	return allow("read inside worktree")
}

func checkFileWrite(req Request, resource string) verdict {
	if req.Policy.Role != workers.RoleDelegated {
		return refuse("planner and reviewer sessions are read-only")
	}
	p, err := resolveInWorktree(req.Task.WorktreeRoot, resource)
	if err != nil {
		return refuse("write outside worktree refused: " + err.Error())
	}
	// Ownership and protection apply to the alias and the resolved target, so
	// an in-worktree symlink cannot launder a write into an unowned or
	// protected path.
	for _, rel := range p.paths() {
		if hasGitComponent(rel) {
			return refuse("writes to Git internals are refused")
		}
		if isProtected(rel, req.Project.ProtectedPaths) && !permitted(rel, req.Project.AllowedProtectedPaths) {
			return refuse("protected path (CI or project policy) is not opted in")
		}
		if !ownedBy(rel, req.Task.OwnedPaths) {
			return refuse("write outside owned paths")
		}
	}
	return allow("write to owned path")
}

// checkGitLocalWrite requires the resource "<checkout> <full ref>", where the
// checkout is the assigned worktree and the ref is refs/heads/<task branch>.
func checkGitLocalWrite(req Request, resource string) verdict {
	if req.Policy.Role != workers.RoleDelegated {
		return refuse("planner and reviewer sessions cannot write Git refs")
	}
	fields := strings.Fields(resource)
	if len(fields) != 2 {
		return refuse("local Git write must name the checkout and the full task ref")
	}
	if !filepath.IsAbs(fields[0]) || filepath.Clean(fields[0]) != filepath.Clean(req.Task.WorktreeRoot) {
		return refuse("local Git write is not for the assigned checkout")
	}
	if !validTaskBranch(req.Task.TaskBranch) || fields[1] != "refs/heads/"+req.Task.TaskBranch {
		return refuse("local Git writes are limited to the assigned task ref")
	}
	return allow("local write to assigned task ref")
}

// validTaskBranch accepts only munibot task branch names with no ref-unsafe
// components.
func validTaskBranch(name string) bool {
	if !strings.HasPrefix(name, "munibot/task/") || strings.HasSuffix(name, "/") || strings.HasSuffix(name, ".lock") {
		return false
	}
	if strings.Contains(name, "..") || strings.Contains(name, "//") {
		return false
	}
	for _, r := range name {
		if r <= ' ' || r == 0x7f || strings.ContainsRune("~^:?*[\\", r) {
			return false
		}
	}
	return true
}

func checkNetwork(req Request, target string) verdict {
	host, ok := hostOf(target)
	if !ok {
		return refuse("network target unparseable")
	}
	if !hostAllowed(host, req.Project.AllowedNetworkHosts) {
		return refuse("network host not in project allowlist")
	}
	return allow("host in project allowlist")
}

func checkShell(req Request, command string) verdict {
	argv, ok := splitSimpleCommand(command)
	if !ok {
		return refuse("ambiguous shell syntax refused")
	}
	exe := argv[0]
	switch {
	case strings.ContainsRune(exe, '='):
		return refuse("environment assignments are refused")
	case strings.Contains(exe, "/"):
		return refuse("executables by path are refused")
	case destructiveCommands[exe] || hasAnyArg(argv[1:], destructiveArgs):
		return ask("destructive command requires approval")
	case networkCommands[exe]:
		return refuse("network tools require a network permission")
	case exe == "git":
		return refuse("git operations use Git permissions")
	case hasAnyArg(argv[1:], escapeFlags):
		return refuse("flags that run other programs or change directory are refused")
	}
	for _, arg := range argv[1:] {
		if strings.HasPrefix(arg, "~") || hasParentComponent(arg) {
			return refuse("argument may reference outside the worktree")
		}
		if strings.HasPrefix(arg, "/") {
			if _, err := resolveInWorktree(req.Task.WorktreeRoot, arg); err != nil {
				return refuse("absolute argument outside worktree")
			}
		}
	}
	if !matchesCommandForm(argv, req.Project.AllowedShellCommands) {
		return refuse("command form not in project allowlist")
	}
	return allow("allowlisted command form")
}

// matchesCommandForm reports whether argv begins with the tokens of an
// allowlisted form. Malformed forms never match.
func matchesCommandForm(argv []string, forms []string) bool {
	for _, form := range forms {
		tokens, ok := splitSimpleCommand(form)
		if !ok || len(tokens) > len(argv) || strings.ContainsRune(tokens[0], '=') {
			continue
		}
		if slices.Equal(tokens, argv[:len(tokens)]) {
			return true
		}
	}
	return false
}

func hasAnyArg(args []string, set []string) bool {
	for _, arg := range args {
		for _, flag := range set {
			if arg == flag || strings.HasPrefix(arg, flag+"=") {
				return true
			}
		}
	}
	return false
}

// escapeFlags let a permitted tool run another program or change directory.
var escapeFlags = []string{"-exec", "--exec", "-toolexec", "--toolexec", "-overlay", "-modfile", "-C", "--upload-pack"}

// destructiveArgs mark forms that discard or rewrite data.
var destructiveArgs = []string{"-rf", "-fr", "--force", "--hard", "-delete", "--delete"}

// destructiveCommands always need a human decision, never inference.
var destructiveCommands = map[string]bool{
	"rm": true, "rmdir": true, "dd": true, "mkfs": true, "chmod": true,
	"chown": true, "sudo": true, "shutdown": true, "reboot": true, "kill": true,
	"pkill": true, "mv": true,
}

// networkCommands can reach the network regardless of their arguments.
var networkCommands = map[string]bool{
	"curl": true, "wget": true, "ssh": true, "scp": true, "sftp": true,
	"nc": true, "ncat": true, "telnet": true, "ftp": true, "rsync": true,
}

// splitSimpleCommand accepts only whitespace-separated words without quoting,
// expansion, or control operators, so the policy sees exactly what would run.
func splitSimpleCommand(command string) ([]string, bool) {
	if strings.ContainsAny(command, "\"'`$;&|<>()\\\n\r\t{}*?[]!#") {
		return nil, false
	}
	fields := strings.Fields(command)
	return fields, len(fields) > 0
}

// hostOf extracts a lowercase host from a URL, host:port, bracketed IPv6, or
// a bare host or IPv6 literal. It reports false for malformed targets.
func hostOf(target string) (string, bool) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", false
	}
	var host string
	switch {
	case strings.Contains(target, "://"):
		u, err := url.Parse(target)
		if err != nil || u.User != nil {
			return "", false
		}
		host = u.Hostname()
	case strings.HasPrefix(target, "[") || strings.Count(target, ":") == 1:
		h, _, err := net.SplitHostPort(target)
		if err != nil {
			return "", false
		}
		host = h
	default:
		// A bare hostname, or an unbracketed IPv6 literal (several colons).
		host = target
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || strings.ContainsAny(host, "/@% \t\r\n\\") {
		return "", false
	}
	return host, true
}

// hostAllowed matches an exact host or IP literal, or a "*.suffix" wildcard for
// subdomains only. IP literals never match wildcards.
func hostAllowed(host string, allowed []string) bool {
	ip := net.ParseIP(host)
	for _, entry := range allowed {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		if ip != nil {
			if entryIP := net.ParseIP(entry); entryIP != nil && entryIP.Equal(ip) {
				return true
			}
			continue
		}
		if suffix, ok := strings.CutPrefix(entry, "*."); ok {
			if suffix != "" && !strings.ContainsAny(suffix, "*") && strings.HasSuffix(host, "."+suffix) {
				return true
			}
			continue
		}
		if !strings.ContainsAny(entry, "*") && host == entry {
			return true
		}
	}
	return false
}

// protectedDirs and protectedFiles are built-in CI configuration that workers
// may not write unless the project opts in. Matching is case-insensitive.
var protectedDirs = []string{".github/workflows", ".circleci", ".buildkite"}

var protectedFiles = map[string]bool{
	".gitlab-ci.yml":      true,
	".travis.yml":         true,
	"azure-pipelines.yml": true,
	"jenkinsfile":         true,
}

// isProtected reports whether rel matches built-in CI configuration or a
// project-configured protected pattern.
func isProtected(rel string, projectPatterns []string) bool {
	lower := strings.ToLower(rel)
	for _, dir := range protectedDirs {
		if lower == dir || strings.HasPrefix(lower, dir+"/") {
			return true
		}
	}
	if protectedFiles[path.Base(lower)] {
		return true
	}
	return permitted(rel, projectPatterns)
}

// permitted reports whether rel matches any pattern, case-insensitively.
// Supported patterns: a trailing "/" or "/**" for a subtree, a path.Match glob,
// or an exact path.
func permitted(rel string, patterns []string) bool {
	lower := strings.ToLower(rel)
	for _, pattern := range patterns {
		pattern = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(pattern), "./"))
		if pattern == "" {
			continue
		}
		if dir, ok := strings.CutSuffix(pattern, "/**"); ok {
			pattern = dir + "/"
		}
		if strings.HasSuffix(pattern, "/") {
			if lower == strings.TrimSuffix(pattern, "/") || strings.HasPrefix(lower, pattern) {
				return true
			}
			continue
		}
		if strings.ContainsAny(pattern, "*?[") {
			if ok, err := path.Match(pattern, lower); err == nil && ok {
				return true
			}
			continue
		}
		if lower == pattern {
			return true
		}
	}
	return false
}

// isSecretLike is a conservative name check for credential files.
func isSecretLike(rel string) bool {
	base := strings.ToLower(path.Base(rel))
	if strings.HasPrefix(base, ".env") || strings.HasPrefix(base, "id_") {
		return true
	}
	switch base {
	case ".netrc", ".npmrc", ".pypirc":
		return true
	}
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx"} {
		if strings.HasSuffix(base, ext) {
			return true
		}
	}
	return false
}

// ownedBy reports whether rel is inside one of the owned entries. A trailing
// "/" denotes a subtree; otherwise the entry names one file.
func ownedBy(rel string, entries []string) bool {
	for _, entry := range entries {
		if strings.HasSuffix(entry, "/") {
			dir := strings.TrimSuffix(entry, "/")
			if rel == dir || strings.HasPrefix(rel, dir+"/") {
				return true
			}
			continue
		}
		if rel == entry {
			return true
		}
	}
	return false
}
