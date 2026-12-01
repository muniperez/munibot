// Package policy decides worker permission requests against MuniBot's
// default-deny rules. Adapters propose operations; this package grants or
// refuses them. Unknown operations, missing IDs, expired requests, and
// unrecognized policy values all fail closed. See docs/specs/orchestration.md
// (dispatch and permission policy) and docs/specs/workers.md.
package policy

import (
	"log/slog"
	"net/url"
	"path"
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

// ProjectPolicy holds trusted, operator-configured opt-ins. Plans cannot
// widen it.
type ProjectPolicy struct {
	// AllowedProtectedPaths opts in CI configuration paths for writes, using
	// the owned-path grammar.
	AllowedProtectedPaths []string
	// AllowedNetworkHosts lists exact hosts or "*.suffix" wildcards.
	AllowedNetworkHosts []string
	// AllowedShellCommands lists bare executable names for ordinary local checks.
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
	// TaskBranch is the only branch a delegated worker may write locally.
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
	rel, err := resolveInWorktree(req.Task.WorktreeRoot, resource)
	if err != nil {
		return refuse("read outside worktree refused: " + err.Error())
	}
	if hasGitComponent(rel) {
		return refuse("reads of Git internals are refused")
	}
	if isSecretLike(rel) {
		return refuse("secret-like file read refused")
	}
	return allow("read inside worktree")
}

func checkFileWrite(req Request, resource string) verdict {
	if req.Policy.Role != workers.RoleDelegated {
		return refuse("planner and reviewer sessions are read-only")
	}
	rel, err := resolveInWorktree(req.Task.WorktreeRoot, resource)
	if err != nil {
		return refuse("write outside worktree refused: " + err.Error())
	}
	if hasGitComponent(rel) {
		return refuse("writes to Git internals are refused")
	}
	if isProtected(rel) && !ownedBy(rel, req.Project.AllowedProtectedPaths) {
		return refuse("CI configuration is protected by default")
	}
	if !ownedBy(rel, req.Task.OwnedPaths) {
		return refuse("write outside owned paths")
	}
	return allow("write to owned path")
}

func checkGitLocalWrite(req Request, ref string) verdict {
	if req.Policy.Role != workers.RoleDelegated {
		return refuse("planner and reviewer sessions cannot write Git refs")
	}
	if req.Task.TaskBranch == "" || ref != req.Task.TaskBranch {
		return refuse("local Git writes are limited to the task branch")
	}
	return allow("local write to task branch")
}

func checkNetwork(req Request, target string) verdict {
	host := hostOf(target)
	if host == "" {
		return refuse("network target unparseable")
	}
	if !hostAllowed(host, req.Project.AllowedNetworkHosts) {
		return refuse("network host not in project allowlist")
	}
	return allow("host in project allowlist")
}

func checkShell(req Request, command string) verdict {
	fields, ok := splitSimpleCommand(command)
	if !ok {
		return refuse("ambiguous shell syntax refused")
	}
	exe := fields[0]
	switch {
	case strings.Contains(exe, "/"):
		return refuse("executables by path are refused")
	case destructiveCommands[exe]:
		return ask("destructive command requires approval")
	case networkCommands[exe]:
		return refuse("network tools require a network permission")
	case exe == "git":
		return refuse("git operations use Git permissions")
	}
	for _, arg := range fields[1:] {
		if strings.HasPrefix(arg, "~") || hasParentComponent(arg) {
			return refuse("argument may reference outside the worktree")
		}
		if strings.HasPrefix(arg, "/") {
			if _, err := resolveInWorktree(req.Task.WorktreeRoot, arg); err != nil {
				return refuse("absolute argument outside worktree")
			}
		}
	}
	if !containsString(req.Project.AllowedShellCommands, exe) {
		return refuse("command not in project allowlist")
	}
	return allow("allowlisted local command")
}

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

// hostOf extracts a lowercase host from a URL or bare host[:port].
func hostOf(target string) string {
	target = strings.TrimSpace(target)
	if strings.Contains(target, "://") {
		u, err := url.Parse(target)
		if err != nil {
			return ""
		}
		return strings.ToLower(u.Hostname())
	}
	if h, _, found := strings.Cut(target, ":"); found {
		target = h
	}
	return strings.ToLower(strings.TrimSuffix(target, "."))
}

func hostAllowed(host string, allowed []string) bool {
	for _, entry := range allowed {
		entry = strings.ToLower(strings.TrimSpace(entry))
		switch {
		case entry == "":
		case strings.HasPrefix(entry, "*."):
			if strings.HasSuffix(host, entry[1:]) && host != entry[2:] {
				return true
			}
		case host == entry:
			return true
		}
	}
	return false
}

// protectedDirs and protectedFiles are CI configuration that workers may not
// write unless the project opts in. Matching is case-insensitive.
var protectedDirs = []string{".github/workflows", ".circleci", ".buildkite"}

var protectedFiles = map[string]bool{
	".gitlab-ci.yml":      true,
	".travis.yml":         true,
	"azure-pipelines.yml": true,
	"jenkinsfile":         true,
}

func isProtected(rel string) bool {
	lower := strings.ToLower(rel)
	for _, dir := range protectedDirs {
		if lower == dir || strings.HasPrefix(lower, dir+"/") {
			return true
		}
	}
	return protectedFiles[path.Base(lower)]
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

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
