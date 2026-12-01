package app

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/console"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/ports/portstest"
	"github.com/muniperez/munibot/internal/queue"
	"github.com/muniperez/munibot/internal/sandbox/docker"
)

// fakeQueue records the root handler and lifecycle calls.
type fakeQueue struct {
	*portstest.Store
	handler queue.Handler
	started bool
}

func (q *fakeQueue) Start(context.Context) error { q.started = true; return nil }
func (q *fakeQueue) Stop(context.Context) error  { q.started = false; return nil }

// nopEngine satisfies docker.Engine; Build never calls it.
type nopEngine struct{ docker.Engine }

// nopStatus satisfies DiscordStatus; Build never calls it.
type nopStatus struct{ DiscordStatus }

func baseConfig(t *testing.T) *config.Config {
	t.Helper()
	bin, homes := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return &config.Config{
		Tailscale: config.Tailscale{Hostname: "munibot", StateDir: t.TempDir()},
		Workers: config.Workers{
			Enabled:  []string{"claude", "codex"},
			Versions: map[string]string{"codex": "0.172.0"},
			Accounts: []config.Account{
				{ID: "claude-main", Provider: "claude", Executable: filepath.Join(bin, "claude"), Version: "2.1.0", HomeDir: filepath.Join(homes, "claude", "main"), Concurrency: 1},
				{ID: "codex-main", Provider: "codex", Executable: filepath.Join(bin, "codex"), Version: "0.172.0", HomeDir: filepath.Join(homes, "codex", "main"), Concurrency: 1},
			},
			Attestations: []config.Attestation{
				{Provider: "codex", Version: "0.172.0", Account: "codex-main", Transport: "codex-exec", VerifiedAt: "2026-01-01", Claims: []string{"auth"}},
			},
			Capacity: config.Capacity{
				Work: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1},
				Chat: config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1},
			},
			// Accounts advertise their route models; an unrouted account is
			// not registered.
			Routes: config.Routes{Default: config.RoleRoutes{Planner: []config.Candidate{{Provider: "codex", Transport: "codex-exec", Model: "gpt-5.5", Account: "codex-main"}}}},
		},
		Sandbox: config.Sandbox{Root: t.TempDir(), SessionTimeout: time.Hour},
		Policy:  config.Policy{Default: config.PolicyNone},
	}
}

func build(t *testing.T, cfg *config.Config, mod func(*Deps)) (*Graph, *fakeQueue) {
	t.Helper()
	store := portstest.NewStore(nil)
	fq := &fakeQueue{Store: store}
	d := Deps{
		Config: cfg, StateDir: t.TempDir(), Store: store,
		NewQueue: func(h queue.Handler) (QueueRunner, error) { fq.handler = h; return fq, nil },
		Engine:   nopEngine{}, DiscordStatus: nopStatus{},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Boot: "boot-1",
	}
	if mod != nil {
		mod(&d)
	}
	g, err := Build(context.Background(), d)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return g, fq
}

func TestBuildWiresGraphFromConfig(t *testing.T) {
	g, fq := build(t, baseConfig(t), nil)

	wantModules := []string{"*console.jobsModule", "*console.ChatModule", "*console.SettingsModule", "*console.Terminal", "*console.LinkModule", "*console.Enrollment"}
	if len(g.Modules) != len(wantModules) {
		t.Fatalf("modules = %v", g.Modules)
	}
	for i, m := range g.Modules {
		if i != 0 && m != wantModules[i] { // NewJobs returns an unexported type
			t.Errorf("module %d = %s, want %s", i, m, wantModules[i])
		}
	}
	wantKinds := []ports.WakeupKind{ports.WakeChatTurn, ports.WakeDeliveryReconcile, ports.WakeGateExpire, ports.WakeJobAdvance, ports.WakeNotify}
	if !slices.Equal(g.Handlers, wantKinds) {
		t.Errorf("handlers = %v, want %v", g.Handlers, wantKinds)
	}
	// claude's account CLI is missing; only codex is wired.
	if !slices.Equal(g.Providers, []string{"codex"}) {
		t.Errorf("providers = %v", g.Providers)
	}
	if g.Discord || g.GitHub {
		t.Errorf("disabled adapters wired: discord=%v github=%v", g.Discord, g.GitHub)
	}
	want := []string{"resources", "recovery.startup", "queue", "recovery", "console"}
	if got := g.Components(); !slices.Equal(got, want) {
		t.Errorf("components = %v, want %v", got, want)
	}
	if fq.handler == nil {
		t.Fatal("queue handler not attached")
	}
	err := fq.handler.Handle(context.Background(), ports.Wakeup{Kind: "bogus"})
	if err == nil || domain.IsRetryable(err) {
		t.Errorf("unknown kind error = %v, want permanent", err)
	}
}

func TestBuildWiresEnabledAdapters(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(t.TempDir(), "app.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyFile, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_DISCORD_TOKEN", "discord-token-value-123")
	cfg := baseConfig(t)
	cfg.Discord = config.Discord{Enabled: true, BotToken: config.SecretRef{Env: "TEST_DISCORD_TOKEN"}, AllowedChannelIDs: []string{"42"}}
	cfg.GitHub = config.GitHub{AppID: 1, InstallationID: 2, PrivateKey: config.SecretRef{File: keyFile}}
	cfg.Workers.Enabled, cfg.Workers.Accounts = nil, nil
	cfg.Projects = []config.Project{{Name: "p", Repo: "o/r", BaseBranch: "main"}}

	g, _ := build(t, cfg, func(d *Deps) { d.HealthAddr = "127.0.0.1:0" })
	if !g.Discord || !g.GitHub {
		t.Errorf("adapters not wired: discord=%v github=%v", g.Discord, g.GitHub)
	}
	if len(g.Providers) != 0 {
		t.Errorf("providers = %v, want none", g.Providers)
	}
	// Discord stops after the queue so drained status wake-ups are delivered.
	want := []string{"resources", "health", "discord", "recovery.startup", "queue", "recovery", "github.intake", "console"}
	if got := g.Components(); !slices.Equal(got, want) {
		t.Errorf("components = %v, want %v", got, want)
	}

	// A valid GitHub App without projects skips intake instead of failing.
	cfg.Projects = nil
	g, _ = build(t, cfg, nil)
	if !g.GitHub || slices.Contains(g.Components(), "github.intake") {
		t.Errorf("github=%v components=%v, want github without intake", g.GitHub, g.Components())
	}
}

func TestBuildFailsOnMissingEnabledSecret(t *testing.T) {
	cfg := baseConfig(t)
	cfg.Discord = config.Discord{Enabled: true, BotToken: config.SecretRef{Env: "TEST_UNSET_DISCORD_TOKEN"}}
	store := portstest.NewStore(nil)
	_, err := Build(context.Background(), Deps{
		Config: cfg, StateDir: t.TempDir(), Store: store, Engine: nopEngine{},
		NewQueue: func(queue.Handler) (QueueRunner, error) { return &fakeQueue{Store: store}, nil },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err == nil || !strings.Contains(err.Error(), "discord.bot_token") {
		t.Fatalf("err = %v, want missing discord token", err)
	}
}

func TestSupervisorStopsInReverseOrder(t *testing.T) {
	var mu sync.Mutex
	var events []string
	rec := func(s string) {
		mu.Lock()
		events = append(events, s)
		mu.Unlock()
	}
	comp := func(name string, run bool) component {
		c := component{name: name,
			start: func(context.Context) error { rec("start " + name); return nil },
			stop:  func(context.Context) error { rec("stop " + name); return nil },
		}
		if run {
			c.run = func(ctx context.Context) error { <-ctx.Done(); rec("ran " + name); return nil }
		}
		return c
	}
	ctx, cancel := context.WithCancel(context.Background())
	sup := &supervisor{log: slog.New(slog.NewTextHandler(io.Discard, nil)), stopTimeout: time.Second}
	done := make(chan error, 1)
	go func() { done <- sup.Run(ctx, []component{comp("a", false), comp("b", true), comp("c", true)}) }()
	time.Sleep(20 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := []string{"start a", "start b", "start c", "ran c", "stop c", "ran b", "stop b", "stop a"}
	if !slices.Equal(events, want) {
		t.Errorf("events = %v\nwant %v", events, want)
	}
}

func TestSupervisorShutsDownOnFailureAndTimesOut(t *testing.T) {
	var stopped []string
	sup := &supervisor{log: slog.New(slog.NewTextHandler(io.Discard, nil)), stopTimeout: 20 * time.Millisecond,
		onStop: func(n string) { stopped = append(stopped, n) }}
	boom := errors.New("boom")
	err := sup.Run(context.Background(), []component{
		{name: "stuck", run: func(ctx context.Context) error { select {} }},
		{name: "fails", run: func(context.Context) error { return boom }},
	})
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "stop stuck: timed out") {
		t.Fatalf("err = %v", err)
	}
	if !slices.Equal(stopped, []string{"fails", "stuck"}) {
		t.Errorf("stopped = %v", stopped)
	}

	// A start failure stops only what already started.
	stopped = nil
	err = sup.Run(context.Background(), []component{
		{name: "ok", start: func(context.Context) error { return nil }},
		{name: "bad", start: func(context.Context) error { return boom }},
		{name: "never", start: func(context.Context) error { t.Error("started after failure"); return nil }},
	})
	if !errors.Is(err, boom) || !slices.Equal(stopped, []string{"ok"}) {
		t.Errorf("err = %v, stopped = %v", err, stopped)
	}
}

func TestSupervisorReturnsComponentStopErrors(t *testing.T) {
	sup := &supervisor{log: slog.New(slog.NewTextHandler(io.Discard, nil)), stopTimeout: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	closeErr := errors.New("close failed")
	done := make(chan error, 1)
	go func() {
		done <- sup.Run(ctx, []component{
			{name: "clean", run: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }},
			{name: "dirty", run: func(ctx context.Context) error { <-ctx.Done(); return closeErr }},
		})
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	err := <-done
	if !errors.Is(err, closeErr) || strings.Contains(err.Error(), "clean") {
		t.Fatalf("err = %v, want only dirty's close error", err)
	}
}

func TestNotifierFailsRetryablyWhileDiscordUnavailable(t *testing.T) {
	ctx := context.Background()
	n := &notifier{discordEnabled: true}
	fromDiscord := ports.JobNotification{Source: domain.SourceRef{Source: domain.SourceDiscord, Key: "guild/1/channel/2/message/3"}}
	if err := n.NotifyJob(ctx, fromDiscord); err == nil || !domain.IsRetryable(err) {
		t.Errorf("discord job update = %v, want retryable", err)
	}
	if err := n.NotifyJob(ctx, ports.JobNotification{Source: domain.SourceRef{Source: domain.SourceGitHub, Key: "x"}}); err != nil {
		t.Errorf("github job update = %v, want nil", err)
	}
	if err := (&notifier{}).NotifyJob(ctx, fromDiscord); err != nil {
		t.Errorf("discord disabled = %v, want nil", err)
	}
}

func TestHealthHandler(t *testing.T) {
	ready := false
	h := healthHandler([]console.ReadinessCheck{func(context.Context) error {
		if !ready {
			return errors.New("secret-detail")
		}
		return nil
	}}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	get := func(path string) (int, string) {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		return rr.Code, rr.Body.String()
	}
	if code, _ := get("/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d", code)
	}
	if code, body := get("/readyz"); code != http.StatusServiceUnavailable || strings.Contains(body, "secret") {
		t.Errorf("readyz = %d %q", code, body)
	}
	ready = true
	if code, _ := get("/readyz"); code != http.StatusOK {
		t.Errorf("readyz = %d", code)
	}
}

// missingProxyEngine reports the egress proxy image as absent.
type missingProxyEngine struct{ docker.Engine }

func (missingProxyEngine) ImageInspect(context.Context, string, ...client.ImageInspectOption) (client.ImageInspectResult, error) {
	return client.ImageInspectResult{}, cerrdefs.ErrNotFound
}

func (missingProxyEngine) ContainerInspect(context.Context, string, client.ContainerInspectOptions) (client.ContainerInspectResult, error) {
	return client.ContainerInspectResult{}, cerrdefs.ErrNotFound
}

func TestBuildFailsWithoutEgressProxyImage(t *testing.T) {
	cfg := baseConfig(t)
	cfg.Sandbox.Egress = config.Egress{Network: "munibot-egress", ProxyURL: "http://egress-proxy:3128"}
	store := portstest.NewStore(nil)
	_, err := Build(context.Background(), Deps{
		Config: cfg, StateDir: t.TempDir(), Store: store, Engine: missingProxyEngine{},
		NewQueue: func(queue.Handler) (QueueRunner, error) { return &fakeQueue{Store: store}, nil },
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err == nil || !strings.Contains(err.Error(), "docker build -f deploy/egress-proxy/Dockerfile") {
		t.Fatalf("err = %v, want the proxy image build instruction", err)
	}
}
