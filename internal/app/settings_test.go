package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/domain"
)

func TestSettingsApplyPatchesOnlyEditedFileValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	orig := "database:\n  url:\n    env: DB_URL\ntailscale:\n  state_dir: " + dir + "\nsandbox:\n  root: " + dir + "\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUNIBOT_TAILSCALE__HOSTNAME", "from-env")
	f := &fileSettings{path: path}
	ctx := context.Background()
	cfg, rev, err := f.Config(ctx, domain.WorkspaceID{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Policy.Default = config.PolicyPlan
	if err := f.Apply(ctx, domain.WorkspaceID{}, cfg, rev); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	var got map[string]any
	if err := yaml.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["policy"].(map[string]any)["default"] != config.PolicyPlan {
		t.Errorf("edit not written: %s", b)
	}
	if strings.Contains(string(b), "from-env") || strings.Contains(string(b), "hostname") || strings.Contains(string(b), "capacity") {
		t.Errorf("env override or defaults persisted: %s", b)
	}
	if got["database"].(map[string]any)["url"].(map[string]any)["env"] != "DB_URL" {
		t.Errorf("untouched value lost: %s", b)
	}
	if err := f.Apply(ctx, domain.WorkspaceID{}, cfg, rev); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("stale revision = %v, want conflict", err)
	}
}
