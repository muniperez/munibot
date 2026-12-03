package docker

import (
	"testing"

	"github.com/muniperez/munibot/internal/ports"
)

func TestBuildCreateMountsWritableAccountCredentialHome(t *testing.T) {
	root := realDir(t)
	worktree := subdir(t, root, "worktrees/w1")
	home := subdir(t, realDir(t), "codex/main")
	m := newTestManager(t, nopEngine{}, Options{
		WorktreeRoot: root,
		AccountCredentials: map[string]AccountCredential{
			"codex-main": {Provider: "codex", Home: home, Target: "/run/munibot/credentials/codex", Writable: true},
		},
	})
	got, err := m.buildCreate(ports.SandboxSpec{Owner: testOwner(), Image: testImageRef, WorktreePath: worktree, Provider: "codex", CredentialRef: "codex-main"})
	if err != nil {
		t.Fatal(err)
	}
	mounts := got.HostConfig.Mounts
	if c := mounts[len(mounts)-1]; c.Source != home || c.Target != "/run/munibot/credentials/codex" || c.ReadOnly {
		t.Fatalf("credential mount = %+v, want writable", c)
	}
}
