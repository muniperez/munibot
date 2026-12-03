package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/console"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/queue"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
	"github.com/muniperez/munibot/internal/workers"
)

// Live smoke settings (docs/development.md, "Live smoke test").
const (
	liveEnv           = "MUNIBOT_LIVE_SMOKE"
	liveWorkerTag     = "munibot-worker:live-smoke"
	liveProxyImage    = "munibot-egress-proxy:local"
	liveEgressNetwork = "munibot-livesmoke"
	liveCredMount     = "/run/munibot/credentials/"
)

// liveProvider is one real provider the live smoke test can drive.
type liveProvider struct {
	name, pkg, bin, transport string
	model                     string
	hosts                     []string
	// login prepares the isolated account home; it skips the test when no
	// credential is available.
	login func(t *testing.T, root, exe, home string)
}

var liveProviders = []liveProvider{
	{
		name: "copilot", pkg: "@github/copilot", bin: "copilot", transport: "acp", model: "auto",
		hosts: []string{"api.github.com", "github.com", "api.githubcopilot.com", "*.githubcopilot.com", "*.githubusercontent.com"},
		login: liveCopilotLogin,
	},
	{
		name: "codex", pkg: "@openai/codex", bin: "codex", transport: "codex-exec", model: "gpt-5.5",
		hosts: []string{"chatgpt.com", "*.chatgpt.com", "api.openai.com", "*.openai.com"},
		login: liveCodexLogin,
	},
	{
		name: "gemini", pkg: "@google/gemini-cli", bin: "gemini", transport: "acp", model: "flash",
		// OAuth token refresh and user info, Code Assist (Google login),
		// the Gemini API (API key) and the CLI's usage statistics.
		hosts: []string{"oauth2.googleapis.com", "www.googleapis.com", "cloudcode-pa.googleapis.com", "generativelanguage.googleapis.com", "play.googleapis.com"},
		login: liveGeminiLogin,
	},
}

// TestLiveLabeledIssueReachesDraftPR is TestE2ELabeledIssueReachesDraftPR
// with nothing faked below GitHub: the planner, implementer and reviewer are
// a real provider CLI running in real Docker sandboxes behind the real
// egress proxy. It is opt-in (MUNIBOT_LIVE_SMOKE=1) and uses provider quota.
func TestLiveLabeledIssueReachesDraftPR(t *testing.T) {
	if os.Getenv(liveEnv) != "1" {
		t.Skipf("set %s=1 to run the live smoke test", liveEnv)
	}
	for _, tool := range []string{"git", "docker", "npm"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s not installed", tool)
		}
	}
	root := liveRepoRoot(t)
	selected := strings.Split(liveGetenv("MUNIBOT_LIVE_PROVIDERS", "copilot"), ",")
	artifacts := filepath.Join(root, ".local", "artifacts", "live-smoke")
	if err := os.MkdirAll(artifacts, 0o750); err != nil {
		t.Fatal(err)
	}
	image := liveWorkerImage(t, root, artifacts)
	liveProxy(t, root, artifacts)
	for _, p := range liveProviders {
		if !slices.Contains(selected, p.name) {
			continue
		}
		t.Run(p.name, func(t *testing.T) { runLive(t, root, artifacts, image, p) })
	}
}

func runLive(t *testing.T, root, artifacts, image string, p liveProvider) {
	start := time.Now()
	runs := filepath.Join(root, ".local", "live-smoke")
	if err := os.MkdirAll(runs, 0o750); err != nil {
		t.Fatal(err)
	}
	run, err := os.MkdirTemp(runs, "run-"+p.name+"-")
	if err != nil {
		t.Fatal(err)
	}
	// A run-unique Docker instance and network prefix keep the proxy,
	// sandboxes and networks apart from any other daemon or run.
	instance := "live" + strings.TrimPrefix(filepath.Base(run), "run")
	network := liveEgressNetwork + "-" + instance
	// Docker Desktop shares the repository, not os.TempDir; the account
	// home holds a credential, so the run directory never outlives the test.
	t.Cleanup(func() { _ = os.RemoveAll(run) })
	t.Cleanup(func() { liveRemoveProxy(root, instance) })

	exe := liveHostCLI(t, root, artifacts, p)
	home := filepath.Join(run, "acct-"+p.name)
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	p.login(t, root, exe, home)

	logFile, err := os.Create(filepath.Join(artifacts, p.name+".log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	log := slog.New(slog.NewTextHandler(io.MultiWriter(logFile, testWriter{t}), &slog.HandlerOptions{Level: slog.LevelInfo}))

	pool := pgtest.New(t)
	ctx, cancel := context.WithTimeout(context.Background(), liveTimeout(t))
	defer cancel()
	if err := queue.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	db := postgres.New(pool)
	store := postgres.NewStore(db)
	ws := console.InitialWorkspaceID()
	seedOwner(t, ctx, store, ws, "5")

	remotes := filepath.Join(run, "remotes")
	remote := filepath.Join(remotes, "o", "r.git")
	initRemote(t, remote)
	gh := newFakeGitHub(t, remote)
	gh.title = "Add hello.txt"
	gh.body = "Create a file named hello.txt at the repository root whose entire content is the single word hello " +
		"(no trailing newline needed)."

	model := liveGetenv("MUNIBOT_LIVE_"+strings.ToUpper(p.name)+"_MODEL", p.model)
	version := livePinnedVersion(t, root, p.pkg)
	account := p.name + "-live"
	c := config.Candidate{Provider: p.name, Transport: p.transport, Model: model, Account: account}
	all := []config.Candidate{c}
	pool1 := config.Pool{Global: 1, Workspace: 1, Provider: 1, Account: 1}
	hosts := slices.Clone(p.hosts)
	if extra := os.Getenv("MUNIBOT_LIVE_ALLOWED_HOSTS"); extra != "" {
		hosts = append(hosts, strings.Split(extra, ",")...)
	}
	cfg := &config.Config{
		// The store is the test's Postgres; the reference only satisfies
		// validation.
		Database:  config.Database{URL: config.SecretRef{Env: "MUNIBOT_LIVE_DATABASE_URL"}},
		Tailscale: config.Tailscale{Hostname: "munibot", StateDir: filepath.Join(run, "tailscale")},
		GitHub:    config.GitHub{AppID: 1, InstallationID: 2, PrivateKey: config.SecretRef{File: writeAppKey(t)}, BotID: 99, BotLogin: "munibot[bot]"},
		Projects:  []config.Project{{Name: "p", Repo: "o/r", BaseBranch: "main"}},
		Workers: config.Workers{
			Enabled:  []string{p.name},
			Versions: map[string]string{p.name: version},
			Accounts: []config.Account{{
				ID: account, Provider: p.name, Executable: exe, Version: version, HomeDir: home,
				CredentialMount: liveCredMount + p.name, Concurrency: 2,
			}},
			Attestations: []config.Attestation{{
				Provider: p.name, Version: version, Account: account, Transport: p.transport,
				VerifiedAt: time.Now().UTC().Format(time.DateOnly), Claims: []string{"auth"},
			}},
			Capacity: config.Capacity{Work: pool1, Chat: pool1},
			Routes:   config.Routes{Default: config.RoleRoutes{Planner: all, Implementer: all, Reviewer: all, Chat: all}},
		},
		Sandbox: config.Sandbox{
			Root: filepath.Join(run, "sandbox"), Image: image, SessionTimeout: 15 * time.Minute,
			Egress: config.Egress{Network: network, ProxyURL: "http://munibot-egress-proxy:3128", AllowedHosts: hosts},
		},
		Policy: config.Policy{Default: config.PolicyNone},
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}

	// Fail fast, with the probe's diagnostic, when the account cannot sign in.
	regs, _ := buildRegistrations(cfg.Workers, log)
	if len(regs) != 1 {
		t.Fatalf("%s account not registered (see %s)", p.name, logFile.Name())
	}
	if caps, err := regs[0].Probe.Capabilities(ctx); err != nil || caps.Authentication != workers.Supported {
		t.Fatalf("%s account not usable: authentication %v, %v", p.name, caps.Authentication, err)
	}

	g, err := Build(ctx, Deps{
		Config: cfg, StateDir: filepath.Join(run, "state"), Store: store, Slots: store.Slots(),
		NewQueue: func(h queue.Handler) (QueueRunner, error) {
			return queue.New(db, queue.Options{Handler: h, Logger: log})
		},
		Intents: postgres.NewLaunchIntentStore(db), SandboxInstance: instance,
		GitHubEndpoints: GitHubEndpoints{APIURL: gh.URL + "/", GitURL: remotes, AllowLocalRemotes: true},
		Logger:          log,
	})
	if err != nil {
		t.Fatal(err)
	}
	var comps []component
	for _, c := range g.components {
		if c.name != "console" {
			comps = append(comps, c)
		}
	}
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- (&supervisor{log: log, stopTimeout: 30 * time.Second}).Run(runCtx, comps) }()
	stopped := false
	shutdown := func() {
		if !stopped {
			stopped = true
			stop()
			<-done
		}
	}
	defer shutdown()

	for {
		if pr, ok := gh.draft(); ok {
			if pr.head == "" || pr.headSHA != gitOut(t, remote, "rev-parse", "refs/heads/"+pr.head) {
				t.Fatalf("draft PR head %q at %s does not match the pushed branch", pr.head, pr.headSHA)
			}
			if got := gitOut(t, remote, "show", pr.headSHA+":hello.txt"); strings.TrimSpace(got) != "hello" {
				t.Fatalf("hello.txt = %q", got)
			}
			t.Logf("%s: draft PR #%d from %s after %s", p.name, pr.number, pr.head, time.Since(start).Round(time.Second))
			break
		}
		jobs, _ := store.Jobs().ListJobs(ctx, ws, ports.JobFilter{Limit: 10})
		for _, j := range jobs {
			if j.State == domain.JobFailed || j.State == domain.JobBlocked {
				liveLogJob(t, store, j)
				t.Fatalf("job %s: %s (hold %q, failure %q); logs: %s", j.ID, j.State, j.HoldReason, j.FailureCode, logFile.Name())
			}
		}
		select {
		case <-ctx.Done():
			for _, j := range jobs {
				liveLogJob(t, store, j)
			}
			t.Fatalf("no draft PR before timeout; jobs = %+v (logs: %s)", jobs, logFile.Name())
		case <-time.After(time.Second):
		}
	}
	shutdown()
	liveNoLeftovers(t, instance, network)
}

// liveLogJob records a non-published job's tasks and review/integration
// artifacts (verdicts, findings, corrective evidence) before the test
// database is torn down, so live failures can be diagnosed.
func liveLogJob(t *testing.T, store ports.Store, j domain.Job) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
	defer cancel()
	tasks, err := store.Subtasks().ListSubtasks(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		t.Logf("job %s: list tasks: %v", j.ID, err)
	}
	for _, task := range tasks {
		t.Logf("job %s task %s round %d: %s parent %s result %s", j.ID, task.Key, task.CorrectiveRound, task.State, task.ParentSHA, task.ResultSHA)
	}
	artifacts, err := store.Artifacts().ListArtifacts(ctx, j.WorkspaceID, j.ID)
	if err != nil {
		t.Logf("job %s: list artifacts: %v", j.ID, err)
	}
	for _, a := range artifacts {
		if a.Kind != domain.ArtifactReview && a.Kind != domain.ArtifactCommit {
			continue
		}
		attrs, _ := json.Marshal(a.Attributes)
		t.Logf("job %s artifact %s %q ref %s: %s", j.ID, a.Kind, a.Summary, a.Ref, attrs)
	}
}

// liveNoLeftovers requires every work sandbox of instance and its network to
// be gone.
func liveNoLeftovers(t *testing.T, instance, network string) {
	t.Helper()
	deadline := time.Now().Add(time.Minute)
	for {
		boxes := liveDocker(t, "ps", "-aq", "--filter", "label=io.munibot.instance="+instance, "--filter", "label=io.munibot.run")
		nets := liveDocker(t, "network", "ls", "-q", "--filter", "name="+network+"-")
		if boxes == "" && nets == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("leftover sandboxes %q, networks %q", boxes, nets)
		}
		time.Sleep(time.Second)
	}
}

func liveTimeout(t *testing.T) time.Duration {
	d := 20 * time.Minute
	if dl, ok := t.Deadline(); ok && time.Until(dl)-time.Minute < d {
		d = time.Until(dl) - time.Minute
	}
	return d
}

func liveGetenv(name, def string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return def
}

func liveRepoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		t.Fatalf("repository root: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// liveRun runs a command, appending its output to log and failing on error.
func liveRun(t *testing.T, log string, cmd *exec.Cmd) {
	t.Helper()
	f, err := os.OpenFile(log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o640)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Run(); err != nil {
		t.Fatalf("%s: %v (see %s)", strings.Join(cmd.Args, " "), err, log)
	}
}

func liveDocker(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("docker", args...).Output()
	if err != nil {
		t.Fatalf("docker %s: %v", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out))
}

// liveWorkerImage returns MUNIBOT_LIVE_WORKER_IMAGE, or (re)builds
// deploy/worker-image as munibot-worker:live-smoke so Dockerfile changes are
// always tested; the layer cache keeps rebuilds cheap. Images are never
// pulled, and a locally built one is pinned by its image ID.
func liveWorkerImage(t *testing.T, root, artifacts string) string {
	t.Helper()
	if img := os.Getenv("MUNIBOT_LIVE_WORKER_IMAGE"); img != "" {
		return img
	}
	liveRun(t, filepath.Join(artifacts, "build.log"), exec.Command("docker", "build", "-t", liveWorkerTag, filepath.Join(root, "deploy", "worker-image")))
	return "munibot-worker@" + liveDocker(t, "image", "inspect", "-f", "{{.Id}}", liveWorkerTag)
}

func liveProxy(t *testing.T, root, artifacts string) {
	t.Helper()
	cmd := exec.Command("docker", "build", "-f", "deploy/egress-proxy/Dockerfile", "-t", liveProxyImage, ".")
	cmd.Dir = root
	liveRun(t, filepath.Join(artifacts, "build.log"), cmd)
}

// liveRemoveProxy saves the run instance's proxy denial log, then removes
// that proxy, which the manager keeps running between sandboxes.
func liveRemoveProxy(root, instance string) {
	name := "munibot-" + instance + "-egress-proxy"
	if out, err := exec.Command("docker", "logs", name).CombinedOutput(); err == nil {
		_ = os.WriteFile(filepath.Join(root, ".local", "artifacts", "live-smoke", "egress-proxy.log"), out, 0o640)
	}
	// The name is unique to this run, so removing a missing proxy is harmless.
	_ = exec.Command("docker", "rm", "-f", name).Run()
}

// liveHostCLI returns MUNIBOT_LIVE_<PROVIDER>_PATH or the image's pinned CLI
// installed into .local/live-smoke/cli: routing probes run it on the host
// and require the version the sandbox runs.
func liveHostCLI(t *testing.T, root, artifacts string, p liveProvider) string {
	t.Helper()
	if exe := os.Getenv("MUNIBOT_LIVE_" + strings.ToUpper(p.name) + "_PATH"); exe != "" {
		return exe
	}
	dir := filepath.Join(root, ".local", "live-smoke", "cli")
	exe := filepath.Join(dir, "node_modules", ".bin", p.bin)
	if _, err := os.Stat(exe); err == nil {
		return exe
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"package.json", "package-lock.json"} {
		b, err := os.ReadFile(filepath.Join(root, "deploy", "worker-image", f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, f), b, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("npm", "ci", "--no-audit", "--no-fund")
	cmd.Dir = dir
	liveRun(t, filepath.Join(artifacts, "npm.log"), cmd)
	return exe
}

func livePinnedVersion(t *testing.T, root, pkg string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, "deploy", "worker-image", "package.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Dependencies map[string]string }
	if err := json.Unmarshal(b, &m); err != nil || m.Dependencies[pkg] == "" {
		t.Fatalf("pinned %s version: %v", pkg, err)
	}
	return m.Dependencies[pkg]
}

// liveCopilotLogin stores MUNIBOT_LIVE_COPILOT_TOKEN in the isolated home as a plaintext login, since the sandbox has no
// keychain. The token's account must have a Copilot entitlement.
func liveCopilotLogin(t *testing.T, _, exe, home string) {
	t.Helper()
	// Only an explicit, dedicated credential is used: never the operator's
	// own gh or Copilot login.
	token := os.Getenv("MUNIBOT_LIVE_COPILOT_TOKEN")
	if token == "" {
		t.Skip("set MUNIBOT_LIVE_COPILOT_TOKEN to a dedicated token for an account with a Copilot entitlement")
	}
	dir := filepath.Join(home, ".copilot")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"storeTokenPlaintext": true}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(exe, "login", "--with-token")
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "COPILOT_HOME=" + dir}
	cmd.Stdin = strings.NewReader(token + "\n")
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		// The output never contains the token, which is read from stdin.
		t.Fatalf("copilot login: %v\n%s", err, out.String())
	}
}

// liveCodexLogin copies a ChatGPT or API key login (MUNIBOT_LIVE_CODEX_AUTH,
// default ~/.codex/auth.json) into the isolated CODEX_HOME. Sessions write a
// refreshed login back to that copy, never to the source login.
func liveCodexLogin(t *testing.T, _, _, home string) {
	t.Helper()
	src := os.Getenv("MUNIBOT_LIVE_CODEX_AUTH")
	if src == "" {
		h, _ := os.UserHomeDir()
		src = filepath.Join(h, ".codex", "auth.json")
	}
	b, err := os.ReadFile(src)
	if err != nil {
		t.Skipf("no Codex login: %v", err)
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// liveGeminiLogin copies a Google login (MUNIBOT_LIVE_GEMINI_AUTH: an
// oauth_creds.json file or a .gemini directory holding one) into the
// isolated home, or, without one, selects the metered API key route with
// MUNIBOT_LIVE_GEMINI_API_KEY. Sessions refresh tokens in a sandbox copy,
// never in the source login.
func liveGeminiLogin(t *testing.T, _, _, home string) {
	t.Helper()
	dir := filepath.Join(home, ".gemini")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := func(authType string) {
		s := `{"security":{"auth":{"selectedType":"` + authType + `"}},"privacy":{"usageStatisticsEnabled":false}}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, "settings.json"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	src := os.Getenv("MUNIBOT_LIVE_GEMINI_AUTH")
	if src == "" {
		key := os.Getenv("MUNIBOT_LIVE_GEMINI_API_KEY")
		if key == "" {
			t.Skip("set MUNIBOT_LIVE_GEMINI_AUTH to a Google login (oauth_creds.json or its .gemini directory) or MUNIBOT_LIVE_GEMINI_API_KEY to a dedicated, metered Gemini API key")
		}
		// The daemon forwards GEMINI_API_KEY only to accounts whose
		// settings select the API key route.
		t.Setenv("GEMINI_API_KEY", key)
		settings("gemini-api-key")
		return
	}
	files := map[string]string{"oauth_creds.json": src}
	if fi, err := os.Stat(src); err == nil && fi.IsDir() {
		files = map[string]string{"oauth_creds.json": filepath.Join(src, "oauth_creds.json"), "google_accounts.json": filepath.Join(src, "google_accounts.json")}
	}
	for name, from := range files {
		b, err := os.ReadFile(from)
		if err != nil {
			if name == "oauth_creds.json" {
				t.Skipf("no Gemini login: %v", err)
			}
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The operator's own settings (MCP servers, hooks) are never copied.
	settings("oauth-personal")
}
