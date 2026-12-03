package policy

import "testing"

func TestSubtreeMayMatch(t *testing.T) {
	cases := []struct {
		dir, pattern string
		want         bool
	}{
		{".github", ".github/workflows/", true},
		{".github/workflows/sub", ".github/workflows/", true},
		{".GitHub", ".github/workflows/**", true},
		{"docs", ".github/workflows/", false},
		{"ops", "ops/*.yml", true},
		{"ops/x", "ops/*.yml", false},
		{"anything", "**/deploy.yml", true},
		{"a", "*/ci/*.yml", true},
		{"a/ci", "*/ci/*.yml", true},
		{"a/other", "*/ci/*.yml", false},
		{"a", "*.yml", false},
		{"deploy/prod", "deploy/", true},
		{"deploy", "deploy/prod/app.yml", true},
		{"deployment", "deploy/", false},
	}
	for _, tc := range cases {
		if got := SubtreeMayMatch(tc.dir, tc.pattern); got != tc.want {
			t.Errorf("SubtreeMayMatch(%q, %q) = %v, want %v", tc.dir, tc.pattern, got, tc.want)
		}
	}
}
