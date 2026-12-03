package console

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTailnetRequiresAuthKeyOnFirstStart(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "")
	dir := t.TempDir()
	if _, err := NewTailnet(TailnetConfig{StateDir: dir}); err == nil {
		t.Fatal("expected error without auth key")
	}
	if _, err := NewTailnet(TailnetConfig{StateDir: dir, AuthKey: "tskey-auth-fake"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, stateFile), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewTailnet(TailnetConfig{StateDir: dir}); err != nil {
		t.Fatalf("enrolled state should not need key: %v", err)
	}
}

func TestSensitiveLogDropped(t *testing.T) {
	for _, m := range []string{
		"To authenticate, visit: https://login.tailscale.com/a/0123456789ab",
		"using key tskey-auth-abc",
	} {
		if !sensitiveLog.MatchString(m) {
			t.Errorf("not filtered: %q", m)
		}
	}
	if sensitiveLog.MatchString("tsnet running state path /x") {
		t.Error("over-filtered")
	}
}
