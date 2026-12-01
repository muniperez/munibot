package hetzner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/muniperez/munibot/internal/seed"
)

const testToken = "synthetic-hetzner-token-0001"

type fakeResource map[string]any

// fakeAPI is a minimal in-memory Hetzner Cloud API.
type fakeAPI struct {
	t  *testing.T
	mu sync.Mutex

	servers   []fakeResource
	firewalls []fakeResource
	keys      []fakeResource
	nextID    int64

	creates         map[string]int // by kind
	setRules        int
	poweron         int
	userDataSeen    bool
	tokensSeen      map[string]bool
	failCreateAfter map[string]bool // kind → create the resource but answer 500 once
	startStatus     string          // status of newly created servers
	lastServerBody  map[string]any
	pendingPolls    int      // GET /servers/{id} calls that report the firewall pending
	setRulesBody    string   // raw body of the last set_rules call
	calls           []string // "METHOD last-path-segment" of mutating calls
	stall           time.Duration
}

func newFakeAPI(t *testing.T) (*fakeAPI, *httptest.Server) {
	f := &fakeAPI{t: t, creates: map[string]int{}, tokensSeen: map[string]bool{}, failCreateAfter: map[string]bool{}, startStatus: "running"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fakeAPI) id() int64 { f.nextID++; return 100 + f.nextID }

func (f *fakeAPI) writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakeAPI) apiError(w http.ResponseWriter, status int, code string) {
	f.writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": code}})
}

var okAction = map[string]any{"id": 1, "status": "success", "command": "x", "progress": 100}

func filter(list []fakeResource, key, value string) []fakeResource {
	if value == "" {
		return list
	}
	out := []fakeResource{}
	for _, r := range list {
		if fmt.Sprint(r[key]) == value {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.tokensSeen[tok] = true
	if tok != testToken {
		f.apiError(w, 401, "unauthorized")
		return
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		if strings.HasSuffix(r.URL.Path, "/set_rules") {
			f.setRulesBody = string(raw)
		}
	}
	if f.stall > 0 {
		time.Sleep(f.stall)
	}
	path := strings.Trim(r.URL.Path, "/")
	if r.Method == http.MethodPost {
		f.calls = append(f.calls, path)
	}
	q := r.URL.Query()
	parts := strings.Split(path, "/")

	switch {
	case path == "actions":
		f.writeJSON(w, 200, map[string]any{"actions": []any{okAction}})
	case path == "servers" && r.Method == http.MethodGet:
		f.writeJSON(w, 200, map[string]any{"servers": filter(f.servers, "name", q.Get("name"))})
	case path == "servers" && r.Method == http.MethodPost:
		f.lastServerBody = body
		_, f.userDataSeen = body["user_data"]
		f.creates["server"]++
		fwIDs := []any{}
		for _, fw := range asSlice(body["firewalls"]) {
			fwIDs = append(fwIDs, map[string]any{"id": fw.(map[string]any)["firewall"], "status": "applied"})
			if f.pendingPolls > 0 {
				fwIDs[len(fwIDs)-1].(map[string]any)["status"] = "pending"
			}
		}
		s := fakeResource{
			"id": f.id(), "name": body["name"], "status": f.startStatus, "labels": body["labels"],
			"server_type": map[string]any{"name": body["server_type"]},
			"location":    map[string]any{"name": body["location"]},
			"image":       map[string]any{"name": body["image"]},
			"public_net": map[string]any{
				"ipv4": map[string]any{"ip": "192.0.2.10"}, "ipv6": map[string]any{"ip": "2001:db8::/64"},
				"firewalls": fwIDs,
			},
		}
		f.servers = append(f.servers, s)
		if f.failCreateAfter["server"] {
			f.failCreateAfter["server"] = false
			f.apiError(w, 500, "server_error")
			return
		}
		f.writeJSON(w, 201, map[string]any{"server": s, "action": okAction, "next_actions": []any{}})
	case len(parts) == 2 && parts[0] == "servers" && r.Method == http.MethodGet:
		for _, s := range f.servers {
			if fmt.Sprint(s["id"]) == parts[1] {
				if f.pendingPolls > 0 {
					f.pendingPolls--
					if f.pendingPolls == 0 {
						markApplied(s)
					}
				}
				f.writeJSON(w, 200, map[string]any{"server": s})
				return
			}
		}
		f.apiError(w, 404, "not_found")
	case len(parts) == 4 && parts[0] == "servers" && parts[3] == "poweron":
		f.poweron++
		for _, s := range f.servers {
			if fmt.Sprint(s["id"]) == parts[1] {
				s["status"] = "running"
			}
		}
		f.writeJSON(w, 201, map[string]any{"action": okAction})
	case path == "firewalls" && r.Method == http.MethodGet:
		f.writeJSON(w, 200, map[string]any{"firewalls": filter(f.firewalls, "name", q.Get("name"))})
	case path == "firewalls" && r.Method == http.MethodPost:
		f.creates["firewall"]++
		rules := body["rules"]
		if rules == nil {
			rules = []any{}
		}
		fw := fakeResource{"id": f.id(), "name": body["name"], "labels": body["labels"], "rules": rules}
		f.firewalls = append(f.firewalls, fw)
		f.writeJSON(w, 201, map[string]any{"firewall": fw, "actions": []any{}})
	case len(parts) == 4 && parts[0] == "firewalls" && parts[3] == "set_rules":
		f.setRules++
		for _, fw := range f.firewalls {
			if fmt.Sprint(fw["id"]) == parts[1] {
				fw["rules"] = body["rules"]
			}
		}
		f.writeJSON(w, 201, map[string]any{"actions": []any{okAction}})
	case len(parts) == 4 && parts[0] == "firewalls" && parts[3] == "apply_to_resources":
		for _, res := range asSlice(body["apply_to"]) {
			sid := fmt.Sprint(int64(res.(map[string]any)["server"].(map[string]any)["id"].(float64)))
			for _, s := range f.servers {
				if fmt.Sprint(s["id"]) == sid {
					pn := s["public_net"].(map[string]any)
					pn["firewalls"] = append(asSlice(pn["firewalls"]), map[string]any{"id": json.Number(parts[1]), "status": "applied"})
				}
			}
		}
		f.writeJSON(w, 201, map[string]any{"actions": []any{okAction}})
	case path == "ssh_keys" && r.Method == http.MethodGet:
		list := filter(f.keys, "name", q.Get("name"))
		list = filter(list, "fingerprint", q.Get("fingerprint"))
		f.writeJSON(w, 200, map[string]any{"ssh_keys": list})
	case path == "ssh_keys" && r.Method == http.MethodPost:
		f.creates["ssh_key"]++
		pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(body["public_key"].(string)))
		if err != nil {
			f.apiError(w, 422, "invalid_input")
			return
		}
		k := fakeResource{"id": f.id(), "name": body["name"], "labels": body["labels"],
			"fingerprint": strings.TrimPrefix(ssh.FingerprintLegacyMD5(pub), "MD5:")}
		f.keys = append(f.keys, k)
		f.writeJSON(w, 201, map[string]any{"ssh_key": k})
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		f.apiError(w, 404, "not_found")
	}
}

func markApplied(s fakeResource) {
	for _, fw := range asSlice(s["public_net"].(map[string]any)["firewalls"]) {
		fw.(map[string]any)["status"] = "applied"
	}
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}

func testKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sp, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp)))
}

func inputs(key string) seed.Inputs {
	settings := map[string]string{SettingServerType: "cx22", SettingImage: "debian-12"}
	if key != "" {
		settings[SettingSSHPublicKey] = key
	}
	return seed.Inputs{
		InstanceID: "inst-1",
		Provider:   seed.ProviderTarget{Name: ProviderName, Project: "demo", Region: "fsn1"},
		Settings:   settings,
		Access:     seed.Access{Mode: seed.AccessTailscale, NodeName: "munibot", Hostname: "munibot.example.ts.net"},
		Owner:      seed.Owner{Method: "tailscale_whois"},
		Secrets:    []seed.SecretRef{{Purpose: TokenPurpose, Source: "env", Ref: "MUNIBOT_TEST_HCLOUD"}},
	}
}

func newEngine(t *testing.T, j seed.Journal, endpoint string, mods ...func(*Config)) *seed.Engine {
	t.Helper()
	cfg := Config{Endpoint: endpoint, PollInterval: time.Millisecond, ServerTimeout: 2 * time.Second}
	for _, m := range mods {
		m(&cfg)
	}
	n := 0
	e, err := seed.New(seed.Config{
		Journal: j,
		Stages:  Stages(cfg),
		Secrets: seed.SecretSourceFunc(func(context.Context, seed.SecretRef) (seed.Secret, error) {
			return seed.NewSecret(testToken), nil
		}),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Retry:    seed.RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: time.Millisecond},
		Sleep:    func(context.Context, time.Duration) error { return nil },
		NewRunID: func() string { n++; return "run-" + strconv.Itoa(n) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func planAndApply(t *testing.T, e *seed.Engine, in seed.Inputs) (*seed.Run, error) {
	t.Helper()
	ctx := context.Background()
	p, d, err := e.Plan(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	return e.Apply(ctx, seed.ApplyRequest{RunID: p.RunID, Digest: string(d), Actor: "test"})
}

func resourceFor(run *seed.Run, kind string) (seed.ResourceRef, bool) {
	for _, r := range run.Resources {
		if r.Kind == kind {
			return r, true
		}
	}
	return seed.ResourceRef{}, false
}

func TestApplyCreatesResources(t *testing.T) {
	f, srv := newFakeAPI(t)
	j := seed.NewMemoryJournal()
	run, err := planAndApply(t, newEngine(t, j, srv.URL), inputs(testKey(t)))
	if err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"server", "firewall", "ssh_key"} {
		r, ok := resourceFor(run, kind)
		if !ok || !r.Created || r.ExternalID == "" {
			t.Errorf("resource %s not recorded as created: %+v", kind, r)
		}
		if f.creates[kind] != 1 {
			t.Errorf("%s creates = %d, want 1", kind, f.creates[kind])
		}
	}
	for _, k := range []string{OutputSSHKeyID, OutputFirewallID, OutputServerID, OutputServerIPv4} {
		if run.Outputs[k] == "" {
			t.Errorf("output %s not recorded", k)
		}
	}
	if run.Outputs[OutputServerIPv4] != "192.0.2.10" {
		t.Errorf("ipv4 = %q", run.Outputs[OutputServerIPv4])
	}
	if f.userDataSeen {
		t.Error("server create must not send user_data")
	}
	if len(f.firewalls[0]["rules"].([]any)) != 0 && f.firewalls[0]["rules"] != nil {
		t.Errorf("tailscale mode must have no inbound rules: %v", f.firewalls[0]["rules"])
	}
	labels := f.lastServerBody["labels"].(map[string]any)
	if labels[LabelInstance] != "inst-1" || labels[LabelRun] != run.ID {
		t.Errorf("labels = %v", labels)
	}
	evs, _ := j.Events(context.Background(), run.ID)
	raw, _ := json.Marshal(evs)
	if strings.Contains(string(raw), testToken) {
		t.Error("token leaked into journal")
	}
}

func TestUncertainCreateDoesNotDuplicate(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.failCreateAfter["server"] = true
	run, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	if f.creates["server"] != 1 {
		t.Fatalf("server creates = %d, want 1 (reconcile by name after lost response)", f.creates["server"])
	}
	if r, _ := resourceFor(run, "server"); !r.Created {
		t.Errorf("server should be attributed to this run: %+v", r)
	}
	if f.creates["ssh_key"] != 0 {
		t.Error("no ssh key requested, none must be created")
	}
}

func TestReuseExistingRecordsResourcesAndOutputs(t *testing.T) {
	f, srv := newFakeAPI(t)
	e := newEngine(t, seed.NewMemoryJournal(), srv.URL)
	if _, err := planAndApply(t, e, inputs("")); err != nil {
		t.Fatal(err)
	}
	// A new run (new run ID) finds everything done and must still journal it.
	run, err := planAndApply(t, e, inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	if f.creates["server"] != 1 || f.creates["firewall"] != 1 {
		t.Fatalf("second run created resources: %v", f.creates)
	}
	for _, kind := range []string{"server", "firewall"} {
		r, ok := resourceFor(run, kind)
		if !ok || r.Created {
			t.Errorf("%s should be recorded as reused: %+v", kind, r)
		}
	}
	if run.Outputs[OutputServerID] == "" || run.Outputs[OutputFirewallID] == "" {
		t.Errorf("outputs not re-recorded: %v", run.Outputs)
	}
}

func TestForeignServerBlocksRun(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.servers = append(f.servers, fakeResource{"id": 7, "name": "munibot-inst-1", "status": "running", "labels": map[string]any{}})
	_, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs(""))
	if err == nil {
		t.Fatal("expected blocked run")
	}
	if !seedErrorIs(err, seed.ErrNeedsOperator) {
		t.Fatalf("err = %v, want operator-action failure", err)
	}
	if f.creates["server"] != 0 {
		t.Error("must not create or replace a foreign server")
	}
}

func seedErrorIs(err, target error) bool { return errors.Is(err, target) }

func TestBadTokenNeedsOperator(t *testing.T) {
	_, srv := newFakeAPI(t)
	e, err := seed.New(seed.Config{
		Journal: seed.NewMemoryJournal(),
		Stages:  Stages(Config{Endpoint: srv.URL}),
		Secrets: seed.SecretSourceFunc(func(context.Context, seed.SecretRef) (seed.Secret, error) {
			return seed.NewSecret("wrong-token"), nil
		}),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := planAndApply(t, e, inputs("")); !seedErrorIs(err, seed.ErrNeedsOperator) {
		t.Fatalf("err = %v, want operator-action failure", err)
	}
}

func TestPublicAccessFirewallRuleAndDrift(t *testing.T) {
	f, srv := newFakeAPI(t)
	// Pre-existing owned firewall with no rules drifts from the public plan.
	f.firewalls = append(f.firewalls, fakeResource{"id": 5, "name": "munibot-inst-1-fw",
		"labels": map[string]any{LabelInstance: "inst-1", LabelRun: "old"}, "rules": []any{}})
	in := inputs("")
	in.Access.Mode = seed.AccessPublic
	e := newEngine(t, seed.NewMemoryJournal(), srv.URL)
	p, _, err := e.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	var fw seed.StagePlan
	for _, s := range p.Stages {
		if s.Name == StageFirewall {
			fw = s
		}
	}
	if len(fw.Exposures) != 1 || fw.Exposures[0].Port != "443" {
		t.Fatalf("exposures = %+v", fw.Exposures)
	}
	if _, err := planAndApply(t, e, in); err != nil {
		t.Fatal(err)
	}
	if f.setRules != 1 || f.creates["firewall"] != 0 {
		t.Errorf("setRules=%d firewallCreates=%d", f.setRules, f.creates["firewall"])
	}
	if len(asSlice(f.firewalls[0]["rules"])) != 1 {
		t.Errorf("rules = %v", f.firewalls[0]["rules"])
	}
}

func TestExistingOffServerIsPoweredOnAndFirewallAttached(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.servers = append(f.servers, fakeResource{
		"id": 9, "name": "munibot-inst-1", "status": "off",
		"server_type": map[string]any{"name": "cx22"},
		"location":    map[string]any{"name": "fsn1"},
		"labels":      map[string]any{LabelInstance: "inst-1", LabelRun: "old"},
		"public_net":  map[string]any{"ipv4": map[string]any{"ip": "192.0.2.9"}, "firewalls": []any{}},
	})
	run, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	if f.poweron != 1 || f.creates["server"] != 0 {
		t.Errorf("poweron=%d creates=%d", f.poweron, f.creates["server"])
	}
	if r, _ := resourceFor(run, "server"); r.Created || r.ExternalID != "9" {
		t.Errorf("server record = %+v", r)
	}
	pn := f.servers[0]["public_net"].(map[string]any)
	if len(asSlice(pn["firewalls"])) != 1 {
		t.Errorf("firewall not attached: %v", pn["firewalls"])
	}
}

func TestPlanBlocksInvalidInputsWithoutSecrets(t *testing.T) {
	_, srv := newFakeAPI(t)
	in := inputs("not a key")
	delete(in.Settings, SettingServerType)
	p, _, err := newEngine(t, seed.NewMemoryJournal(), srv.URL).Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	if got := len(p.Blockers()); got != 2 {
		t.Fatalf("blockers = %d (%+v), want 2", got, p.Blockers())
	}
	for _, s := range p.Stages {
		for _, r := range s.Resources {
			if r.Action != seed.ActionCreate {
				t.Errorf("describe is offline; got action %q", r.Action)
			}
		}
	}
}

func ownedServer(id int, extra map[string]any) fakeResource {
	s := fakeResource{
		"id": id, "name": "munibot-inst-1", "status": "running",
		"labels":      map[string]any{LabelInstance: "inst-1", LabelRun: "old"},
		"server_type": map[string]any{"name": "cx22"},
		"location":    map[string]any{"name": "fsn1"},
		"public_net":  map[string]any{"ipv4": map[string]any{"ip": "192.0.2.9"}, "firewalls": []any{}},
	}
	for k, v := range extra {
		s[k] = v
	}
	return s
}

func TestPublicToPrivateSendsEmptyRules(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.firewalls = append(f.firewalls, fakeResource{"id": 5, "name": "munibot-inst-1-fw",
		"labels": map[string]any{LabelInstance: "inst-1", LabelRun: "old"},
		"rules":  []any{map[string]any{"direction": "in", "protocol": "tcp", "port": "443", "source_ips": []any{"0.0.0.0/0", "::/0"}}}})
	if _, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs("")); err != nil {
		t.Fatal(err)
	}
	if f.setRules != 1 || !strings.Contains(f.setRulesBody, `"rules":[]`) {
		t.Fatalf("setRules=%d body=%s, want empty array", f.setRules, f.setRulesBody)
	}
}

func TestSharedFirewallBlocksRuleChange(t *testing.T) {
	for name, applied := range map[string]any{
		"other server":   map[string]any{"type": "server", "server": map[string]any{"id": 999}},
		"label selector": map[string]any{"type": "label_selector", "label_selector": map[string]any{"selector": "env=prod"}},
	} {
		t.Run(name, func(t *testing.T) {
			f, srv := newFakeAPI(t)
			f.firewalls = append(f.firewalls, fakeResource{"id": 5, "name": "munibot-inst-1-fw",
				"labels":     map[string]any{LabelInstance: "inst-1"},
				"rules":      []any{map[string]any{"direction": "in", "protocol": "tcp", "port": "22", "source_ips": []any{"0.0.0.0/0"}}},
				"applied_to": []any{applied}})
			_, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs(""))
			if !errors.Is(err, seed.ErrNeedsOperator) || f.setRules != 0 {
				t.Fatalf("err=%v setRules=%d, want blocked without changes", err, f.setRules)
			}
		})
	}
}

func TestServerPlanMismatchAndExtraFirewallBlock(t *testing.T) {
	cases := map[string]fakeResource{
		"type":     ownedServer(9, map[string]any{"server_type": map[string]any{"name": "cx52"}}),
		"location": ownedServer(9, map[string]any{"location": map[string]any{"name": "nbg1"}}),
		"extra firewall": ownedServer(9, map[string]any{"public_net": map[string]any{
			"ipv4":      map[string]any{"ip": "192.0.2.9"},
			"firewalls": []any{map[string]any{"id": 4242, "status": "applied"}}}}),
	}
	for name, existing := range cases {
		t.Run(name, func(t *testing.T) {
			f, srv := newFakeAPI(t)
			f.servers = append(f.servers, existing)
			_, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs(""))
			if !errors.Is(err, seed.ErrNeedsOperator) || f.creates["server"] != 0 || f.poweron != 0 {
				t.Fatalf("err=%v creates=%d poweron=%d", err, f.creates["server"], f.poweron)
			}
		})
	}
}

func TestFirewallAttachedBeforePowerOn(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.servers = append(f.servers, ownedServer(9, map[string]any{"status": "off"}))
	if _, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs("")); err != nil {
		t.Fatal(err)
	}
	attach, power := -1, -1
	for i, c := range f.calls {
		if strings.HasSuffix(c, "apply_to_resources") {
			attach = i
		}
		if strings.HasSuffix(c, "poweron") {
			power = i
		}
	}
	if attach < 0 || power < 0 || attach > power {
		t.Fatalf("calls = %v, want firewall attach before poweron", f.calls)
	}
}

func TestPendingFirewallWaitsUntilApplied(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.pendingPolls = 3
	run, err := planAndApply(t, newEngine(t, seed.NewMemoryJournal(), srv.URL), inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	if f.pendingPolls != 0 || run.Outputs[OutputServerID] == "" {
		t.Errorf("pendingPolls=%d outputs=%v", f.pendingPolls, run.Outputs)
	}
}

func TestStalledRequestsTimeOutAsRetryable(t *testing.T) {
	f, srv := newFakeAPI(t)
	f.stall = 300 * time.Millisecond
	e := newEngine(t, seed.NewMemoryJournal(), srv.URL, func(c *Config) { c.CallTimeout = 20 * time.Millisecond })
	_, err := planAndApply(t, e, inputs(""))
	if !errors.Is(err, seed.ErrRecoverable) || errors.Is(err, seed.ErrNeedsOperator) {
		t.Fatalf("err = %v, want recoverable failure", err)
	}
}

func TestUserDataIsPassedAndOutputKey(t *testing.T) {
	f, srv := newFakeAPI(t)
	e := newEngine(t, seed.NewMemoryJournal(), srv.URL, func(c *Config) { c.UserData = []byte("#cloud-config\n{}\n") })
	run, err := planAndApply(t, e, inputs(""))
	if err != nil {
		t.Fatal(err)
	}
	if f.lastServerBody["user_data"] != "#cloud-config\n{}\n" {
		t.Errorf("user_data = %v", f.lastServerBody["user_data"])
	}
	if run.Outputs["server.ipv4"] != "192.0.2.10" {
		t.Errorf("outputs = %v", run.Outputs)
	}
}

func TestBootstrapSSHOpenedThenClosed(t *testing.T) {
	f, srv := newFakeAPI(t)
	cfg := Config{Endpoint: srv.URL, PollInterval: time.Millisecond, ServerTimeout: 2 * time.Second}
	stages := append(Stages(cfg), CloseBootstrapSSH(cfg))
	n := 0
	e, err := seed.New(seed.Config{
		Journal: seed.NewMemoryJournal(), Stages: stages,
		Secrets:  seed.SecretSourceFunc(func(context.Context, seed.SecretRef) (seed.Secret, error) { return seed.NewSecret(testToken), nil }),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewRunID: func() string { n++; return "run-" + strconv.Itoa(n) },
	})
	if err != nil {
		t.Fatal(err)
	}
	in := inputs("")
	in.Settings[SettingBootstrapSSH] = "true"
	p, _, err := e.Plan(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	var temp bool
	for _, s := range p.Stages {
		for _, x := range s.Exposures {
			temp = temp || (x.Port == "22" && x.Temporary && x.RemovalCheck != "")
		}
	}
	if !temp {
		t.Fatal("plan must itemize the temporary SSH exposure with a removal check")
	}
	run, err := planAndApply(t, e, in)
	if err != nil {
		t.Fatal(err)
	}
	if run.Outputs[OutputSSHClosed] != "true" {
		t.Errorf("outputs = %v", run.Outputs)
	}
	if f.setRules != 1 || len(asSlice(f.firewalls[0]["rules"])) != 0 {
		t.Errorf("setRules=%d rules=%v, want SSH rule created then removed", f.setRules, f.firewalls[0]["rules"])
	}
	if !strings.Contains(f.setRulesBody, `"rules":[]`) {
		t.Errorf("close body = %s", f.setRulesBody)
	}
}
