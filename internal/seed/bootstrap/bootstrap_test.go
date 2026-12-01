package bootstrap

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	wantConsole   = "https://" + daemonDNS
	wantEnrollURL = wantConsole + "/enroll"
)

type call struct {
	target Target
	cmd    Command
}

// fakeHost simulates a Debian host by command name. It never runs a shell.
type fakeHost struct {
	mu sync.Mutex

	ready, docker, munibot, postgres, tsHost, daemon, firewall bool
	munibotVersion                                             string
	publicListener                                             bool
	ufwExtraRule                                               string
	enrollState                                                string
	enrollRecord                                               string
	transportFail                                              map[string]int

	config, hostKeyGot, daemonKeyGot string
	calls                            []call
	applies                          map[string]int
}

func newFakeHost() *fakeHost {
	return &fakeHost{enrollState: "none", applies: map[string]int{}, transportFail: map[string]int{}}
}

// configured returns a host where every stage's postcondition already holds.
func configuredHost() *fakeHost {
	h := newFakeHost()
	h.ready, h.docker, h.munibot, h.postgres, h.tsHost, h.daemon, h.firewall = true, true, true, true, true, true, true
	h.munibotVersion = "1.2.3"
	h.enrollState = "pending"
	h.enrollRecord = fmt.Sprintf(`{"version":1,"code_sha256":"%064x","expires_at":"2030-01-01T00:00:00Z","run_id":"old"}`, 1)
	return h
}

func (f *fakeHost) status() string {
	st := tsStatus{BackendState: "Running", Self: &tsPeer{HostName: "munibot-host", DNSName: "munibot-host.example-tailnet.ts.net.", TailscaleIPs: []string{tailnetIP, "fd7a:115c:a1e0::7"}}}
	st.Peer = map[string]*tsPeer{"k1": {HostName: "laptop", Online: true}}
	if f.daemon {
		st.Peer["k2"] = &tsPeer{HostName: "munibot", DNSName: daemonDNS + ".", TailscaleIPs: []string{"100.64.0.8"}, Online: true}
	}
	b, _ := json.Marshal(st)
	return string(b)
}

func ok(out string) (Result, error) { return Result{Stdout: out}, nil }
func code(c int) (Result, error)    { return Result{ExitCode: c}, nil }

func (f *fakeHost) Run(ctx context.Context, t Target, c Command) (Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call{t, c})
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
			out := "version: " + f.munibotVersion + "\ncommit: abc\n"
			if f.munibot {
				return ok(out)
			}
			return Result{ExitCode: exitUnsatisfied, Stdout: out}, nil
		}
		return code(exitUnsatisfied)
	case "munibot.apply":
		f.munibot, f.munibotVersion, f.config = true, "1.2.3", string(c.Stdin)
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
	case "tailscale_host.apply":
		f.tsHost, f.hostKeyGot = true, string(c.Stdin)
	case "daemon_tailnet.check":
		if f.daemon {
			return ok(f.status())
		}
		return code(exitUnsatisfied)
	case "daemon_tailnet.apply":
		f.daemon, f.daemonKeyGot = true, string(c.Stdin)
	case "firewall.check":
		out := "Status: inactive\n"
		if f.firewall {
			out = "Status: active\nDefault: deny (incoming), allow (outgoing), deny (routed)\n\nTo Action From\nAnywhere on tailscale0 ALLOW IN Anywhere\n"
		}
		return ok(out + f.ufwExtraRule)
	case "firewall.apply":
		f.firewall = true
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
		return ok("--- listeners\n" + l + "--- tailscale\n" + f.status())
	default:
		return Result{}, fmt.Errorf("unexpected command %q", c.Name)
	}
	return ok("")
}

// providerStage stands in for the Hetzner adapter and records the address.
type providerStage struct{}

func (providerStage) Name() string      { return "fake.server" }
func (providerStage) Phase() seed.State { return seed.StateProvisioning }
func (providerStage) Describe(context.Context, seed.PlanContext) (seed.StagePlan, error) {
	return seed.StagePlan{Outputs: []string{DefaultAddressOutput}}, nil
}
func (providerStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	return true, sc.RecordOutput(ctx, DefaultAddressOutput, publicIP)
}
func (providerStage) Apply(context.Context, *seed.StageContext) error { return nil }

func testInputs() seed.Inputs {
	return seed.Inputs{
		InstanceID: "inst-1",
		Provider:   seed.ProviderTarget{Name: "fake", Project: "demo", Region: "r1"},
		Settings:   map[string]string{SettingReleaseVersion: "v1.2.3"},
		Access:     seed.Access{Mode: seed.AccessTailscale, NodeName: "munibot", Hostname: daemonDNS},
		Owner:      seed.Owner{Method: OwnerMethodEnrollmentCode},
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
}

func newHarness(t *testing.T, h *fakeHost) *harness {
	t.Helper()
	hs := &harness{t: t, host: h, journal: seed.NewMemoryJournal(), now: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)}
	stages, err := Stages(Config{
		Runner: h,
		DeliverEnrollment: func(_ context.Context, e Enrollment) error {
			hs.delivered = append(hs.delivered, e)
			return nil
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
	hs.engine, err = seed.New(seed.Config{
		Journal: hs.journal,
		Stages:  append([]seed.Stage{providerStage{}}, stages...),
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

func (hs *harness) apply(in seed.Inputs) (*seed.Run, error) {
	hs.t.Helper()
	ctx := context.Background()
	p, d, err := hs.engine.Plan(ctx, in)
	if err != nil {
		hs.t.Fatal(err)
	}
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
	for _, name := range []string{"host_ready", "docker", "munibot", "postgres", "tailscale_host", "daemon_tailnet", "firewall", "owner_enrollment"} {
		if f.applies[name] != 1 {
			t.Errorf("%s applied %d times, want 1", name, f.applies[name])
		}
	}
	want := map[string]string{
		OutputHostTailnetIP:   tailnetIP,
		OutputDaemonDNSName:   daemonDNS,
		OutputConsoleURL:      wantConsole,
		OutputEnrollmentURL:   wantEnrollURL,
		OutputMuniBotVersion:  "1.2.3",
		OutputEnrollExpiresAt: "2026-12-01T13:00:00Z",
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

	// Stages before the host joins the tailnet use the public address; the
	// rest, including the firewall lockdown, use the tailnet address.
	tailnetStage := false
	for _, c := range f.calls {
		if strings.HasPrefix(c.cmd.Name, "daemon_tailnet.") {
			tailnetStage = true
		}
		wantHost := publicIP
		if tailnetStage {
			wantHost = tailnetIP
		}
		if c.target.Host != wantHost || c.target.User != "root" {
			t.Errorf("%s ran on %s@%s, want root@%s", c.cmd.Name, c.target.User, c.target.Host, wantHost)
		}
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
	if rec.CodeSHA256 != HashEnrollmentCode(code) || rec.RunID != run.ID {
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
		f.enrollRecord = `{"version":1,"code_sha256":"00","expires_at":"2026-12-01T11:00:00Z"}`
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
		f.enrollRecord = `{"version":1,"code_sha256":"00","expires_at":"2026-12-01T11:00:00Z","consumed_at":"2026-12-01T10:30:00Z"}`
		hs := newHarness(t, f)
		if _, err := hs.apply(testInputs()); err != nil {
			t.Fatal(err)
		}
		if len(hs.delivered) != 0 {
			t.Fatalf("delivered %d codes after enrollment", len(hs.delivered))
		}
	})
}

func TestStopsForOperator(t *testing.T) {
	cases := map[string]func(*fakeHost){
		"different installed version": func(f *fakeHost) { f.munibotVersion = "1.0.0" },
		"public listener":             func(f *fakeHost) { f.publicListener = true },
		"public firewall rule":        func(f *fakeHost) { f.firewall = true; f.ufwExtraRule = "22/tcp ALLOW IN Anywhere\n" },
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
		})
	}
}

func TestPlanBlockers(t *testing.T) {
	cases := map[string]func(*seed.Inputs){
		"unpinned release":    func(in *seed.Inputs) { in.Settings[SettingReleaseVersion] = "latest" },
		"missing host key":    func(in *seed.Inputs) { in.Secrets = in.Secrets[1:] },
		"missing daemon key":  func(in *seed.Inputs) { in.Secrets = in.Secrets[:1] },
		"public access mode":  func(in *seed.Inputs) { in.Access.Mode = seed.AccessPublic },
		"other owner method":  func(in *seed.Inputs) { in.Owner.Method = "email" },
		"host node collision": func(in *seed.Inputs) { in.Settings[SettingHostNodeName] = "munibot" },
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

func TestOpenSSHArgs(t *testing.T) {
	o := &OpenSSH{KnownHostsFile: "/seed/known_hosts"}
	args, err := o.args(Target{Host: publicIP, User: "admin"}, Command{Script: "echo 'hi'", Stdin: []byte(hostKey)})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"BatchMode=yes", "StrictHostKeyChecking=accept-new", "UserKnownHostsFile=/seed/known_hosts", "-p 22", "-l admin"} {
		if !strings.Contains(joined, want) {
			t.Errorf("args %q missing %q", joined, want)
		}
	}
	if args[len(args)-2] != publicIP || args[len(args)-1] != `sudo -n sh -c 'echo '\''hi'\'''` {
		t.Errorf("remote = %q", args[len(args)-2:])
	}
	if strings.Contains(joined, hostKey) {
		t.Error("stdin leaked into arguments")
	}
	if _, err := o.args(Target{Host: "-oProxyCommand=x", User: "root"}, Command{}); err == nil {
		t.Error("option-like host accepted")
	}
}
