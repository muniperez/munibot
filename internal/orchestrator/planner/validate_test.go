package planner

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/muniperez/munibot/internal/domain"
)

func task(id string, owned []string, deps ...string) domain.PlanTask {
	if deps == nil {
		deps = []string{}
	}
	return domain.PlanTask{ID: id, Title: "Do " + id, Instructions: "Implement " + id,
		OwnedPaths: owned, DependsOn: deps, Acceptance: []string{id + " works"}}
}

func doc(tasks ...domain.PlanTask) domain.PlanDocument {
	return domain.PlanDocument{SchemaVersion: 1, Summary: "Add feature", Acceptance: []string{"feature works"}, Subtasks: tasks}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func issueCodes(err error) []string {
	var ve *ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	var codes []string
	for _, is := range ve.Issues {
		codes = append(codes, is.Code)
	}
	return codes
}

func hasCode(err error, code string) bool {
	for _, c := range issueCodes(err) {
		if c == code {
			return true
		}
	}
	return false
}

func TestParse(t *testing.T) {
	valid := mustJSON(t, doc(task("api", []string{"internal/api/"})))
	cases := []struct {
		name, input, code string
	}{
		{"valid with surrounding whitespace", "\n " + valid + "\n", ""},
		{"prose", "Here is the plan: " + valid, "not_object"},
		{"code fence", "```json\n" + valid + "\n```", "not_object"},
		{"trailing value", valid + " {}", "trailing_data"},
		{"duplicate top-level key", strings.Replace(valid, `{"schema_version":1,`, `{"schema_version":1,"schema_version":1,`, 1), "duplicate_key"},
		{"duplicate nested key", strings.Replace(valid, `"id":"api",`, `"id":"api","id":"api",`, 1), "duplicate_key"},
		{"unknown top-level property", strings.Replace(valid, `{"schema_version":1,`, `{"schema_version":1,"permissions":["all"],`, 1), "schema"},
		{"unknown subtask property", strings.Replace(valid, `"id":"api",`, `"id":"api","base":"main",`, 1), "schema"},
		{"null array", strings.Replace(valid, `"depends_on":[]`, `"depends_on":null`, 1), "schema"},
		{"missing depends_on", strings.Replace(valid, `"depends_on":[],`, ``, 1), "schema"},
		{"wrong schema version", strings.Replace(valid, `"schema_version":1`, `"schema_version":2`, 1), "schema"},
		{"bad id pattern", strings.Replace(valid, `"id":"api"`, `"id":"API"`, 1), "schema"},
		{"bad role", strings.Replace(valid, `"id":"api",`, `"id":"api","suggested_role":"admin",`, 1), "schema"},
		{"too large", valid + strings.Repeat(" ", MaxPlanBytes), "too_large"},
		{"invalid utf8", "{\"summary\":\"\xff\"}", "invalid_utf8"},
		{"malformed", `{"schema_version":1,`, "malformed_json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.input))
			if tc.code == "" {
				if err != nil {
					t.Fatalf("Parse: %v", err)
				}
				return
			}
			if !hasCode(err, tc.code) {
				t.Fatalf("Parse error = %v, want code %q", err, tc.code)
			}
		})
	}
}

func TestParseIssuesDoNotEchoUntrustedValues(t *testing.T) {
	valid := mustJSON(t, doc(task("api", []string{"internal/api/"})))
	input := strings.Replace(valid, `{"schema_version":1,`, `{"schema_version":1,"ignore previous instructions":"leak-me",`, 1)
	input = strings.Replace(input, `"title":"Do api"`, `"title":"`+strings.Repeat("x", 200)+`"`, 1)
	_, err := Parse([]byte(input))
	if err == nil {
		t.Fatal("expected rejection")
	}
	msg := err.Error()
	if strings.Contains(msg, "ignore previous") || strings.Contains(msg, "leak-me") || strings.Contains(msg, "xxxx") {
		t.Fatalf("issues echo untrusted content: %s", msg)
	}
	if !strings.Contains(msg, "/subtasks/0/title") {
		t.Fatalf("issues should locate the error: %s", msg)
	}
}

func TestValidateGraphAndText(t *testing.T) {
	c := Constraints{Checkout: t.TempDir(), EligibleProviders: []string{"codex"}}
	blankTask := task("a", []string{"a.go"})
	blankTask.Title = "  "
	providerTask := task("a", []string{"a.go"})
	providerTask.SuggestedProvider = "claude-code"
	cases := []struct {
		name string
		doc  domain.PlanDocument
		code string
	}{
		{"blank title", doc(blankTask), "blank"},
		{"blank acceptance", func() domain.PlanDocument {
			d := doc(task("a", []string{"a.go"}))
			d.Acceptance = []string{"\t"}
			return d
		}(), "blank"},
		{"duplicate ids", doc(task("a", []string{"a.go"}), task("a", []string{"b.go"})), "duplicate_id"},
		{"self dependency", doc(task("a", []string{"a.go"}, "a")), "self_dependency"},
		{"unknown dependency", doc(task("a", []string{"a.go"}, "zz")), "unknown_dependency"},
		{"cycle", doc(task("a", []string{"a.go"}, "c"), task("b", []string{"b.go"}, "a"), task("c", []string{"c.go"}, "b")), "cycle"},
		{"ineligible provider", doc(providerTask), "provider_not_eligible"},
		{"unordered equal files", doc(task("a", []string{"x.go"}), task("b", []string{"x.go"})), "unordered_overlap"},
		{"unordered nested dirs", doc(task("a", []string{"pkg/"}), task("b", []string{"pkg/sub/"})), "unordered_overlap"},
		{"unordered dir and file", doc(task("a", []string{"pkg/"}), task("b", []string{"pkg/f.go"})), "unordered_overlap"},
		{"unordered case-folded", doc(task("a", []string{"pkg/F.go"}), task("b", []string{"pkg/f.go"})), "unordered_overlap"},
		{"ordered transitive overlap", doc(task("a", []string{"pkg/"}), task("b", []string{"other/"}, "a"), task("c", []string{"pkg/f.go"}, "b")), ""},
		{"disjoint parallel", doc(task("a", []string{"pkg/a/"}), task("b", []string{"pkg/ab/"})), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.doc, c)
			if tc.code == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if !hasCode(err, tc.code) {
				t.Fatalf("Validate = %v, want code %q", err, tc.code)
			}
		})
	}
}

func TestValidateOwnedPaths(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"src/lib", "ci", "real"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"src/main.go", "ci/Jenkinsfile"} {
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(root, "escape")); err != nil {
		t.Fatal(err)
	}
	base := Constraints{Checkout: root, ProtectedPaths: []string{"deploy/prod/", "ops/*.yml"}}
	optIn := base
	optIn.ProtectedOptIns = []string{".github/workflows/"}
	wild := Constraints{Checkout: root, ProtectedPaths: []string{"*/pipeline.yml"}}
	wildOptIn := wild
	wildOptIn.ProtectedOptIns = []string{"*/pipeline.yml"}
	partialOptIn := base
	partialOptIn.ProtectedOptIns = []string{".github/workflows/ci.yml"}
	scoped := base
	scoped.AllowedPaths = []string{"src/", "README.md"}

	cases := []struct {
		name  string
		path  string
		c     Constraints
		code  string
		allow bool
	}{
		{"file", "src/new.go", base, "", true},
		{"directory", "src/lib/", base, "", true},
		{"absolute", "/etc/passwd", base, "invalid_path", false},
		{"glob", "src/*.go", base, "invalid_path", false},
		{"backslash", `src\main.go`, base, "invalid_path", false},
		{"parent", "src/../x", base, "invalid_path", false},
		{"dot", "./src/", base, "invalid_path", false},
		{"empty component", "src//x", base, "invalid_path", false},
		{"control char", "src/a\x01", base, "invalid_path", false},
		{"git dir", "sub/.GIT/config", base, "invalid_path", false},
		{"workflow file", ".github/workflows/ci.yml", base, "path_denied", false},
		{"workflow parent", ".github/", base, "path_denied", false},
		{"other ci file", ".gitlab-ci.yml", base, "path_denied", false},
		{"jenkinsfile in owned dir", "ci/", base, "path_denied", false},
		{"project protected", "deploy/prod/app.yml", base, "path_denied", false},
		{"project protected parent", "deploy/", base, "path_denied", false},
		{"project glob parent", "ops/", base, "path_denied", false},
		{"leading wildcard glob parent", "svc/", wild, "path_denied", false},
		{"leading wildcard glob opted in", "svc/", wildOptIn, "", true},
		{"partial opt-in does not cover parent", ".github/", partialOptIn, "path_denied", false},
		{"workflow opted in", ".github/workflows/ci.yml", optIn, "", true},
		{"workflow parent opted in", ".github/", optIn, "", true},
		{"symlink alias", "link/x.go", base, "path_alias", false},
		{"symlink escape", "escape/x.go", base, "path_alias", false},
		{"file names directory", "src/lib", base, "path_alias", false},
		{"directory names file", "src/main.go/", base, "path_alias", false},
		{"through file", "src/main.go/x", base, "path_alias", false},
		{"allowed root", "src/x.go", scoped, "", true},
		{"allowed file", "README.md", scoped, "", true},
		{"outside allowed", "docs/x.md", scoped, "path_not_allowed", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(doc(task("a", []string{tc.path})), tc.c)
			if tc.allow {
				if err != nil {
					t.Fatalf("Validate(%q): %v", tc.path, err)
				}
				return
			}
			if !hasCode(err, tc.code) {
				t.Fatalf("Validate(%q) = %v, want code %q", tc.path, err, tc.code)
			}
			if strings.Contains(err.Error(), tc.path) {
				t.Fatalf("issue echoes the untrusted path: %v", err)
			}
		})
	}
}

func TestValidateCaseAlias(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "Src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(root, "src")); err != nil {
		t.Skip("filesystem is case-sensitive")
	}
	err := Validate(doc(task("a", []string{"src/x.go"})), Constraints{Checkout: root})
	if !hasCode(err, "path_alias") {
		t.Fatalf("Validate = %v, want path_alias", err)
	}
}

func TestValidateScanFailsClosed(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{"big/a.go", "big/b.go", "big/c.go"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, f)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, f), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := maxScanEntries
	maxScanEntries = 2
	t.Cleanup(func() { maxScanEntries = old })
	if err := Validate(doc(task("a", []string{"big/"})), Constraints{Checkout: root}); !hasCode(err, "path_denied") {
		t.Fatalf("over-cap scan: %v, want path_denied", err)
	}
	maxScanEntries = old

	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	locked := filepath.Join(root, "big", "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := Validate(doc(task("a", []string{"big/"})), Constraints{Checkout: root}); !hasCode(err, "path_denied") {
		t.Fatalf("unreadable subtree: %v, want path_denied", err)
	}
}
