package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/seed"
)

const (
	publicIP      = "203.0.113.10"
	tailnetIP     = "100.64.0.7"
	hostKey       = "tskey-auth-synthetic-host-000000"
	daemonKey     = "tskey-auth-synthetic-daemon-111111"
	daemonDNS     = "munibot.example-tailnet.ts.net"
	daemonNodeID  = "nDaemon1CNTRL"
	ownerLogin    = "owner@example.com"
	ownerUserID   = "4242"
	wantConsole   = "https://" + daemonDNS
	wantEnrollURL = wantConsole + "/enroll"
	publicSSHKey  = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPublicHostKeySynthetic"
	tailnetSSHKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITailnetHostKeySynthetic"
)

type call struct {
	target Target
	cmd    Command
}

// fakeHost simulates a Debian host by command name. It never runs a shell.
// Like OpenSSH, it refuses connections whose pinned keys do not include the
// key the endpoint presents, and once the firewall is enabled it drops
// public SSH when lockdown is set.
type fakeHost struct {
	mu sync.Mutex

	ready, docker, munibot, egressProxy, postgres, tsHost, daemon, firewall bool
	lockdown                                                                bool
	munibotVersion                                                          string
	publicListener                                                          bool
	ufwExtraRule, ufwSavedRule                                              string
	daemonDNS                                                               string
	ownerVisible                                                            bool
	enrollState                                                             string
	enrollRecord                                                            string
	transportFail                                                           map[string]int
	munibotApplyExit                                                        int
	munibotApplyErr                                                         string
	presentedKey                                                            string

	// staged holds local release artifacts uploaded by release.upload.
	staged                           map[string][]byte
	stagedAtInstall                  int
	munibotApplyCmd                  string
	config, hostKeyGot, daemonKeyGot string
	calls                            []call
	scans                            []Target
	applies                          map[string]int
}

func newFakeHost() *fakeHost {
	return &fakeHost{
		enrollState: "none", applies: map[string]int{}, transportFail: map[string]int{}, staged: map[string][]byte{},
		lockdown: true, daemonDNS: daemonDNS, ownerVisible: true, presentedKey: publicSSHKey,
	}
}

// configured returns a host where every stage's postcondition already holds
// and public SSH is still reachable.
func configuredHost() *fakeHost {
	h := newFakeHost()
	h.ready, h.docker, h.munibot, h.egressProxy, h.postgres, h.tsHost, h.daemon, h.firewall = true, true, true, true, true, true, true, true
	h.lockdown = false
	h.munibotVersion = "1.2.3"
	h.enrollState = "pending"
	h.enrollRecord = fmt.Sprintf(`{"version":1,"code_sha256":"%064x","tailscale_user_id":"%s","tailscale_login_name":"%s","expires_at":"2030-01-01T00:00:00Z","run_id":"old"}`, 1, ownerUserID, ownerLogin)
	return h
}

func (f *fakeHost) status() string {
	st := tsStatus{BackendState: "Running", Self: &tsPeer{ID: "nHost1CNTRL", HostName: "munibot-host", DNSName: "munibot-host.example-tailnet.ts.net.", TailscaleIPs: []string{tailnetIP, "fd7a:115c:a1e0::7"}}}
	st.Peer = map[string]*tsPeer{"k1": {ID: "nLaptopCNTRL", HostName: "laptop", DNSName: "laptop.example-tailnet.ts.net.", Online: true}}
	st.User = map[string]tsUser{"1": {ID: "1", LoginName: "tagged-devices"}}
	if f.ownerVisible {
		st.User[ownerUserID] = tsUser{ID: ownerUserID, LoginName: ownerLogin}
	}
	if f.daemon {
		st.Peer["k2"] = &tsPeer{ID: daemonNodeID, HostName: "munibot", DNSName: f.daemonDNS + ".", TailscaleIPs: []string{"100.64.0.8"}, Online: true}
		// A device with the same OS host name must never be mistaken for
		// the daemon.
		st.Peer["k3"] = &tsPeer{ID: "nImpostorCNTRL", HostName: "munibot", DNSName: "munibot-2.example-tailnet.ts.net.", Online: true}
	}
	b, _ := json.Marshal(st)
	return string(b)
}

func ok(out string) (Result, error) { return Result{Stdout: out}, nil }
func code(c int) (Result, error)    { return Result{ExitCode: c}, nil }

func (f *fakeHost) ScanHostKeys(_ context.Context, t Target) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scans = append(f.scans, t)
	if t.Host != publicIP {
		return nil, fmt.Errorf("unexpected scan of %s", t.Host)
	}
	return []string{f.presentedKey + " "}, nil
}

func (f *fakeHost) Run(ctx context.Context, t Target, c Command) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{t, c})
	presented := f.presentedKey
	switch {
	case t.Host == tailnetIP:
		presented = tailnetSSHKey
	case f.lockdown && f.firewall:
		return Result{}, fmt.Errorf("%w: connection timed out", ErrTransport)
	}
	if !slices.Contains(t.HostKeys, presented) {
		return Result{}, fmt.Errorf("%w: host key verification failed", ErrTransport)
	}
	if f.transportFail[c.Name] > 0 {
		f.transportFail[c.Name]--
		return Result{}, fmt.Errorf("%w: connection reset", ErrTransport)
	}
	if strings.HasSuffix(c.Name, ".apply") {
		f.applies[strings.TrimSuffix(c.Name, ".apply")]++
	}
	switch c.Name {
	case "host_ready.check":
		if f.ready {
			return ok("")
		}
		return code(exitUnsatisfied)
	case "host_ready.apply":
		f.ready = true
	case "docker.check":
		if f.docker {
			return ok("27.3.1\n")
		}
		return code(exitUnsatisfied)
	case "docker.apply":
		f.docker = true
	case "munibot.check":
		if f.munibotVersion != "" {
			if f.munibotVersion != "1.2.3" {
				// Not the verified release binary.
				return code(exitNeedsOperator)
			}
			out := "version: " + f.munibotVersion + "\ncommit: abc\n"
			if f.munibot {
				return ok(out)
			}
			return Result{ExitCode: exitUnsatisfied, Stdout: out}, nil
		}
		return code(exitUnsatisfied)
	case "release.check":
		if len(f.staged) == 3 {
			return ok("")
		}
		return code(exitUnsatisfied)
	case "release.upload":
		_, rest, _ := strings.Cut(c.Script, `part="$staged/.`)
		name, _, _ := strings.Cut(rest, `.part"`)
		f.staged[name] = slices.Clone(c.Stdin)
	case "munibot.apply":
		f.stagedAtInstall, f.munibotApplyCmd = len(f.staged), c.Script
		if f.munibotApplyExit != 0 {
			return Result{ExitCode: f.munibotApplyExit, Stderr: f.munibotApplyErr}, nil
		}
		f.munibot, f.munibotVersion, f.config = true, "1.2.3", string(c.Stdin)
	case "egress_proxy.check":
		if f.egressProxy {
			return ok(strings.Repeat("a", 64) + "\n")
		}
		return code(exitUnsatisfied)
	case "egress_proxy.apply":
		f.egressProxy = true
	case "postgres.check":
		if f.postgres {
			return ok("16.4\n")
		}
		return code(exitUnsatisfied)
	case "postgres.apply":
		f.postgres = true
	case "tailscale_host.check":
		if f.tsHost {
			return ok(f.status())
		}
		return code(exitUnsatisfied)
	case "tailscale_host.host_keys":
		return ok(tailnetSSHKey + " root@host\n" + publicSSHKey + " root@host\n")
	case "tailscale_host.apply":
		f.tsHost, f.hostKeyGot = true, string(c.Stdin)
	case "daemon_tailnet.check":
		if f.daemon {
			return ok(daemonNodeID + "\n" + statusMark + "\n" + f.status())
		}
		return code(exitUnsatisfied)
	case "daemon_tailnet.apply":
		f.daemon, f.daemonKeyGot = true, string(c.Stdin)
	case "firewall.check":
		out := "Status: inactive\n"
		added := "(None)\n"
		if f.firewall {
			out = "Status: active\nDefault: deny (incoming), allow (outgoing), deny (routed)\n\nTo Action From\nAnywhere on tailscale0 ALLOW IN Anywhere\n"
			added = "ufw allow in on tailscale0\n"
		}
		return ok(out + f.ufwExtraRule + addedMark + "\nAdded user rules (see 'ufw status' for running firewall):\n" + added + f.ufwSavedRule)
	case "firewall.apply":
		f.firewall = true
	case "owner_enrollment.users":
		return ok(f.status())
	case "owner_enrollment.check":
		if f.enrollState == "none" {
			return ok("none\n")
		}
		return ok(f.enrollState + "\n" + f.enrollRecord)
	case "owner_enrollment.apply":
		f.enrollState, f.enrollRecord = "pending", string(c.Stdin)
	case "verify.check":
		if !f.daemon {
			return Result{ExitCode: exitUnsatisfied, Stdout: "munibot service is not active\n"}, nil
		}
		l := "LISTEN 0 4096 127.0.0.53%lo:53 0.0.0.0:*\nLISTEN 0 128 0.0.0.0:22 0.0.0.0:*\nLISTEN 0 244 127.0.0.1:5432 0.0.0.0:*\n"
		if f.publicListener {
			l += "LISTEN 0 4096 *:8080 *:*\n"
		}
		return ok("--- listeners\n" + l + "--- node\n" + daemonNodeID + "\n" + statusMark + "\n" + f.status())
	default:
		return Result{}, fmt.Errorf("unexpected command %q", c.Name)
	}
	return ok("")
}

// providerStage stands in for the Hetzner adapter and records the address
// and, optionally, host keys learned over an authenticated channel.
type providerStage struct{ hostKeys string }

func (providerStage) Name() string      { return "fake.server" }
func (providerStage) Phase() seed.State { return seed.StateProvisioning }
func (providerStage) Describe(context.Context, seed.PlanContext) (seed.StagePlan, error) {
	return seed.StagePlan{Outputs: []string{DefaultAddressOutput}}, nil
}
func (p providerStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	if p.hostKeys != "" {
		if err := sc.RecordOutput(ctx, DefaultHostKeysOutput, p.hostKeys); err != nil {
			return false, err
		}
	}
	return true, sc.RecordOutput(ctx, DefaultAddressOutput, publicIP)
}
func (providerStage) Apply(context.Context, *seed.StageContext) error { return nil }

// The synthetic published release v1.2.3 that fakeRelease serves.
var (
	installerBody = "#!/bin/sh\n# synthetic installer\n"
	checksumsBody = strings.Repeat("3", 64) + "  munibot_1.2.3_linux_amd64.tar.gz\n" + strings.Repeat("4", 64) + "  munibot_1.2.3_linux_arm64.tar.gz\n"
	installerSHA  = sha256Hex([]byte(installerBody))
	checksumsSHA  = sha256Hex([]byte(checksumsBody))
)

func testInputs() seed.Inputs {
	return seed.Inputs{
		InstanceID: "inst-1",
		Provider:   seed.ProviderTarget{Name: "fake", Project: "demo", Region: "r1"},
		Settings: map[string]string{
			SettingReleaseVersion:  "v1.2.3",
			SettingInstallerSHA256: installerSHA,
			SettingChecksumsSHA256: checksumsSHA,
		},
		Access: seed.Access{Mode: seed.AccessTailscale, NodeName: "munibot", Hostname: daemonDNS},
		Owner:  seed.Owner{Method: OwnerMethodEnrollmentCode, Identity: ownerLogin},
		Secrets: []seed.SecretRef{
			{Purpose: SecretHostAuthKey, Source: "env", Ref: "MUNIBOT_EXAMPLE_HOST_KEY"},
			{Purpose: SecretDaemonAuthKey, Source: "env", Ref: "MUNIBOT_EXAMPLE_DAEMON_KEY"},
		},
	}
}

type harness struct {
	t         *testing.T
	host      *fakeHost
	journal   *seed.MemoryJournal
	engine    *seed.Engine
	now       time.Time
	delivered []Enrollment
	probes    []string
	probeErr  error
	runID     string
	digest    string
	release   *fakeRelease
}

func newHarness(t *testing.T, h *fakeHost, provider ...providerStage) *harness {
	t.Helper()
	hs := &harness{t: t, host: h, journal: seed.NewMemoryJournal(), now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	hs.release = publishedRelease("v1.2.3")
	stages, err := Stages(Config{
		Runner:            h,
		ReleaseHTTPClient: &http.Client{Transport: hs.release},
		DeliverEnrollment: func(_ context.Context, e Enrollment) error {
			hs.delivered = append(hs.delivered, e)
			return nil
		},
		ProbeConsole: func(_ context.Context, url string) error {
			hs.probes = append(hs.probes, url)
			return hs.probeErr
		},
		Now:   func() time.Time { return hs.now },
		Sleep: func(context.Context, time.Duration) error { hs.now = hs.now.Add(5 * time.Second); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	secrets := seed.SecretSourceFunc(func(_ context.Context, ref seed.SecretRef) (seed.Secret, error) {
		switch ref.Purpose {
		case SecretHostAuthKey:
			return seed.NewSecret(hostKey), nil
		case SecretDaemonAuthKey:
			return seed.NewSecret(daemonKey), nil
		}
		return seed.Secret{}, errors.New("unknown secret")
	})
	ps := providerStage{}
	if len(provider) > 0 {
		ps = provider[0]
	}
	hs.engine, err = seed.New(seed.Config{
		Journal: hs.journal,
		Stages:  append([]seed.Stage{ps}, stages...),
		Secrets: secrets,
		Now:     func() time.Time { return hs.now },
		Sleep:   func(context.Context, time.Duration) error { return nil },
		Retry:   seed.RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond},
	})
	if err != nil {
		t.Fatal(err)
	}
	return hs
}

func (hs *harness) resume() (*seed.Run, error) {
	hs.t.Helper()
	return hs.engine.Resume(context.Background(), seed.ApplyRequest{RunID: hs.runID, Digest: hs.digest, Actor: "test"})
}

func (hs *harness) apply(in seed.Inputs) (*seed.Run, error) {
	hs.t.Helper()
	ctx := context.Background()
	p, d, err := hs.engine.Plan(ctx, in)
	if err != nil {
		hs.t.Fatal(err)
	}
	hs.runID, hs.digest = p.RunID, string(d)
	return hs.engine.Apply(ctx, seed.ApplyRequest{RunID: p.RunID, Digest: string(d), Actor: "test"})
}

func TestFreshHostBootstrap(t *testing.T) {
	hs := newHarness(t, newFakeHost())
	run, err := hs.apply(testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if run.State != seed.StateComplete {
		t.Fatalf("state = %s", run.State)
	}
	f := hs.host
	for _, name := range []string{"host_ready", "docker", "munibot", "egress_proxy", "postgres", "tailscale_host", "daemon_tailnet", "firewall", "owner_enrollment"} {
		if f.applies[name] != 1 {
			t.Errorf("%s applied %d times, want 1", name, f.applies[name])
		}
	}
	want := map[string]string{
		OutputHostTailnetIP:    tailnetIP,
		OutputDaemonDNSName:    daemonDNS,
		OutputConsoleURL:       wantConsole,
		OutputEnrollmentURL:    wantEnrollURL,
		OutputMuniBotVersion:   "1.2.3",
		OutputEgressProxyImage: strings.Repeat("a", 64),
		OutputEnrollExpiresAt:  "2026-12-01T13:00:00Z",
		OutputDaemonNodeID:     daemonNodeID,
		OutputOwnerUserID:      ownerUserID,
		OutputHostSSHKeys:      publicSSHKey,
		OutputTailnetSSHKeys:   publicSSHKey + "\n" + tailnetSSHKey,
	}
	for k, v := range want {
		if run.Outputs[k] != v {
			t.Errorf("output %s = %q, want %q", k, run.Outputs[k], v)
		}
	}

	// Auth keys reach the host only on stdin.
	if f.hostKeyGot != hostKey || f.daemonKeyGot != daemonKey {
		t.Errorf("auth keys were not delivered on stdin")
	}
	if !strings.Contains(f.config, "file: "+daemonAuthKeyPath) || !strings.Contains(f.config, "hostname: munibot") {
		t.Errorf("config = %q", f.config)
	}

	// Host keys are scanned once, before any command runs. Stages use the
	// public address until the tailnet address is recorded and the tailnet
	// afterwards, including the firewall lockdown.
	if len(f.scans) != 1 {
		t.Errorf("scanned host keys %d times, want 1", len(f.scans))
	}
	tailnet := false
	for _, c := range f.calls {
		if c.target.Host == tailnetIP {
			tailnet = true
		}
		if tailnet && c.target.Host != tailnetIP || c.target.User != "root" {
			t.Errorf("%s ran on %s@%s after the tailnet address was recorded", c.cmd.Name, c.target.User, c.target.Host)
		}
		if strings.HasPrefix(c.cmd.Name, "daemon_tailnet.") && !tailnet {
			t.Errorf("%s ran on the public address", c.cmd.Name)
		}
	}
	if len(hs.probes) == 0 || hs.probes[len(hs.probes)-1] != wantConsole {
		t.Errorf("console probes = %v", hs.probes)
	}

	// The operator received exactly one code whose hash, not value, is on
	// the host.
	if len(hs.delivered) != 1 {
		t.Fatalf("delivered %d codes", len(hs.delivered))
	}
	got := hs.delivered[0]
	code := got.Code.Reveal()
	if got.URL != wantEnrollURL || !got.ExpiresAt.Equal(time.Date(2026, 12, 1, 13, 0, 0, 0, time.UTC)) {
		t.Errorf("enrollment = %+v", got)
	}
	var rec EnrollmentRecord
	if err := json.Unmarshal([]byte(f.enrollRecord), &rec); err != nil {
		t.Fatal(err)
	}
	if rec.CodeSHA256 != HashEnrollmentCode(code) || rec.RunID != run.ID || rec.TailscaleUserID != ownerUserID {
		t.Errorf("record = %+v", rec)
	}
	if HashEnrollmentCode(strings.ToLower(strings.ReplaceAll(code, "-", " "))) != rec.CodeSHA256 {
		t.Error("hash does not normalize typed codes")
	}

	// No secret appears in scripts, the enrollment record, or the journal.
	events, err := hs.journal.Events(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	journal, _ := json.Marshal(events)
	haystacks := []string{string(journal), f.enrollRecord, CloudInit()}
	for _, c := range f.calls {
		haystacks = append(haystacks, c.cmd.Script)
	}
	for _, s := range haystacks {
		for _, secret := range []string{hostKey, daemonKey, code, NormalizeEnrollmentCode(code)} {
			if strings.Contains(s, secret) {
				t.Fatalf("secret leaked into %q", s)
			}
		}
	}
}

// A new run against an already bootstrapped host must not re-apply anything,
// re-issue the enrollment code, or miss any declared output.
func TestConfiguredHostReconcilesWithoutApplying(t *testing.T) {
	hs := newHarness(t, configuredHost())
	run, err := hs.apply(testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if run.State != seed.StateComplete {
		t.Fatalf("state = %s", run.State)
	}
	if len(hs.host.applies) != 0 || len(hs.delivered) != 0 {
		t.Fatalf("applies = %v, delivered = %d", hs.host.applies, len(hs.delivered))
	}
	for _, sp := range run.Plan.Stages {
		if rec := run.Stage(sp.Name); rec.Status != seed.StageSucceeded || !rec.Reconciled {
			t.Errorf("stage %s = %+v", sp.Name, rec)
		}
	}
	if run.Outputs[OutputEnrollExpiresAt] != "2030-01-01T00:00:00Z" {
		t.Errorf("expires_at = %q", run.Outputs[OutputEnrollExpiresAt])
	}
}

func TestUncertainApplyIsReconciled(t *testing.T) {
	f := newFakeHost()
	f.transportFail["docker.apply"] = 1
	hs := newHarness(t, f)
	run, err := hs.apply(testInputs())
	if err != nil {
		t.Fatal(err)
	}
	if run.State != seed.StateComplete || f.applies["docker"] != 1 {
		t.Fatalf("state = %s, docker applies = %d", run.State, f.applies["docker"])
	}
}

func TestEnrollmentLifecycle(t *testing.T) {
	t.Run("expired pending code is reissued", func(t *testing.T) {
		f := configuredHost()
		f.enrollRecord = `{"version":1,"code_sha256":"00","tailscale_user_id":"4242","expires_at":"2026-12-01T11:00:00Z"}`
		hs := newHarness(t, f)
		if _, err := hs.apply(testInputs()); err != nil {
			t.Fatal(err)
		}
		if len(hs.delivered) != 1 || f.applies["owner_enrollment"] != 1 {
			t.Fatalf("delivered %d, applies %d", len(hs.delivered), f.applies["owner_enrollment"])
		}
	})
	t.Run("consumed code is never reissued", func(t *testing.T) {
		f := configuredHost()
		f.enrollState = "consumed"
		f.enrollRecord = `{"version":1,"code_sha256":"00","tailscale_user_id":"4242","expires_at":"2026-12-01T11:00:00Z","consumed_at":"2026-12-01T10:30:00Z"}`
		hs := newHarness(t, f)
		in := testInputs()
		in.Owner.Identity = ownerUserID
		if _, err := hs.apply(in); err != nil {
			t.Fatal(err)
		}
		if len(hs.delivered) != 0 {
			t.Fatalf("delivered %d codes after enrollment", len(hs.delivered))
		}
	})
	t.Run("pending code for another user is reissued", func(t *testing.T) {
		f := configuredHost()
		f.enrollRecord = `{"version":1,"code_sha256":"00","tailscale_user_id":"7","expires_at":"2030-01-01T00:00:00Z"}`
		hs := newHarness(t, f)
		if _, err := hs.apply(testInputs()); err != nil {
			t.Fatal(err)
		}
		if len(hs.delivered) != 1 || !strings.Contains(f.enrollRecord, `"tailscale_user_id":"4242"`) {
			t.Fatalf("delivered %d, record %s", len(hs.delivered), f.enrollRecord)
		}
	})
}

func TestStopsForOperator(t *testing.T) {
	cases := map[string]func(*fakeHost){
		"different installed version": func(f *fakeHost) { f.munibotVersion = "1.0.0" },
		"public listener":             func(f *fakeHost) { f.publicListener = true },
		"public firewall rule":        func(f *fakeHost) { f.firewall, f.lockdown, f.ufwExtraRule = true, false, "22/tcp ALLOW IN Anywhere\n" },
		"saved public rule":           func(f *fakeHost) { f.ufwSavedRule = "ufw allow 22/tcp\n" },
		"daemon under another name":   func(f *fakeHost) { f.daemonDNS = "munibot-1.example-tailnet.ts.net" },
		"owner not on tailnet":        func(f *fakeHost) { f.ownerVisible = false },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFakeHost()
			mutate(f)
			hs := newHarness(t, f)
			run, err := hs.apply(testInputs())
			if !errors.Is(err, seed.ErrNeedsOperator) || run.State != seed.StateBlocked {
				t.Fatalf("err = %v, state = %s", err, run.State)
			}
			if name == "different installed version" && f.applies["munibot"] != 0 {
				t.Fatal("seed upgraded an existing installation")
			}
			if name == "saved public rule" && f.applies["firewall"] != 0 {
				t.Fatal("firewall enabled with a saved public rule")
			}
			if name == "owner not on tailnet" && len(hs.delivered) != 0 {
				t.Fatal("enrollment code issued for an unresolved owner")
			}
		})
	}
}

func TestPlanBlockers(t *testing.T) {
	cases := map[string]func(*seed.Inputs){
		"unpinned release":         func(in *seed.Inputs) { in.Settings[SettingReleaseVersion] = "latest" },
		"missing host key":         func(in *seed.Inputs) { in.Secrets = in.Secrets[1:] },
		"missing daemon key":       func(in *seed.Inputs) { in.Secrets = in.Secrets[:1] },
		"public access mode":       func(in *seed.Inputs) { in.Access.Mode = seed.AccessPublic },
		"other owner method":       func(in *seed.Inputs) { in.Owner.Method = "email" },
		"host node collision":      func(in *seed.Inputs) { in.Settings[SettingHostNodeName] = "munibot" },
		"hostname of another node": func(in *seed.Inputs) { in.Access.Hostname = "laptop.example-tailnet.ts.net" },
		"bare hostname":            func(in *seed.Inputs) { in.Access.Hostname = "munibot" },
		"missing installer digest": func(in *seed.Inputs) { delete(in.Settings, SettingInstallerSHA256) },
		"bad checksums digest":     func(in *seed.Inputs) { in.Settings[SettingChecksumsSHA256] = "abc" },
		"missing owner identity":   func(in *seed.Inputs) { in.Owner.Identity = "" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			in := testInputs()
			mutate(&in)
			hs := newHarness(t, newFakeHost())
			p, _, err := hs.engine.Plan(context.Background(), in)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Blockers()) == 0 {
				t.Fatal("plan has no blockers")
			}
			if _, err := hs.apply(in); !errors.Is(err, seed.ErrPlanBlocked) || len(hs.host.calls) != 0 {
				t.Fatalf("err = %v, host calls = %d", err, len(hs.host.calls))
			}
		})
	}
}

func TestPublicListeners(t *testing.T) {
	out := `LISTEN 0 4096 127.0.0.53%lo:53 0.0.0.0:*
LISTEN 0 128 [::]:22 [::]:*
LISTEN 0 128 [::1]:5432 [::]:*
LISTEN 0 128 100.101.102.103:443 0.0.0.0:*
LISTEN 0 128 [fd7a:115c:a1e0::1]:443 [::]:*
LISTEN 0 128 0.0.0.0:80 0.0.0.0:*
LISTEN 0 128 *:8443 *:*
LISTEN 0 128 203.0.113.10:5432 0.0.0.0:*
`
	got := strings.Join(publicListeners(out), ",")
	if got != "0.0.0.0:80,*:8443,203.0.113.10:5432" {
		t.Fatalf("public listeners = %s", got)
	}
}

// After lockdown, a resume rechecks every succeeded stage, including those
// that first ran over public SSH, through the tailnet.
func TestResumeAfterLockdownUsesTailnet(t *testing.T) {
	hs := newHarness(t, newFakeHost())
	hs.probeErr = errors.New("connection refused")
	run, err := hs.apply(testInputs())
	if !errors.Is(err, seed.ErrNeedsOperator) || run.State != seed.StateBlocked {
		t.Fatalf("err = %v, state = %s", err, run.State)
	}
	if run.Stage(StageVerify).Status == seed.StageSucceeded {
		t.Fatal("verify succeeded without a passing console probe")
	}
	hs.probeErr = nil
	before := len(hs.host.calls)
	run, err = hs.resume()
	if err != nil || run.State != seed.StateComplete {
		t.Fatalf("resume: err = %v, state = %s", err, run.State)
	}
	rechecked := false
	for _, c := range hs.host.calls[before:] {
		if c.target.Host != tailnetIP {
			t.Errorf("%s ran on %s after lockdown", c.cmd.Name, c.target.Host)
		}
		rechecked = rechecked || c.cmd.Name == "host_ready.check"
	}
	if !rechecked {
		t.Error("resume did not recheck the first host stage")
	}
}

func TestProviderHostKeys(t *testing.T) {
	t.Run("used instead of a scan", func(t *testing.T) {
		hs := newHarness(t, newFakeHost(), providerStage{hostKeys: publicSSHKey})
		run, err := hs.apply(testInputs())
		if err != nil || run.State != seed.StateComplete {
			t.Fatalf("err = %v, state = %s", err, run.State)
		}
		if len(hs.host.scans) != 0 {
			t.Fatalf("scanned %d times", len(hs.host.scans))
		}
	})
	t.Run("mismatch never sends secrets", func(t *testing.T) {
		f := newFakeHost()
		f.presentedKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAttacker"
		hs := newHarness(t, f, providerStage{hostKeys: publicSSHKey})
		run, err := hs.apply(testInputs())
		if err == nil || run.State == seed.StateComplete {
			t.Fatalf("err = %v, state = %s", err, run.State)
		}
		for _, c := range f.calls {
			if len(c.cmd.Stdin) > 0 {
				t.Fatalf("%s sent stdin to an unverified host", c.cmd.Name)
			}
		}
		if f.hostKeyGot != "" || f.daemonKeyGot != "" || len(f.applies) != 0 {
			t.Fatalf("host was changed: %v", f.applies)
		}
	})
}

func TestSupplyChainScripts(t *testing.T) {
	f := newFakeHost()
	hs := newHarness(t, f)
	if _, err := hs.apply(testInputs()); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{}
	for _, c := range f.calls {
		scripts[c.cmd.Name] = c.cmd.Script
	}
	ts := scripts["tailscale_host.apply"]
	if strings.Contains(ts, "install.sh") || strings.Contains(ts, "| sh") || !strings.Contains(ts, tailscaleKeyFingerprint) || !strings.Contains(ts, "signed-by=/etc/apt/keyrings/tailscale.gpg") {
		t.Errorf("tailscale install is not pinned to the signed apt repository:\n%s", ts)
	}
	if !strings.Contains(scripts["docker.apply"], dockerKeyFingerprint) {
		t.Error("docker signing key is not pinned")
	}
	mb := scripts["munibot.apply"]
	verify := strings.Index(mb, installerSHA+"  install.sh")
	checksums := strings.Index(mb, checksumsSHA+"  checksums.txt")
	run := strings.Index(mb, `sh "$dir/install.sh"`)
	if verify < 0 || checksums < 0 || run < verify || run < strings.Index(mb, `verify_release "$dir" || exit 4`) {
		t.Errorf("installer runs before it and the release are verified:\n%s", mb)
	}
	ep := scripts["egress_proxy.apply"]
	if !strings.Contains(ep, `mktemp -d`) || !strings.Contains(ep, `verify_release "$dir" || exit 4`) || strings.Contains(ep, `"$cache/$archive" -C`) || strings.Index(ep, `verify_release "$dir"`) > strings.Index(ep, "tar -xzf") || !strings.Contains(ep, EgressProxyImage) || strings.Contains(ep, "docker pull") {
		t.Errorf("egress proxy image is not imported from the verified release archive:\n%s", ep)
	}
	if !strings.Contains(scripts["munibot.check"], `cmp -s - /usr/local/bin/munibot`) {
		t.Error("munibot check runs the binary without verifying it")
	}
}

func TestUnapprovedSavedRules(t *testing.T) {
	out := `Added user rules (see 'ufw status' for running firewall):
ufw allow in on tailscale0
ufw allow 22/tcp
ufw limit ssh
ufw deny 25
ufw route allow in on eth0 out on docker0
`
	got := strings.Join(unapprovedSavedRules(out), ";")
	if got != "ufw allow 22/tcp;ufw limit ssh;ufw route allow in on eth0 out on docker0" {
		t.Fatalf("rules = %s", got)
	}
	if bad := unapprovedSavedRules("(None)\n"); len(bad) != 0 {
		t.Fatalf("rules = %v", bad)
	}
}

func TestHTTPSProbe(t *testing.T) {
	status := http.StatusOK
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != DefaultHealthPath {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	ctx := context.Background()
	if err := httpsProbe(srv.Client(), DefaultHealthPath)(ctx, srv.URL); err != nil {
		t.Fatalf("trusted healthy console: %v", err)
	}
	if err := httpsProbe(&http.Client{}, DefaultHealthPath)(ctx, srv.URL); err == nil {
		t.Error("untrusted certificate accepted")
	}
	status = http.StatusServiceUnavailable
	if err := httpsProbe(srv.Client(), DefaultHealthPath)(ctx, srv.URL); err == nil {
		t.Error("unhealthy console accepted")
	}
	if err := httpsProbe(srv.Client(), DefaultHealthPath)(ctx, "http://"+daemonDNS); err == nil {
		t.Error("plain HTTP accepted")
	}
}

func TestOpenSSHArgs(t *testing.T) {
	o := &OpenSSH{KnownHostsDir: t.TempDir()}
	tgt := Target{Host: publicIP, User: "admin", HostKeys: []string{publicSSHKey}}
	kh, content, err := o.knownHosts(tgt)
	if err != nil {
		t.Fatal(err)
	}
	if content != hostKeyAlias(tgt)+" "+publicSSHKey+"\n" {
		t.Errorf("known_hosts = %q", content)
	}
	args, err := o.args(tgt, Command{Script: "echo 'hi'", Stdin: []byte(hostKey)}, kh)
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"BatchMode=yes", "StrictHostKeyChecking=yes", "UpdateHostKeys=no", "GlobalKnownHostsFile=/dev/null", "UserKnownHostsFile=" + kh, "HostKeyAlias=" + hostKeyAlias(tgt), "-p 22", "-l admin"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
	if strings.Contains(joined, "accept-new") {
		t.Error("unknown host keys are accepted")
	}
	if args[len(args)-2] != publicIP || args[len(args)-1] != `sudo -n sh -c 'echo '\''hi'\'''` {
		t.Errorf("remote = %q", args[len(args)-2:])
	}
	if strings.Contains(joined, hostKey) {
		t.Error("stdin leaked into arguments")
	}
	if _, err := o.args(Target{Host: "-oProxyCommand=x", User: "root"}, Command{}, kh); err == nil {
		t.Error("option-like host accepted")
	}
	if _, _, err := o.knownHosts(Target{Host: publicIP, User: "root"}); err == nil {
		t.Error("connection without pinned keys allowed")
	}
	if _, _, err := o.knownHosts(Target{Host: publicIP, User: "root", HostKeys: []string{"bogus"}}); err == nil {
		t.Error("malformed pinned key accepted")
	}
}

func TestParseKeyscan(t *testing.T) {
	out := "# 203.0.113.10:22 SSH-2.0-OpenSSH_9.6\n203.0.113.10 ssh-rsa AAAArsa\n203.0.113.10 ssh-ed25519 AAAAed\n203.0.113.10 ssh-ed25519 AAAAed\n"
	if got := strings.Join(parseKeyscan(out), ","); got != "ssh-ed25519 AAAAed,ssh-rsa AAAArsa" {
		t.Fatalf("keys = %s", got)
	}
}

// Console Settings saves replace files in /etc/munibot by rename, so the
// hardened unit must keep it writable and bootstrap must hand it to munibot.
func TestConfigDirWritableByDaemon(t *testing.T) {
	unit, err := os.ReadFile("../../../deploy/systemd/munibot.service")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "\nReadWritePaths=/etc/munibot\n") {
		t.Error("munibot.service does not make /etc/munibot writable")
	}
	installer, err := os.ReadFile("../../../deploy/install.sh")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(installer), "install -d -o munibot -g munibot -m 0750 "+configDir+"\n") {
		t.Error("install.sh would revert /etc/munibot ownership on upgrade")
	}
	f := newFakeHost()
	hs := newHarness(t, f)
	if _, err := hs.apply(testInputs()); err != nil {
		t.Fatal(err)
	}
	scripts := map[string]string{}
	for _, c := range f.calls {
		scripts[c.cmd.Name] = c.cmd.Script
	}
	for name, wants := range map[string][]string{
		"munibot.apply":        {"install -d -o munibot -g munibot -m 0750 " + configDir, "install -d -o munibot -g munibot -m 0700 " + secretsDir, "chown munibot:munibot " + configPath + ".seed", "chmod 0640 " + configPath + ".seed"},
		"postgres.apply":       {"install -d -o munibot -g munibot -m 0700 " + secretsDir, "chown munibot:munibot " + databaseURLPath + ".seed", "chmod 0600 " + databaseURLPath + ".seed"},
		"daemon_tailnet.apply": {"install -d -o munibot -g munibot -m 0700 " + secretsDir, "chown munibot:munibot " + daemonAuthKeyPath + ".seed", "chmod 0600 " + daemonAuthKeyPath + ".seed"},
	} {
		for _, want := range wants {
			if !strings.Contains(scripts[name], want) {
				t.Errorf("%s missing %q:\n%s", name, want, scripts[name])
			}
		}
	}
}

func TestInstallerDownloadFailures(t *testing.T) {
	const testRelease = "v1.2.3"
	ok := newFakeHost()
	if _, err := newHarness(t, ok).apply(testInputs()); err != nil {
		t.Fatal(err)
	}
	mb := ""
	for _, c := range ok.calls {
		if c.cmd.Name == "munibot.apply" {
			mb = c.cmd.Script
		}
	}
	if strings.Contains(mb, "--fail") || !strings.Contains(mb, "404|410) ") || !strings.Contains(mb, "exit 4 ;;") {
		t.Errorf("downloads do not distinguish a definitive not-found:\n%s", mb)
	}
	t.Run("404 blocks for the operator without retries", func(t *testing.T) {
		f := newFakeHost()
		f.munibotApplyExit = exitNeedsOperator
		f.munibotApplyErr = "pinned artifact not found (HTTP 404): " + fmt.Sprintf(installScriptURL, testRelease) + " (release " + testRelease + ")"
		hs := newHarness(t, f)
		run, err := hs.apply(testInputs())
		if !errors.Is(err, seed.ErrNeedsOperator) || run.State != seed.StateBlocked {
			t.Fatalf("err = %v, state = %s", err, run.State)
		}
		if !strings.Contains(err.Error(), testRelease) || !strings.Contains(err.Error(), "install.sh") {
			t.Errorf("error does not name the artifact and tag: %v", err)
		}
		if n := countCalls(f, "munibot.apply"); n != 1 {
			t.Errorf("munibot.apply ran %d times, want 1", n)
		}
	})
	t.Run("5xx is retried", func(t *testing.T) {
		f := newFakeHost()
		f.munibotApplyExit = 22
		f.munibotApplyErr = "download failed with HTTP 503"
		hs := newHarness(t, f)
		run, err := hs.apply(testInputs())
		if errors.Is(err, seed.ErrNeedsOperator) || run.State == seed.StateBlocked {
			t.Fatalf("5xx blocked: err = %v, state = %s", err, run.State)
		}
		if n := countCalls(f, "munibot.apply"); n < 2 {
			t.Errorf("munibot.apply ran %d times, want retries", n)
		}
	})
}

func countCalls(f *fakeHost, name string) int {
	n := 0
	for _, c := range f.calls {
		if c.cmd.Name == name {
			n++
		}
	}
	return n
}

// fakeCurl installs a curl that records its arguments, prints code via -w
// semantics and exits rc.
func fakeCurl(t *testing.T, code string, rc int) (dir string) {
	t.Helper()
	dir = t.TempDir()
	body := fmt.Sprintf("#!/bin/sh\necho \"$@\" > %q\nprintf '%s'\nexit %d\n", filepath.Join(dir, "args"), code, rc)
	if err := os.WriteFile(filepath.Join(dir, "curl"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestFetchExitCodes(t *testing.T) {
	sh := releaseShell(settings{release: "v1.2.3", checksumsSHA: strings.Repeat("a", 64)})
	cases := []struct {
		name string
		code string
		rc   int
		want int
	}{
		{"ok", "200", 0, 0},
		{"404", "404", 0, exitNeedsOperator},
		{"410", "410", 0, exitNeedsOperator},
		{"503", "503", 0, 70},
		{"network", "000", 6, 70},
		{"curl exit 4 is not operator action", "", 4, 70},
		{"curl exit 3 is not unsatisfied", "", 3, 70},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := fakeCurl(t, c.code, c.rc)
			cmd := exec.Command("sh", "-c", "tag=v1.2.3\n"+sh+"\nfetch https://example.test/x "+filepath.Join(dir, "out"))
			cmd.Env = []string{"PATH=" + dir + ":/usr/bin:/bin"}
			err := cmd.Run()
			got := 0
			if ee, ok := err.(*exec.ExitError); ok {
				got = ee.ExitCode()
			} else if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("exit %d, want %d", got, c.want)
			}
			args, _ := os.ReadFile(filepath.Join(dir, "args"))
			if !strings.HasPrefix(string(args), "-q ") {
				t.Errorf("curl is not run with -q first: %q", args)
			}
		})
	}
}

func TestInstallerCurlShimRecordsNotFound(t *testing.T) {
	ok := newFakeHost()
	if _, err := newHarness(t, ok).apply(testInputs()); err != nil {
		t.Fatal(err)
	}
	var mb string
	for _, c := range ok.calls {
		if c.cmd.Name == "munibot.apply" {
			mb = c.cmd.Script
		}
	}
	_, rest, _ := strings.Cut(mb, "<<'SHIM'\n")
	shim, _, _ := strings.Cut(rest, "\nSHIM\n")
	for _, c := range []struct {
		code     string
		rc       int
		recorded bool
	}{{"404", 22, true}, {"410", 22, true}, {"503", 22, false}} {
		dir := fakeCurl(t, c.code, c.rc)
		shimPath := filepath.Join(dir, "shim")
		if err := os.WriteFile(shimPath, []byte(shim+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		notfound := filepath.Join(dir, "notfound")
		cmd := exec.Command("sh", shimPath, "--fail", "https://example.test/x?sig=secret")
		cmd.Env = []string{"REAL_CURL=" + filepath.Join(dir, "curl"), "SEED_NOTFOUND=" + notfound}
		err := cmd.Run()
		if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != c.rc {
			t.Fatalf("%s: err = %v, want exit %d", c.code, err, c.rc)
		}
		got, statErr := os.ReadFile(notfound)
		if (statErr == nil) != c.recorded {
			t.Errorf("%s: recorded = %v, want %v", c.code, statErr == nil, c.recorded)
		}
		if c.recorded && string(got) != c.code+" https://example.test/x\n" {
			t.Errorf("%s: recorded %q, want status and requested URL only", c.code, got)
		}
	}
}
