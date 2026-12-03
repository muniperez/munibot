package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"

	"github.com/muniperez/munibot/internal/seed"
	"github.com/muniperez/munibot/internal/seed/bootstrap"
)

// A well-formed synthetic ed25519 public key.
const testPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl"

const testToken = "synthetic-hetzner-token"

// tokenStage is a fake provider stage that needs the Hetzner token.
type tokenStage struct{ done *bool }

func (tokenStage) Name() string      { return "fake.server" }
func (tokenStage) Phase() seed.State { return seed.StateProvisioning }
func (tokenStage) Describe(context.Context, seed.PlanContext) (seed.StagePlan, error) {
	return seed.StagePlan{Summary: "fake", Outputs: []string{"server.ipv4"}}, nil
}
func (s tokenStage) Check(context.Context, *seed.StageContext) (bool, error) { return *s.done, nil }
func (s tokenStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	tok, err := sc.Secret(ctx, "hetzner_api_token")
	if err != nil {
		return err
	}
	if tok.Reveal() != testToken {
		return errors.New("wrong token")
	}
	*s.done = true
	return sc.RecordOutput(ctx, "server.ipv4", "203.0.113.10")
}

func testSeedEnv(done *bool) *seedEnv {
	return &seedEnv{
		Getenv: func(k string) string {
			if k == "TEST_HCLOUD" {
				return testToken
			}
			return ""
		},
		ReadPassword: func(string) (string, error) { return "tskey-synthetic", nil },
		Stages: func(*seedOptions, func(context.Context, bootstrap.Enrollment) error) ([]seed.Stage, error) {
			return []seed.Stage{tokenStage{done}}, nil
		},
	}
}

func writeSeedConfig(t *testing.T, mutate func(string) string) string {
	t.Helper()
	keyDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(keyDir, "id.pub"), []byte(testPubKey+" op@laptop\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := `instance_id: demo
hetzner: {bootstrap_ssh: true, ssh_public_key_file: ` + filepath.Join(keyDir, "id.pub") + `}
provider: {project: p, region: nbg1}
access: {node_name: munibot, hostname: munibot.example.ts.net}
owner: {tailscale_user: owner@example.com}
release:
  version: v0.1.0
  installer_sha256: ` + strings.Repeat("a", 64) + `
  checksums_sha256: ` + strings.Repeat("b", 64) + `
secrets:
  hetzner_api_token: {source: env, ref: TEST_HCLOUD}
`
	if mutate != nil {
		cfg = mutate(cfg)
	}
	p := filepath.Join(t.TempDir(), "seed.yaml")
	if err := os.WriteFile(p, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func execSeed(t *testing.T, env *seedEnv, dir string, args ...string) (string, string, error) {
	t.Helper()
	root := newRootCmd()
	for _, c := range root.Commands() {
		if c.Name() == "seed" {
			root.RemoveCommand(c)
		}
	}
	root.AddCommand(newSeedCmd(env))
	var out, errb bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&errb)
	root.SetArgs(append([]string{"seed", "--journal-dir", dir}, args...))
	err := root.Execute()
	return out.String(), errb.String(), err
}

var planOutput = regexp.MustCompile(`Run: (\S+)\nApprove with: munibot seed (?:--\S+ \S+ )+apply \S+ --digest (\S+)`)

func planRun(t *testing.T, env *seedEnv, dir, cfg string) (runID, digest string) {
	t.Helper()
	out, _, err := execSeed(t, env, dir, "plan", "--config", cfg)
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	m := planOutput.FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no run id and digest in plan output:\n%s", out)
	}
	return m[1], m[2]
}

func TestSeedPlanApplyStatusFlow(t *testing.T) {
	done := false
	env := testSeedEnv(&done)
	dir := filepath.Join(t.TempDir(), "journal")
	cfg := writeSeedConfig(t, nil)

	runID, digest := planRun(t, env, dir, cfg)
	if done {
		t.Fatal("plan must not apply stages")
	}

	if _, _, err := execSeed(t, env, dir, "apply", runID); !errors.Is(err, seed.ErrMissingDigest) {
		t.Fatalf("apply without digest: got %v, want ErrMissingDigest", err)
	}
	if _, _, err := execSeed(t, env, dir, "apply", runID, "--digest", "deadbeef"); err == nil || done {
		t.Fatalf("apply with wrong digest: err=%v done=%v", err, done)
	}

	out, _, err := execSeed(t, env, dir, "apply", runID, "--digest", digest)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if !done || !strings.Contains(out, "complete") {
		t.Fatalf("apply output %q done=%v", out, done)
	}
	if strings.Contains(out, testToken) {
		t.Fatal("output leaked the secret")
	}

	out, _, err = execSeed(t, env, dir, "status", runID)
	if err != nil || !strings.Contains(out, "server.ipv4 = 203.0.113.10") || !strings.Contains(out, "complete") {
		t.Fatalf("status: err=%v out=%q", err, out)
	}
	out, _, err = execSeed(t, env, dir, "status")
	if err != nil || !strings.Contains(out, runID+"\tcomplete") {
		t.Fatalf("status list: err=%v out=%q", err, out)
	}
}

func TestSeedPlanDeclaresRequiredSecretsWithoutValues(t *testing.T) {
	done := false
	env := testSeedEnv(&done)
	out, _, err := execSeed(t, env, filepath.Join(t.TempDir(), "j"), "plan", "--config", writeSeedConfig(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"hetzner_api_token", "tailscale_host_auth_key", "tailscale_daemon_auth_key", "release_version"} {
		if !strings.Contains(out, want) {
			t.Errorf("plan output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, testToken) {
		t.Fatal("plan leaked the secret")
	}
}

func TestSeedApplyRunLocked(t *testing.T) {
	done := false
	env := testSeedEnv(&done)
	dir := filepath.Join(t.TempDir(), "journal")
	runID, digest := planRun(t, env, dir, writeSeedConfig(t, nil))

	j, err := seed.OpenFileJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := j.Lock(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	_, _, err = execSeed(t, env, dir, "apply", runID, "--digest", digest)
	if !errors.Is(err, seed.ErrRunLocked) {
		t.Fatalf("got %v, want ErrRunLocked", err)
	}
}

func TestSeedConfigValidation(t *testing.T) {
	cases := map[string]func(string) string{
		"unknown field":   func(s string) string { return s + "bogus: 1\n" },
		"unknown secret":  func(s string) string { return s + "  other: {source: prompt}\n" },
		"env without ref": func(s string) string { return strings.Replace(s, "ref: TEST_HCLOUD", "", 1) },
		"no owner":        func(s string) string { return strings.Replace(s, "owner@example.com", "", 1) },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			done := false
			_, _, err := execSeed(t, testSeedEnv(&done), filepath.Join(t.TempDir(), "j"), "plan", "--config", writeSeedConfig(t, mutate))
			if err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSecretSourceResolution(t *testing.T) {
	prompts := 0
	env := (&seedEnv{
		Getenv:       func(k string) string { return map[string]string{"A": "from-env"}[k] },
		ReadPassword: func(string) (string, error) { prompts++; return "from-prompt", nil },
	}).defaults()
	src := newSecretSource(env)
	file := filepath.Join(t.TempDir(), "s")
	if err := os.WriteFile(file, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		ref  seed.SecretRef
		want string
	}{
		{seed.SecretRef{Purpose: "a", Source: "env", Ref: "A"}, "from-env"},
		{seed.SecretRef{Purpose: "b", Source: "file", Ref: file}, "from-file"},
		{seed.SecretRef{Purpose: "c", Source: "prompt"}, "from-prompt"},
		{seed.SecretRef{Purpose: "c", Source: "prompt"}, "from-prompt"},
	} {
		s, err := src.Resolve(context.Background(), tc.ref)
		if err != nil || s.Reveal() != tc.want {
			t.Fatalf("%v: got %q, %v", tc.ref, s.Reveal(), err)
		}
	}
	if prompts != 1 {
		t.Fatalf("prompted %d times, want 1 (cached)", prompts)
	}
	if _, err := src.Resolve(context.Background(), seed.SecretRef{Purpose: "d", Source: "env", Ref: "MISSING"}); err == nil {
		t.Fatal("unset env var must fail")
	}
	if _, err := src.Resolve(context.Background(), seed.SecretRef{Purpose: "e", Source: "keychain"}); err == nil {
		t.Fatal("unsupported source must fail")
	}
}

func TestSeedHasNoSecretFlags(t *testing.T) {
	cmd := newSeedCmd(&seedEnv{})
	for _, sub := range cmd.Commands() {
		sub.Flags().VisitAll(func(f *pflag.Flag) {
			if strings.Contains(f.Name, "token") || strings.Contains(f.Name, "key") && f.Name != "ssh-identity" {
				t.Errorf("%s has secret-like flag --%s", sub.Name(), f.Name)
			}
		})
	}
}

func TestSeedPlanApprovalCommandCarriesJournalDirAndIdentity(t *testing.T) {
	done := false
	dir := filepath.Join(t.TempDir(), "my journal")
	out, _, err := execSeed(t, testSeedEnv(&done), dir, "--ssh-identity", "/keys/id", "plan", "--config", writeSeedConfig(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "--journal-dir '"+dir+"'") || !strings.Contains(out, "--ssh-identity /keys/id apply") {
		t.Fatalf("approval command lacks flags:\n%s", out)
	}
}

func TestSeedConfigRejectsBadPublicKeyWithoutEchoing(t *testing.T) {
	secretish := "-----BEGIN OPENSSH PRIVATE KEY-----\nSYNTHETICPRIVATEMATERIAL\n-----END OPENSSH PRIVATE KEY-----\n"
	for name, content := range map[string]string{
		"private key": secretish,
		"from option": "from=\"10.0.0.1\" " + testPubKey + "\n",
		"command opt": "command=\"/bin/evil\",no-pty " + testPubKey + "\n",
		"two keys":    testPubKey + "\n" + testPubKey + "\n",
		"junk first":  "garbage\n" + testPubKey + "\n",
		"empty":       "",
	} {
		t.Run(name, func(t *testing.T) {
			bad := filepath.Join(t.TempDir(), "k")
			if err := os.WriteFile(bad, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := readPublicKey(bad)
			if err == nil {
				t.Fatal("expected rejection")
			}
			if strings.Contains(err.Error(), "SYNTHETICPRIVATEMATERIAL") {
				t.Fatal("error echoed key material")
			}
		})
	}
	ok := filepath.Join(t.TempDir(), "k")
	_ = os.WriteFile(ok, []byte("# mine\n"+testPubKey+" c\n"), 0o600)
	if got, err := readPublicKey(ok); err != nil || got != testPubKey {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestSeedConfigRequiresBootstrapPath(t *testing.T) {
	for name, mutate := range map[string]func(string) string{
		"no bootstrap ssh": func(s string) string { return strings.Replace(s, "bootstrap_ssh: true", "bootstrap_ssh: false", 1) },
		"no key":           func(s string) string { return strings.Replace(s, "ssh_public_key_file:", "server_name:", 1) },
	} {
		t.Run(name, func(t *testing.T) {
			done := false
			_, _, err := execSeed(t, testSeedEnv(&done), filepath.Join(t.TempDir(), "j"), "plan", "--config", writeSeedConfig(t, mutate))
			if err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestSeedRelativeSecretFileResolvesAgainstConfigDir(t *testing.T) {
	cfg := writeSeedConfig(t, func(s string) string {
		return s + "  tailscale_host_auth_key: {source: file, ref: keys/host}\n"
	})
	c, err := loadSeedConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	in, err := c.inputs(filepath.Dir(cfg))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(filepath.Dir(cfg), "keys", "host")
	for _, r := range in.Secrets {
		if r.Purpose == "tailscale_host_auth_key" && r.Ref != want {
			t.Fatalf("ref = %q, want %q", r.Ref, want)
		}
	}
}

type failTTY struct{ closed bool }

func (*failTTY) Write([]byte) (int, error) { return 0, errors.New("tty gone") }
func (f *failTTY) Close() error            { f.closed = true; return nil }

func TestDeliverEnrollmentUsesTTYOnlyAndPropagatesErrors(t *testing.T) {
	enr := bootstrap.Enrollment{Code: seed.NewSecret("ABCD-EFGH"), URL: "https://x/enroll"}
	var buf bytes.Buffer
	env := (&seedEnv{OpenTTY: func() (io.WriteCloser, error) { return nopCloser{&buf}, nil }}).defaults()
	if err := deliverEnrollment(env, enr); err != nil || !strings.Contains(buf.String(), "ABCD-EFGH") {
		t.Fatalf("err=%v tty=%q", err, buf.String())
	}
	tty := &failTTY{}
	env = (&seedEnv{OpenTTY: func() (io.WriteCloser, error) { return tty, nil }}).defaults()
	if err := deliverEnrollment(env, enr); err == nil || !tty.closed {
		t.Fatalf("write failure must be returned; err=%v", err)
	}
	env = (&seedEnv{OpenTTY: func() (io.WriteCloser, error) { return nil, errors.New("no tty") }}).defaults()
	if err := deliverEnrollment(env, enr); err == nil {
		t.Fatal("missing tty must fail")
	}
}

type nopCloser struct{ io.Writer }

func (nopCloser) Close() error { return nil }

// fakeHost models the host side of owner enrollment: a pending code hash,
// the consumed marker, and a daemon that honors only the current hash.
type fakeHost struct {
	pendingHash string
	consumed    bool
	issues      int
	expiry      int
	checkDelay  time.Duration
	deadlines   int
}

func (h *fakeHost) Run(ctx context.Context, _ bootstrap.Target, _ bootstrap.Command) (bootstrap.Result, error) {
	if _, ok := ctx.Deadline(); ok {
		h.deadlines++
	}
	if h.checkDelay > 0 {
		select {
		case <-ctx.Done():
			return bootstrap.Result{}, ctx.Err()
		case <-time.After(h.checkDelay):
		}
	}
	if h.consumed {
		return bootstrap.Result{}, nil
	}
	return bootstrap.Result{ExitCode: 1}, nil
}
func (*fakeHost) ScanHostKeys(context.Context, bootstrap.Target) ([]string, error) { return nil, nil }

// issue writes a new pending hash and returns the plaintext code.
func (h *fakeHost) issue() string {
	h.issues++
	code := fmt.Sprintf("CODE-%d", h.issues)
	h.pendingHash = bootstrap.HashEnrollmentCode(code)
	return code
}

// redeem is the daemon contract: only the current pending hash is accepted.
func (h *fakeHost) redeem(code string) bool {
	if h.pendingHash == "" || bootstrap.HashEnrollmentCode(code) != h.pendingHash {
		return false
	}
	h.consumed = true
	return true
}

func newConfirmStage(h *fakeHost, issued *atomic.Bool) *ownerConfirmedStage {
	return &ownerConfirmedStage{
		runner: h, issued: issued,
		reissue:      func(context.Context, *seed.StageContext) error { h.issue(); return nil },
		recheck:      func(context.Context, *seed.StageContext) (bool, error) { h.expiry++; return true, nil },
		checkTimeout: time.Second, wait: 20 * time.Millisecond, poll: 5 * time.Millisecond,
	}
}

func confirmEngine(t *testing.T, st seed.Stage) (*seed.Engine, seed.ApplyRequest) {
	t.Helper()
	eng, err := seed.New(seed.Config{Journal: seed.NewMemoryJournal(), Stages: []seed.Stage{&outputStage{}, st}, Retry: seed.RetryPolicy{MaxAttempts: 1}})
	if err != nil {
		t.Fatal(err)
	}
	in := seed.Inputs{InstanceID: "demo", Provider: seed.ProviderTarget{Name: "x"}, Access: seed.Access{Mode: seed.AccessTailscale, NodeName: "munibot"}, Owner: seed.Owner{Method: "enrollment_code"}}
	plan, digest, err := eng.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	return eng, seed.ApplyRequest{RunID: plan.RunID, Digest: digest.String()}
}

func TestOwnerConfirmedStageCompletesOnMarkerAndReissueRevokesOldCode(t *testing.T) {
	h := &fakeHost{}
	var issued atomic.Bool
	eng, req := confirmEngine(t, newConfirmStage(h, &issued))
	ctx := context.Background()

	// The enrollment stage issued code 1 in this process; the run blocks, resumable.
	first := h.issue()
	issued.Store(true)
	run, err := eng.Apply(ctx, req)
	if !errors.Is(err, seed.ErrNeedsOperator) || run.State != seed.StateBlocked || h.issues != 1 || h.expiry != 0 {
		t.Fatalf("apply: err=%v state=%s issues=%d", err, run.State, h.issues)
	}

	// A new process resumes before redemption: a replacement code is issued
	// and its expiry rechecked; the first code no longer works.
	issued.Store(false)
	if _, err = eng.Resume(ctx, req); !errors.Is(err, seed.ErrNeedsOperator) || h.issues != 2 || h.expiry != 1 {
		t.Fatalf("resume: err=%v issues=%d expiry=%d", err, h.issues, h.expiry)
	}
	if h.redeem(first) {
		t.Fatal("a replaced code must be rejected")
	}

	// The owner redeems the current code: the marker appears and resume completes.
	if !h.redeem("CODE-2") {
		t.Fatal("current code must be accepted")
	}
	if run, err = eng.Resume(ctx, req); err != nil || run.State != seed.StateComplete {
		t.Fatalf("resume after redeem: err=%v state=%s", err, run.State)
	}
	if h.issues != 2 {
		t.Fatalf("no code may be issued once enrolled; issues=%d", h.issues)
	}
}

func TestOwnerConfirmedPollingCompletesWhenOwnerRedeemsDuringWait(t *testing.T) {
	h := &fakeHost{}
	var issued atomic.Bool
	issued.Store(true)
	st := newConfirmStage(h, &issued)
	st.wait = time.Second
	st.sleep = func(context.Context, time.Duration) error { h.consumed = true; return nil }
	eng, req := confirmEngine(t, st)
	if run, err := eng.Apply(context.Background(), req); err != nil || run.State != seed.StateComplete {
		t.Fatalf("err=%v", err)
	}
}

func TestOwnerConfirmedBoundsStalledSSH(t *testing.T) {
	h := &fakeHost{checkDelay: time.Hour}
	var issued atomic.Bool
	issued.Store(true)
	st := newConfirmStage(h, &issued)
	st.checkTimeout = 10 * time.Millisecond
	eng, req := confirmEngine(t, st)
	start := time.Now()
	run, err := eng.Apply(context.Background(), req)
	if err == nil || run.State != seed.StateFailedRecoverable || time.Since(start) > 5*time.Second {
		t.Fatalf("stalled check must fail recoverably and quickly: err=%v state=%s after %s", err, run.State, time.Since(start))
	}
	if h.deadlines == 0 {
		t.Fatal("command had no deadline")
	}
}

func TestDeadlineRunnerAppliesTimeout(t *testing.T) {
	h := &fakeHost{}
	r := &deadlineRunner{Runner: h, timeout: time.Minute}
	_, _ = r.Run(context.Background(), bootstrap.Target{}, bootstrap.Command{})
	if h.deadlines != 1 {
		t.Fatal("deadline not applied")
	}
}

type outputStage struct{}

func (*outputStage) Name() string      { return "fake.tailnet" }
func (*outputStage) Phase() seed.State { return seed.StateProvisioning }
func (*outputStage) Describe(context.Context, seed.PlanContext) (seed.StagePlan, error) {
	return seed.StagePlan{Outputs: []string{bootstrap.OutputHostTailnetIP, bootstrap.OutputTailnetSSHKeys}}, nil
}
func (*outputStage) Check(_ context.Context, sc *seed.StageContext) (bool, error) {
	_, ok := sc.Output(bootstrap.OutputTailnetSSHKeys)
	return ok, nil
}
func (*outputStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	if err := sc.RecordOutput(ctx, bootstrap.OutputHostTailnetIP, "100.64.0.1"); err != nil {
		return err
	}
	return sc.RecordOutput(ctx, bootstrap.OutputTailnetSSHKeys, "ssh-ed25519 AAAA")
}

func TestSeedConfigLocalReleaseArtifacts(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "munibot_0.1.0-SNAPSHOT-abc1234_linux_amd64.tar.gz"), []byte("archive"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "install.sh"), []byte("#!/bin/sh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	local := func(s string) string {
		s = strings.Replace(s, "  version: v0.1.0\n", "", 1)
		s = regexp.MustCompile(`  (installer|checksums)_sha256: \w+\n`).ReplaceAllString(s, "")
		return strings.Replace(s, "release:\n", "release:\n  local_archive: "+filepath.Join(dir, "munibot_0.1.0-SNAPSHOT-abc1234_linux_amd64.tar.gz")+"\n  local_installer: "+filepath.Join(dir, "install.sh")+"\n", 1)
	}
	c, err := loadSeedConfig(writeSeedConfig(t, local))
	if err != nil {
		t.Fatal(err)
	}
	in, err := c.inputs(dir)
	if err != nil {
		t.Fatal(err)
	}
	sum := func(b string) string { h := sha256.Sum256([]byte(b)); return hex.EncodeToString(h[:]) }
	want := map[string]string{
		bootstrap.SettingReleaseSource:   bootstrap.ReleaseSourceLocal,
		bootstrap.SettingReleaseVersion:  "v0.1.0-SNAPSHOT-abc1234",
		bootstrap.SettingArchiveSHA256:   sum("archive"),
		bootstrap.SettingInstallerSHA256: sum("#!/bin/sh\n"),
		bootstrap.SettingChecksumsSHA256: sum(sum("archive") + "  munibot_0.1.0-SNAPSHOT-abc1234_linux_amd64.tar.gz\n"),
	}
	for k, v := range want {
		if in.Settings[k] != v {
			t.Errorf("%s = %q, want %q", k, in.Settings[k], v)
		}
	}

	// A pinned version that disagrees with the archive is rejected.
	c, err = loadSeedConfig(writeSeedConfig(t, func(s string) string {
		return strings.Replace(local(s), "release:\n", "release:\n  version: v0.2.0\n", 1)
	}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.inputs(dir); err == nil || !strings.Contains(err.Error(), "release.version") {
		t.Fatalf("err = %v", err)
	}
}

func TestSeedHetznerServerArch(t *testing.T) {
	for _, c := range []struct{ typ, arch, want string }{
		{"cx22", "", "amd64"},
		{"CAX11", "", "arm64"},
		{"cpx31", "arm64", "arm64"},
		{"", "", ""},
	} {
		if got := (seedHetznerConfig{ServerType: c.typ, Architecture: c.arch}).serverArch(); got != c.want {
			t.Errorf("serverArch(%q, %q) = %q, want %q", c.typ, c.arch, got, c.want)
		}
	}
}
