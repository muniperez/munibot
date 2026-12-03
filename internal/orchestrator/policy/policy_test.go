package policy

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

var now = time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

var quiet = Evaluator{Logger: slog.New(slog.DiscardHandler)}

// newTask returns a scope rooted in a temporary checkout with one owned
// subtree, one owned file, an unowned directory, and symlinks that alias
// between owned, unowned, and protected paths.
func newTask(t *testing.T) TaskScope {
	t.Helper()
	root := t.TempDir()
	for _, dir := range []string{"pkg", "other", ".github/workflows"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		"pkg/inner":  "../other",             // owned alias to unowned target
		"other/link": "../pkg",               // unowned alias to owned target
		"pkg/ci":     "../.github/workflows", // owned alias to protected target
	}
	for link, target := range links {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	return TaskScope{
		AttemptID:    "attempt-1",
		WorktreeRoot: root,
		OwnedPaths:   []string{"pkg/", "README.md"},
		TaskBranch:   "munibot/task/job-1/task-1",
	}
}

func request(task TaskScope, role workers.Role, op, resource string) Request {
	return Request{
		Permission: workers.PermissionRequest{ID: "req-1", Operation: op, Resource: resource, Required: true},
		Policy:     workers.PolicyContext{Role: role, RequirePermissionMediation: true},
		Task:       task,
		Now:        now,
	}
}

func TestEvaluateDecisions(t *testing.T) {
	task := newTask(t)
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(task.WorktreeRoot, "escape")); err != nil {
		t.Fatal(err)
	}
	allowShell := ProjectPolicy{
		AllowedShellCommands: []string{"go test", "gofmt -l"},
		AllowedNetworkHosts:  []string{"proxy.golang.org", "*.example.com", "::1", "2001:db8::1"},
	}
	taskRef := task.WorktreeRoot + " refs/heads/" + task.TaskBranch

	tests := []struct {
		name    string
		mutate  func(*Request)
		verdict Verdict
	}{
		{"owned subtree write", func(r *Request) { r.Permission.Operation = string(OpFileWrite); r.Permission.Resource = "pkg/a.go" }, VerdictAllow},
		{"owned file write", func(r *Request) { r.Permission.Operation = string(OpFileWrite); r.Permission.Resource = "README.md" }, VerdictAllow},
		{"absolute owned write", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = filepath.Join(task.WorktreeRoot, "pkg", "a.go")
		}, VerdictAllow},
		{"write outside owned paths", func(r *Request) { r.Permission.Operation = string(OpFileWrite); r.Permission.Resource = "other/a.go" }, VerdictDeny},
		{"write to git internals", func(r *Request) { r.Permission.Operation = string(OpFileWrite); r.Permission.Resource = ".git/config" }, VerdictDeny},
		{"write through symlink escape", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "escape/x"
		}, VerdictDeny},
		{"write absolute outside worktree", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = filepath.Join(outside, "x")
		}, VerdictDeny},
		{"write to workflow denied when owned", func(r *Request) {
			r.Task.OwnedPaths = []string{".github/"}
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = ".github/workflows/ci.yml"
		}, VerdictDeny},
		{"write to workflow with project opt-in", func(r *Request) {
			r.Task.OwnedPaths = []string{".github/"}
			r.Project.AllowedProtectedPaths = []string{".github/workflows/"}
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = ".github/workflows/ci.yml"
		}, VerdictAllow},
		{"planner cannot write", func(r *Request) {
			r.Policy.Role = workers.RoleManager
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/a.go"
		}, VerdictDeny},
		{"read inside worktree", func(r *Request) {
			r.Policy.Role = workers.RoleManager
			r.Permission.Operation = string(OpFileRead)
			r.Permission.Resource = "pkg/a.go"
		}, VerdictAllow},
		{"read of secret-like file", func(r *Request) { r.Permission.Operation = string(OpFileRead); r.Permission.Resource = ".env.local" }, VerdictDeny},
		{"read outside worktree", func(r *Request) { r.Permission.Operation = string(OpFileRead); r.Permission.Resource = "/etc/hosts" }, VerdictDeny},
		{"allowlisted command", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test ./..."
		}, VerdictAllow},
		{"command not allowlisted", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "make test"
		}, VerdictDeny},
		{"chained shell command is ambiguous", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test ./... && go vet ./..."
		}, VerdictDeny},
		{"shell network tool", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "curl https://example.com"
		}, VerdictDeny},
		{"shell parent traversal argument", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test ../other"
		}, VerdictDeny},
		{"shell absolute argument outside worktree", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test /etc/passwd"
		}, VerdictDeny},
		{"destructive command asks", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "rm -rf pkg"
		}, VerdictAsk},
		{"allowlisted host", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "https://proxy.golang.org:443/mod"
		}, VerdictAllow},
		{"wildcard host", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "api.example.com:443"
		}, VerdictAllow},
		{"wildcard does not match apex", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "example.com"
		}, VerdictDeny},
		{"unlisted host", func(r *Request) {
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "evil.test"
		}, VerdictDeny},
		{"task ref local write", func(r *Request) {
			r.Permission.Operation = string(OpGitLocalWrite)
			r.Permission.Resource = taskRef
		}, VerdictAllow},
		{"bare branch label local write", func(r *Request) {
			r.Permission.Operation = string(OpGitLocalWrite)
			r.Permission.Resource = task.TaskBranch
		}, VerdictDeny},
		{"task ref in another checkout", func(r *Request) {
			r.Permission.Operation = string(OpGitLocalWrite)
			r.Permission.Resource = task.WorktreeRoot + "-other refs/heads/" + task.TaskBranch
		}, VerdictDeny},
		{"main ref local write", func(r *Request) {
			r.Permission.Operation = string(OpGitLocalWrite)
			r.Permission.Resource = task.WorktreeRoot + " refs/heads/main"
		}, VerdictDeny},
		{"task ref with traversal", func(r *Request) {
			r.Permission.Operation = string(OpGitLocalWrite)
			r.Permission.Resource = task.WorktreeRoot + " refs/heads/munibot/task/job-1/../../main"
		}, VerdictDeny},
		{"raw parent reference in write", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/../README.md"
		}, VerdictDeny},
		{"owned alias to unowned target", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/inner/x.go"
		}, VerdictDeny},
		{"unowned alias to owned target", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "other/link/x.go"
		}, VerdictDeny},
		{"owned alias to protected target", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/ci/workflow.yml"
		}, VerdictDeny},
		{"configured protected glob denied", func(r *Request) {
			r.Task.OwnedPaths = []string{"deploy/"}
			r.Project.ProtectedPaths = []string{"deploy/*.yaml"}
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "deploy/app.yaml"
		}, VerdictDeny},
		{"configured protected glob with opt-in", func(r *Request) {
			r.Task.OwnedPaths = []string{"deploy/"}
			r.Project.ProtectedPaths = []string{"deploy/*.yaml"}
			r.Project.AllowedProtectedPaths = []string{"deploy/app.yaml"}
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "deploy/app.yaml"
		}, VerdictAllow},
		{"configured protected subtree denied case-insensitively", func(r *Request) {
			r.Task.OwnedPaths = []string{"secrets/"}
			r.Project.ProtectedPaths = []string{"secrets/**"}
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "SECRETS/prod.txt"
		}, VerdictDeny},
		{"shell command form with extra args", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test -race ./..."
		}, VerdictAllow},
		{"shell exec escape flag", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test -exec=rm ./..."
		}, VerdictDeny},
		{"shell environment prefix", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "GOFLAGS=-mod=mod go test ./..."
		}, VerdictDeny},
		{"shell command substitution", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test $(id)"
		}, VerdictDeny},
		{"shell form with different subcommand", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go env"
		}, VerdictDeny},
		{"allowlisted tool with different args", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "gofmt -w ."
		}, VerdictDeny},
		{"shell destructive flag asks", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpShellExec)
			r.Permission.Resource = "go test --hard"
		}, VerdictAsk},
		{"IPv6 literal not allowlisted", func(r *Request) {
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "[2001:db8::2]:443"
		}, VerdictDeny},
		{"allowlisted bracketed IPv6 with port", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "http://[::1]:8080/health"
		}, VerdictAllow},
		{"allowlisted bare IPv6", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "2001:db8::1"
		}, VerdictAllow},
		{"IPv4 literal does not match wildcard", func(r *Request) {
			r.Project = ProjectPolicy{AllowedNetworkHosts: []string{"*.example.com"}}
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "203.0.113.5:443"
		}, VerdictDeny},
		{"lookalike suffix host", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "evilexample.com:443"
		}, VerdictDeny},
		{"userinfo in network target", func(r *Request) {
			r.Project = allowShell
			r.Permission.Operation = string(OpNetworkConnect)
			r.Permission.Resource = "user@proxy.golang.org:443"
		}, VerdictDeny},
		{"remote git write", func(r *Request) { r.Permission.Operation = string(OpGitRemoteWrite); r.Permission.Resource = "origin" }, VerdictDeny},
		{"secret read", func(r *Request) { r.Permission.Operation = string(OpSecretRead); r.Permission.Resource = "token" }, VerdictDeny},
		{"config write", func(r *Request) {
			r.Permission.Operation = string(OpConfigWrite)
			r.Permission.Resource = "~/.gitconfig"
		}, VerdictDeny},
		{"unknown operation", func(r *Request) { r.Permission.Operation = "browser.open"; r.Permission.Resource = "x" }, VerdictDeny},
		{"expired request", func(r *Request) {
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/a.go"
			r.Permission.ExpiresAt = now
		}, VerdictDeny},
		{"unknown approval mode fails closed", func(r *Request) {
			r.Policy.ApprovalMode = "always"
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/a.go"
		}, VerdictDeny},
		{"missing evaluation time", func(r *Request) {
			r.Now = time.Time{}
			r.Permission.Operation = string(OpFileWrite)
			r.Permission.Resource = "pkg/a.go"
		}, VerdictDeny},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := request(task, workers.RoleDelegated, "", "")
			tt.mutate(&req)
			got := quiet.Evaluate(req)
			if got.Verdict != tt.verdict {
				t.Fatalf("verdict = %s (%s), want %s", got.Verdict, got.Reason, tt.verdict)
			}
			if got.AuditKey != "attempt-1:req-1" {
				t.Fatalf("audit key = %q", got.AuditKey)
			}
		})
	}
}

func TestMissingRequestIDDenied(t *testing.T) {
	req := request(newTask(t), workers.RoleDelegated, string(OpFileWrite), "pkg/a.go")
	req.Permission.ID = ""
	if got := quiet.Evaluate(req); got.Verdict != VerdictDeny {
		t.Fatalf("verdict = %s, want deny", got.Verdict)
	}
}

func TestWorkerDecisionAndAttemptFailure(t *testing.T) {
	pending := Decision{Verdict: VerdictAsk, Required: true}
	if pending.WorkerDecision() != workers.PermissionDeny || !pending.FailsAttempt() {
		t.Fatal("ask on a required permission must deny and fail the attempt")
	}
	optional := Decision{Verdict: VerdictDeny, Required: false}
	if optional.FailsAttempt() {
		t.Fatal("optional denial must not fail the attempt")
	}
	allowed := Decision{Verdict: VerdictAllow, Required: true}
	if allowed.WorkerDecision() != workers.PermissionAllow || allowed.FailsAttempt() {
		t.Fatal("allow must map to allow without failing")
	}
}
