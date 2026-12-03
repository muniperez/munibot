// Package app is the composition root of `munibot serve`. It builds every
// collaborator from internal/config, wires only the configured adapters and
// providers, and runs them under a supervisor that starts components in
// order and stops them in reverse. It holds no business logic.
package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/google/uuid"
	"tailscale.com/client/tailscale/apitype"

	"github.com/muniperez/munibot/internal/auth"
	"github.com/muniperez/munibot/internal/auth/link"
	"github.com/muniperez/munibot/internal/auth/tailscale"
	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/console"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/gateway/discord"
	ghclient "github.com/muniperez/munibot/internal/github/client"
	"github.com/muniperez/munibot/internal/github/intake"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/orchestrator/dispatch"
	"github.com/muniperez/munibot/internal/orchestrator/hosts"
	"github.com/muniperez/munibot/internal/orchestrator/lifecycle"
	"github.com/muniperez/munibot/internal/orchestrator/pipeline"
	"github.com/muniperez/munibot/internal/orchestrator/quota"
	"github.com/muniperez/munibot/internal/orchestrator/recovery"
	"github.com/muniperez/munibot/internal/orchestrator/routing"
	"github.com/muniperez/munibot/internal/orchestrator/validate"
	"github.com/muniperez/munibot/internal/ports"
	"github.com/muniperez/munibot/internal/queue"
	"github.com/muniperez/munibot/internal/sandbox/docker"
	"github.com/muniperez/munibot/internal/sandbox/worktree"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/workers"
)

// DefaultStateDir is the daemon's persistent state root on the seeded host.
const DefaultStateDir = "/var/lib/munibot"

// unconfiguredImage stands in for sandbox.image when no routes are
// configured; it is never pulled.
const unconfiguredImage = "munibot.invalid/unconfigured@sha256:0000000000000000000000000000000000000000000000000000000000000000"

const (
	stopTimeout      = 30 * time.Second
	recoveryInterval = time.Minute
	chatReplyTimeout = 5 * time.Minute
)

// Options configures Run.
type Options struct {
	// ConfigPath is the YAML config file; "" uses defaults plus environment.
	ConfigPath string
	// StateDir holds provider homes, enrollment and the sandbox fallback.
	StateDir string
	// HealthAddr, when set, serves unauthenticated /healthz and /readyz
	// (intended for a loopback address).
	HealthAddr string
	// Stdout receives JSON logs. Default os.Stdout.
	Stdout io.Writer
	Level  slog.Level
}

// Run loads configuration, opens and migrates Postgres, builds the graph and
// runs it until ctx ends.
func Run(ctx context.Context, opts Options) error {
	if opts.Stdout == nil {
		opts.Stdout = os.Stdout
	}
	if opts.StateDir == "" {
		opts.StateDir = DefaultStateDir
	}
	cfg, err := config.Load(opts.ConfigPath)
	if err != nil {
		return err
	}
	sec := newSecrets()
	log := newLogger(opts.Stdout, opts.Level, sec)
	dsn, err := sec.resolve("database.url", cfg.Database.URL)
	if err != nil {
		return err
	}
	pool, err := postgres.NewPool(ctx, dsn)
	if err != nil {
		return fmt.Errorf("open database: %s", sec.redact(err.Error()))
	}
	if err := postgres.Migrate(ctx, pool); err != nil {
		pool.Close()
		return fmt.Errorf("migrate store: %w", err)
	}
	if err := queue.Migrate(ctx, pool); err != nil {
		pool.Close()
		return fmt.Errorf("migrate queue: %w", err)
	}
	db := postgres.New(pool)
	store := postgres.NewStore(db)
	g, err := Build(ctx, Deps{
		Config: cfg, ConfigPath: opts.ConfigPath, StateDir: opts.StateDir, HealthAddr: opts.HealthAddr,
		Store: store, Slots: store.Slots(),
		DiscordStatus: postgres.NewDiscordStatusStore(db, console.InitialWorkspaceID(), cfg.Discord.AllowedChannelIDs),
		Intents:       postgres.NewLaunchIntentStore(db),
		NewQueue: func(h queue.Handler) (QueueRunner, error) {
			return queue.New(db, queue.Options{Handler: h, Logger: log.With(slog.String("component", "queue"))})
		},
		Secrets: sec, Logger: log,
		Ready: []console.ReadinessCheck{func(ctx context.Context) error { return pool.Ping(ctx) }},
		Close: db.Close,
	})
	if err != nil {
		db.Close()
		return err
	}
	return g.Run(ctx)
}

// QueueRunner is the durable queue plus its lifecycle.
type QueueRunner interface {
	ports.Queue
	Start(context.Context) error
	Stop(context.Context) error
}

// Store is the repository aggregate plus the recovery scanner.
type Store interface {
	ports.Store
	Recovery() ports.RecoveryScanner
}

// DiscordStatus is the durable Discord status-thread store, serving both the
// notifier and inbound thread lookup.
type DiscordStatus interface {
	discord.StatusStore
	discord.ThreadJobs
}

// Sandboxes is the sandbox manager plus launchers bound to one sandbox.
type Sandboxes interface {
	CreateSandbox(context.Context, ports.SandboxSpec) (ports.Sandbox, error)
	StopSandbox(context.Context, string, time.Duration) error
	RemoveSandbox(context.Context, string) error
	ListSandboxes(context.Context) ([]ports.Sandbox, error)
	Exec(context.Context, string, ports.ExecSpec) (ports.ExecResult, error)
	Launcher(ports.Sandbox) workers.Launcher
}

type dockerSandboxes struct{ *docker.Manager }

func (d dockerSandboxes) Launcher(b ports.Sandbox) workers.Launcher { return d.Manager.Launcher(b.ID) }

// Recovery reclaims stale egress probes and networks through the manager.
var _ recovery.LeftoverReclaimer = dockerSandboxes{}

// Deps are the resources Build wires together. Run supplies production
// values; tests supply in-memory fakes.
type Deps struct {
	Config     *config.Config
	ConfigPath string
	StateDir   string
	HealthAddr string
	Store      Store
	// Slots lists capacity slot holders for recovery; nil skips slot
	// reconciliation.
	Slots recovery.SlotScanner
	// NewQueue builds the queue around the root wake-up handler.
	NewQueue func(queue.Handler) (QueueRunner, error)
	// DiscordStatus stores Discord status threads; required when Discord is
	// enabled.
	DiscordStatus DiscordStatus
	// Intents persists sandbox launch intents so startup recovery can
	// reclaim sandboxes launched before a crash; nil disables it.
	Intents hosts.LaunchIntents
	// Engine is the Docker engine; nil connects to the local daemon.
	Engine docker.Engine
	// Sandboxes overrides the Docker sandbox manager (tests).
	Sandboxes Sandboxes
	// SandboxInstance scopes the Docker manager's labels, networks and egress
	// proxy; empty is the manager's default instance (tests).
	SandboxInstance string
	// Registrations overrides the worker adapters built from accounts (tests).
	Registrations []routing.Registration
	// GitHubEndpoints overrides GitHub's API and git endpoints.
	GitHubEndpoints GitHubEndpoints
	Secrets         *secrets
	Logger          *slog.Logger
	Ready           []console.ReadinessCheck
	Clock           ports.Clock
	IDs             ports.IDGenerator
	// Boot identifies this process for lease holders; "" picks a random ID.
	Boot string
	// Close releases resources owned by the caller; it runs last on shutdown.
	Close func()
}

// Graph is the wired daemon.
type Graph struct {
	Boot      string
	Modules   []string
	Handlers  []ports.WakeupKind
	Providers []string
	Discord   bool
	GitHub    bool

	components []component
	log        *slog.Logger
	routing    *routing.Service
}

// Components returns the component names in start order.
func (g *Graph) Components() []string {
	out := make([]string, len(g.components))
	for i, c := range g.components {
		out[i] = c.name
	}
	return out
}

// Run starts every component and blocks until ctx ends or one fails.
func (g *Graph) Run(ctx context.Context) error {
	sup := &supervisor{log: g.log, stopTimeout: stopTimeout}
	return sup.Run(ctx, g.components)
}

// Build wires the daemon graph without starting anything.
func Build(ctx context.Context, d Deps) (*Graph, error) {
	if d.Config == nil || d.Store == nil || d.NewQueue == nil {
		return nil, errors.New("app: config, store and queue are required")
	}
	cfg, store := d.Config, d.Store
	if d.Secrets == nil {
		d.Secrets = newSecrets()
	}
	if d.Logger == nil {
		d.Logger = newLogger(os.Stdout, slog.LevelInfo, d.Secrets)
	}
	if d.Clock == nil {
		d.Clock = ports.SystemClock{}
	}
	if d.IDs == nil {
		d.IDs = ports.RandomIDs{}
	}
	if d.StateDir == "" {
		d.StateDir = DefaultStateDir
	}
	if d.Boot == "" {
		d.Boot = uuid.NewString()
	}
	log, clock, ids, boot := d.Logger.With(slog.String("boot", d.Boot)), d.Clock, d.IDs, d.Boot
	named := func(c string) *slog.Logger { return log.With(slog.String("component", c)) }
	holder := func(c string) string { return recovery.HolderID(c, boot) }
	ws := console.InitialWorkspaceID()
	g := &Graph{Boot: boot, log: log}

	// Secrets for enabled adapters only.
	var discordToken, tsAuthKey string
	var ghKey []byte
	var err error
	if cfg.Discord.Enabled {
		if discordToken, err = d.Secrets.resolve("discord.bot_token", cfg.Discord.BotToken); err != nil {
			return nil, err
		}
	}
	if githubConfigured(cfg.GitHub) {
		k, err := d.Secrets.resolve("github.private_key", cfg.GitHub.PrivateKey)
		if err != nil {
			return nil, err
		}
		ghKey = []byte(k)
	}
	if tsAuthKey, err = d.Secrets.resolve("tailscale.auth_key", cfg.Tailscale.AuthKey); err != nil {
		return nil, err
	}

	// Identity and authorization.
	policy := &auth.Policy{Users: store.Users(), Memberships: store.Memberships(), Audit: store.Audit(), Clock: clock, IDs: ids, Logger: named("auth")}
	principals := &auth.Resolver{Principals: store.Principals(), Users: store.Users(), Audit: store.Audit(), Clock: clock, IDs: ids, Logger: named("auth")}
	binds := bindings{workspace: ws, projects: store.Projects(), discordChannels: cfg.Discord.AllowedChannelIDs}

	// The queue and the pipeline depend on each other; the root handler is
	// attached once the pipeline exists.
	root := &forwardHandler{}
	q, err := d.NewQueue(root)
	if err != nil {
		return nil, fmt.Errorf("queue: %w", err)
	}
	var queueReady atomic.Bool

	lc := lifecycle.New(lifecycle.Deps{Store: store, Queue: q, Bindings: binds, Principals: principals, Authorizer: policy, Clock: clock, IDs: ids, Logger: named("lifecycle")})
	tracker, err := quota.New(store.Quota(), clock, ids, quota.Config{}, nil, named("quota"))
	if err != nil {
		return nil, fmt.Errorf("quota: %w", err)
	}

	// GitHub App (optional).
	var gh *ghclient.Client
	var gitDelivery ports.GitHubDelivery = unconfiguredDelivery{}
	token := func(context.Context, domain.Repository) (string, error) { return "", githubOff() }
	sandboxRoot := cfg.Sandbox.Root
	if sandboxRoot == "" {
		sandboxRoot = filepath.Join(d.StateDir, "sandbox")
	}
	wtRoot := filepath.Join(sandboxRoot, "worktrees")
	if githubConfigured(cfg.GitHub) {
		gh, err = ghclient.New(ghclient.Options{
			AppID: cfg.GitHub.AppID, InstallationID: cfg.GitHub.InstallationID, PrivateKey: ghKey,
			BaseURL: d.GitHubEndpoints.APIURL, Transport: d.GitHubEndpoints.Transport, Logger: named("github"),
		})
		if err != nil {
			return nil, fmt.Errorf("github client: %w", err)
		}
		token = readOnlyToken(gh)
		g.GitHub = true
	}

	// Local execution: worktrees, sandboxes and worker providers.
	if err := os.MkdirAll(wtRoot, 0o750); err != nil {
		return nil, fmt.Errorf("worktree root: %w", err)
	}
	wtCfg := worktree.Config{Root: wtRoot, Token: token, AllowLocalRemotes: d.GitHubEndpoints.AllowLocalRemotes, Logger: named("worktree")}
	if base := d.GitHubEndpoints.GitURL; base != "" {
		wtCfg.RemoteURL = func(r domain.Repository) string {
			return strings.TrimRight(base, "/") + "/" + r.Owner + "/" + r.Name + ".git"
		}
	}
	wt, err := worktree.New(wtCfg)
	if err != nil {
		return nil, fmt.Errorf("worktree: %w", err)
	}
	if g.GitHub {
		gitDelivery = newGitHubDelivery(cfg.GitHub, ghKey, gh, wt.MirrorPath, d.GitHubEndpoints, named("delivery"))
	}
	sbx := d.Sandboxes
	if sbx == nil {
		engine := d.Engine
		if engine == nil {
			e, err := docker.NewEngine()
			if err != nil {
				return nil, fmt.Errorf("docker: %w", err)
			}
			engine = e
		}
		o := dockerOptions(cfg, wtRoot, named("sandbox"))
		o.Instance = d.SandboxInstance
		m, err := docker.NewManager(engine, o)
		if err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
		if cfg.Workers.Routes.Configured() {
			if err := m.CheckEgress(ctx); err != nil {
				return nil, fmt.Errorf("sandbox egress: %w", err)
			}
		}
		sbx = dockerSandboxes{m}
	}

	// Worker routing: one adapter per configured account, bound to its
	// sandbox at run time. Without routes every role fails closed with
	// route_not_configured.
	if err := checkServeAccounts(cfg.Workers); err != nil {
		return nil, err
	}
	regs, providers := d.Registrations, []string(nil)
	if regs == nil {
		regs, providers = buildRegistrations(cfg.Workers, named("workers"))
	} else {
		for _, r := range regs {
			if p := string(r.Probe.ID()); !slices.Contains(providers, p) {
				providers = append(providers, p)
			}
		}
	}
	g.Providers = providers
	chatDir := filepath.Join(d.StateDir, "chat")
	if err := os.MkdirAll(chatDir, 0o700); err != nil {
		return nil, fmt.Errorf("chat scratch: %w", err)
	}
	image := cfg.Sandbox.Image
	if image == "" {
		// Validation requires an image with routes; without routes no
		// sandbox is created, so this placeholder is never used.
		image = unconfiguredImage
	}
	limits := workers.ResourceLimits{SessionTimeout: cfg.Sandbox.SessionTimeout}
	rt, err := routing.New(cfg.Workers, routing.Dependencies{
		Registrations: regs, Launcher: sbx.Launcher, Quota: tracker, Logger: named("routing"),
	}, routing.Options{
		RequirePermissionMediation: cfg.Policy.PermissionMediation == config.MediationRequired,
		WorkSandbox:                workSandbox(cfg, image), WorkWorkingDir: sandboxWorkDir, WorkLimits: limits,
		ChatWorkingDir: chatDir, ChatLimits: limits,
	})
	if err != nil {
		return nil, fmt.Errorf("routing: %w", err)
	}
	g.routing = rt
	h, err := hosts.New(hosts.Dependencies{
		Store: store, Worktrees: wt, Preserver: wt, Sandboxes: sbx, Router: rt, Binder: rt, Limits: rt.WorkLimits,
		Intents: d.Intents, Clock: clock, IDs: ids, Logger: named("hosts"),
	}, hosts.Options{Sandbox: workSandbox(cfg, image), WorkingDir: sandboxWorkDir, SessionLimits: limits})
	if err != nil {
		return nil, fmt.Errorf("hosts: %w", err)
	}

	broker := newChatBroker()
	notif := &notifier{console: broker, discordEnabled: cfg.Discord.Enabled}
	chatSvc, err := chat.New(chat.Deps{
		Store: store, Queue: q, Authorizer: policy, Notifier: notif, Router: rt, Sandbox: h,
		Clock: clock, IDs: ids, Logger: named("chat"), Redact: d.Secrets.redact, Holder: holder("chat"),
	})
	if err != nil {
		return nil, fmt.Errorf("chat: %w", err)
	}
	cp := &controlPlane{Service: lc, bindings: binds, principals: principals, chat: chatSvc}

	disp, err := dispatch.New(dispatch.Dependencies{
		Store: pipeline.DispatchStore(store, q), Worktrees: wt, Sandboxes: sbx, Selector: rt,
		Routing: rt, Signals: dispatch.QuotaSignals{Tracker: tracker},
		Clock: clock, IDs: ids, Logger: named("dispatch"),
	}, dispatch.Options{Holder: holder("dispatch"), Capacity: cfg.Workers.Capacity})
	if err != nil {
		return nil, fmt.Errorf("dispatch: %w", err)
	}
	val := &validate.Service{
		Store: store, Queue: q, Refs: wt,
		Git:      validate.GitCLI{MirrorPath: func(_ context.Context, r domain.Repository) (string, error) { return wt.MirrorPath(r) }},
		Checks:   validate.SandboxChecks{Checkout: h, Sandbox: h.CheckSandbox(sbx), Image: image},
		Review:   rt.Reviewer(h),
		Delivery: pipeline.FenceDelivery(store.Jobs(), gitDelivery), Authorizer: policy,
		Redact: d.Secrets.redact, Clock: clock, IDs: ids, Logger: named("validate"),
	}
	pl, err := pipeline.New(pipeline.Dependencies{
		Store: store, Queue: q, Gates: lc, Base: wt, Planning: h, Dispatch: disp,
		Phases: val, Quota: tracker, Stop: h.ConfirmStopped, Authorize: policy,
		Notify: jobNotifier(store, notif), Chat: chatSvc.HandleWakeup,
		Clock: clock, IDs: ids, Logger: named("pipeline"),
	}, pipeline.Options{Holder: holder("pipeline")})
	if err != nil {
		return nil, fmt.Errorf("pipeline: %w", err)
	}
	handlers := map[ports.WakeupKind]queue.Handler{
		ports.WakeJobAdvance:        pl,
		ports.WakeGateExpire:        pl,
		ports.WakeDeliveryReconcile: pl,
		ports.WakeNotify:            pl,
		ports.WakeChatTurn:          pl,
	}
	// The pipeline owns every kind, including delivery.reconcile (#126).
	root.set(&router{handlers: handlers})
	for k := range handlers {
		g.Handlers = append(g.Handlers, k)
	}
	slices.Sort(g.Handlers)

	rec, err := recovery.New(recovery.Dependencies{
		Store: store, Scanner: store.Recovery(), Queue: q, Sandboxes: sbx, Worktrees: wt, Preserver: wt,
		Sessions: h.Sessions(), Slots: d.Slots,
		Clock: clock, Logger: named("recovery"),
	}, recovery.Options{Holder: holder("recovery"), Boot: boot, Interval: recoveryInterval})
	if err != nil {
		return nil, fmt.Errorf("recovery: %w", err)
	}

	linkCfg := link.Config{
		Store: store, Clock: clock, IDs: ids, Logger: named("link"),
		GitHub: link.GitHubConfig{ClientID: cfg.GitHub.OAuthClientID},
	}
	if dis, ok := store.Principals().(link.PrincipalDisabler); ok {
		linkCfg.Disabler = dis
	}
	links, err := link.New(linkCfg)
	if err != nil {
		return nil, fmt.Errorf("link: %w", err)
	}

	// Console.
	whoIs := &lazyWhoIs{}
	authn, err := tailscale.New(whoIs, named("console"))
	if err != nil {
		return nil, fmt.Errorf("console auth: %w", err)
	}
	settings := &fileSettings{path: d.ConfigPath}
	accounts := enabledAccounts(cfg.Workers)
	homeRoot := loginHomeRoot(accounts)
	if len(accounts) > 0 && homeRoot == "" {
		log.Warn("provider login terminal disabled: account home_dirs share no parent directory")
	}
	enroll, err := console.NewEnrollment(console.EnrollmentConfig{
		InTx: store.InTx, Users: store.Users(), Principals: store.Principals(), Workspaces: store.Workspaces(),
		Memberships: store.Memberships(), Audit: store.Audit(), Dir: filepath.Join(d.StateDir, "enrollment"), Clock: clock,
	})
	if err != nil {
		return nil, fmt.Errorf("enrollment: %w", err)
	}
	modules := []console.Module{
		console.NewJobs(jobsReader{store}, cp),
		console.NewChatModule(consoleChat{cp: cp, chat: chatSvc, broker: broker, timeout: chatReplyTimeout}, named("console")),
		console.NewSettingsModule(settings, fileSecrets{settings: settings}, named("console")),
		console.NewTerminal(console.TerminalConfig{Logins: logins{accounts: accounts}, Audit: store.Audit(), Logger: named("terminal"), HomeRoot: homeRoot}),
		&console.LinkModule{Links: links, Logger: named("console")},
		enroll,
	}
	for _, m := range modules {
		g.Modules = append(g.Modules, fmt.Sprintf("%T", m))
	}
	ready := append(slices.Clone(d.Ready), func(context.Context) error {
		if !queueReady.Load() {
			return errors.New("queue not started")
		}
		return nil
	})
	srv, err := console.New(console.Config{
		Authenticator: authn, Principals: principals, Authorizer: policy,
		Workspaces: console.StaticWorkspace(ws), Modules: modules, Readiness: ready, Logger: named("console"),
	})
	if err != nil {
		return nil, fmt.Errorf("console: %w", err)
	}

	// Components, in start order. Stop runs in reverse.
	g.components = append(g.components, component{name: "resources", stop: func(context.Context) error {
		links.Close()
		if d.Close != nil {
			d.Close()
		}
		return nil
	}})
	if d.HealthAddr != "" {
		g.components = append(g.components, healthComponent(d.HealthAddr, ready, named("health")))
	}
	// Discord starts before and stops after the queue, so status wake-ups
	// drained on shutdown can still be delivered.
	if cfg.Discord.Enabled {
		if d.DiscordStatus == nil {
			return nil, errors.New("app: discord status store is required when discord is enabled")
		}
		g.Discord = true
		g.components = append(g.components, discordComponent(discordToken, cfg.Discord.AllowedChannelIDs, d.DiscordStatus, store, cp, links, binds, notif, clock, named("discord")))
	}
	g.components = append(g.components,
		component{name: "recovery.startup", start: func(ctx context.Context) error {
			rep, err := rec.Pass(ctx, true)
			if err != nil {
				named("recovery").Warn("startup recovery incomplete; periodic passes will retry", slog.Any("error", err), slog.Any("report", rep))
			}
			return ctx.Err()
		}},
		component{name: "queue",
			start: func(ctx context.Context) error {
				if err := q.Start(ctx); err != nil {
					return err
				}
				queueReady.Store(true)
				return nil
			},
			stop: func(ctx context.Context) error { queueReady.Store(false); return q.Stop(ctx) },
		},
		component{name: "recovery", run: func(ctx context.Context) error {
			t := time.NewTicker(recoveryInterval)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-t.C:
					if _, err := rec.Pass(ctx, false); err != nil && ctx.Err() == nil {
						named("recovery").Warn("recovery pass incomplete", slog.Any("error", err))
					}
				}
			}
		}},
	)
	if g.GitHub && len(cfg.Projects) == 0 {
		log.Info("github intake disabled: no projects configured")
	} else if g.GitHub {
		g.components = append(g.components, intakeComponent(cfg, store, ws, cp, gh, ids, clock, named("intake")))
	}
	g.components = append(g.components, component{name: "console", run: func(ctx context.Context) error {
		ts, err := console.NewTailnet(console.TailnetConfig{
			Hostname: cfg.Tailscale.Hostname, StateDir: cfg.Tailscale.StateDir, AuthKey: tsAuthKey, Logger: named("tailnet"),
		})
		if err != nil {
			return err
		}
		defer ts.Close()
		lcl, err := ts.LocalClient()
		if err != nil {
			return err
		}
		whoIs.set(lcl)
		l, err := ts.ListenTLS(ctx)
		if err != nil {
			return err
		}
		return srv.Serve(ctx, l)
	}})
	return g, nil
}

func githubConfigured(c config.GitHub) bool {
	return c.AppID != 0 && c.InstallationID != 0 && c.PrivateKey.IsSet()
}

func discordComponent(token string, channels []string, threads DiscordStatus, store ports.Store, cp ports.ControlPlane, links *link.Service,
	binds bindings, notif *notifier, clock ports.Clock, log *slog.Logger) component {
	gs := gates{jobs: store.Jobs(), bindings: binds}
	return component{name: "discord", run: func(ctx context.Context) error {
		rest, err := discordgo.New("Bot " + token)
		if err != nil {
			return err
		}
		var bot string
		if err := retryUntil(ctx, log, "discord identity", time.Minute, func(context.Context) error {
			u, err := rest.User("@me")
			if err != nil {
				return err
			}
			bot = u.ID
			return nil
		}); err != nil {
			return nil
		}
		n, err := discord.NewNotifier(discord.Config{API: rest, Store: threads, Gates: gs, BotUserID: bot, Clock: clock, Logger: log})
		if err != nil {
			return err
		}
		// Kept after the gateway closes: REST delivery still works, and the
		// queue may still be draining status wake-ups.
		notif.discord.Store(n)
		conn, err := discord.NewGoConn(token)
		if err != nil {
			return err
		}
		in, err := discord.NewInbound(discord.InboundConfig{
			Conn: conn, ControlPlane: cp, AllowedChannelIDs: channels, Links: links, Gates: gs, Threads: threads, Logger: log,
		})
		if err != nil {
			return err
		}
		return discord.NewSession(conn, in).Run(ctx)
	}}
}

func intakeComponent(cfg *config.Config, store ports.Store, ws domain.WorkspaceID, cp ports.ControlPlane, gh *ghclient.Client,
	ids ports.IDGenerator, clock ports.Clock, log *slog.Logger) component {
	return component{name: "github.intake", run: func(ctx context.Context) error {
		var binds []intake.Binding
		if err := retryUntil(ctx, log, "project sync", 5*time.Minute, func(ctx context.Context) error {
			var err error
			binds, err = syncProjects(ctx, store, ids, clock, ws, cfg, githubRepoLookup(gh.GitHub()))
			return err
		}); err != nil {
			return nil
		}
		p, err := intake.New(intake.Options{
			GitHub: gh.GitHub(), RateLimit: gh.RateLimit, ControlPlane: cp, Jobs: activeJobs{store: store, workspace: ws},
			Receipts: store.Receipts(), IDs: ids, Clock: clock, Bindings: binds, Logger: log,
		})
		if err != nil {
			return err
		}
		return p.Run(ctx)
	}}
}

// forwardHandler breaks the queue/pipeline construction cycle.
type forwardHandler struct {
	mu   sync.RWMutex
	next queue.Handler
}

func (f *forwardHandler) set(h queue.Handler) { f.mu.Lock(); f.next = h; f.mu.Unlock() }

func (f *forwardHandler) Handle(ctx context.Context, w ports.Wakeup) error {
	f.mu.RLock()
	h := f.next
	f.mu.RUnlock()
	if h == nil {
		return domain.Transient(domain.KindUnavailable, "handler_not_ready", "wake-up handler is not attached", nil)
	}
	return h.Handle(ctx, w)
}

// router dispatches wake-ups by kind.
type router struct {
	handlers map[ports.WakeupKind]queue.Handler
}

func (r *router) Handle(ctx context.Context, w ports.Wakeup) error {
	h, ok := r.handlers[w.Kind]
	if !ok {
		return domain.Permanent(domain.KindInvalid, "wakeup_kind_unknown", "unknown wake-up kind", nil)
	}
	return h.Handle(ctx, w)
}

// lazyWhoIs lets the console authenticator be built before the tailnet node
// starts. Lookups before the node is up fail closed.
type lazyWhoIs struct {
	mu sync.RWMutex
	c  tailscale.WhoIsClient
}

func (l *lazyWhoIs) set(c tailscale.WhoIsClient) { l.mu.Lock(); l.c = c; l.mu.Unlock() }

func (l *lazyWhoIs) WhoIs(ctx context.Context, addr string) (*apitype.WhoIsResponse, error) {
	l.mu.RLock()
	c := l.c
	l.mu.RUnlock()
	if c == nil {
		return nil, errors.New("tailnet not ready")
	}
	return c.WhoIs(ctx, addr)
}

// dockerOptions configures the sandbox manager. Containers run as the
// daemon's own uid:gid, so they can read the 0700 account homes and write the
// worktrees the daemon owns without widening their permissions; a root
// daemon keeps the manager's unprivileged default.
func dockerOptions(cfg *config.Config, wtRoot string, log *slog.Logger) docker.Options {
	o := docker.Options{
		WorktreeRoot: wtRoot, AccountCredentials: accountCredentials(cfg.Workers), Logger: log,
		Egress: docker.Egress{Network: cfg.Sandbox.Egress.Network, ProxyURL: cfg.Sandbox.Egress.ProxyURL,
			AllowedHosts: slices.Clone(cfg.Sandbox.Egress.AllowedHosts), DenyCIDRs: slices.Clone(cfg.Sandbox.Egress.DenyCIDRs)},
	}
	if uid := os.Getuid(); uid > 0 {
		o.User = fmt.Sprintf("%d:%d", uid, os.Getgid())
	}
	return o
}

// workSandbox is the sandbox for planner, implementer and reviewer sessions.
// Provider CLIs must reach their APIs, so with egress configured these
// sandboxes join the internal egress network and reach only the allowlisting
// proxy (docs/specs/orchestration.md, egress allowlists). Check sandboxes keep
// no network.
func workSandbox(cfg *config.Config, image string) ports.SandboxSpec {
	spec := ports.SandboxSpec{Image: image}
	if cfg.Sandbox.Egress.Network != "" {
		spec.Network = ports.NetworkAllowlist
		spec.AllowedHosts = slices.Clone(cfg.Sandbox.Egress.AllowedHosts)
	}
	return spec
}
