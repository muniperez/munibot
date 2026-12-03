package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"
	"golang.org/x/term"

	"github.com/muniperez/munibot/internal/seed"
	"github.com/muniperez/munibot/internal/seed/bootstrap"
	"github.com/muniperez/munibot/internal/seed/hetzner"
)

// seedEnv holds the process-level dependencies of the seed commands so tests
// can replace them.
type seedEnv struct {
	// Getenv reads environment variables for "env" secret references.
	Getenv func(string) string
	// ReadPassword reads a secret from the operator without echo.
	ReadPassword func(prompt string) (string, error)
	// Stages builds the engine stages. The set must be identical for plan,
	// apply, and resume. Defaults to the Hetzner and bootstrap stages.
	Stages func(o *seedOptions, deliver func(context.Context, bootstrap.Enrollment) error) ([]seed.Stage, error)
	// OpenTTY opens the controlling terminal for one-time sensitive output.
	OpenTTY func() (io.WriteCloser, error)
	// Logger receives engine progress logs. Defaults to a text logger on stderr.
	Logger func(w io.Writer) *slog.Logger
}

func (e *seedEnv) defaults() *seedEnv {
	out := *e
	if out.Getenv == nil {
		out.Getenv = os.Getenv
	}
	if out.ReadPassword == nil {
		out.ReadPassword = terminalPassword
	}
	if out.Stages == nil {
		out.Stages = defaultSeedStages
	}
	if out.OpenTTY == nil {
		out.OpenTTY = func() (io.WriteCloser, error) { return os.OpenFile("/dev/tty", os.O_WRONLY, 0) }
	}
	if out.Logger == nil {
		out.Logger = func(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }
	}
	return &out
}

type seedOptions struct {
	JournalDir  string
	SSHIdentity string
	JSON        bool
}

func addSeedCommand(root *cobra.Command) { root.AddCommand(newSeedCmd(&seedEnv{})) }

func newSeedCmd(env *seedEnv) *cobra.Command {
	env = env.defaults()
	opts := &seedOptions{}
	cmd := &cobra.Command{
		Use:   "seed",
		Short: "Plan and apply the first MuniBot deployment",
		Long: `Plan and apply the first MuniBot deployment.

plan records a reviewable plan and prints its digest without changing anything.
apply and resume execute a plan only when given exactly that digest. Digest
approval is local and is not proof of a human's identity.

Secret values are never accepted as flags or arguments. Each secret is read from
an environment variable or file named in the config, or from a hidden prompt.`,
	}
	cmd.PersistentFlags().StringVar(&opts.JournalDir, "journal-dir", "", "seed journal directory (default $MUNIBOT_SEED_DIR or the user state directory)")
	cmd.PersistentFlags().StringVar(&opts.SSHIdentity, "ssh-identity", "", "SSH private key file used to reach the new host")
	cmd.PersistentFlags().BoolVar(&opts.JSON, "json", false, "print machine-readable JSON")
	cmd.AddCommand(
		newSeedPlanCmd(env, opts),
		newSeedApplyCmd(env, opts, false),
		newSeedApplyCmd(env, opts, true),
		newSeedStatusCmd(env, opts),
	)
	return cmd
}

func newSeedPlanCmd(env *seedEnv, opts *seedOptions) *cobra.Command {
	var configPath string
	cmd := &cobra.Command{
		Use:   "plan --config FILE",
		Short: "Record a seed plan and print its digest",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := loadSeedConfig(configPath)
			if err != nil {
				return err
			}
			in, err := cfg.inputs(filepath.Dir(configPath))
			if err != nil {
				return err
			}
			eng, err := newSeedEngine(cmd, env, opts, nil)
			if err != nil {
				return err
			}
			plan, digest, err := eng.Plan(cmd.Context(), in)
			if err != nil {
				return err
			}
			if opts.JSON {
				b, err := seed.MarshalPlanJSON(plan, digest)
				if err != nil {
					return err
				}
				_, err = cmd.OutOrStdout().Write(append(b, '\n'))
				return err
			}
			if err := seed.RenderPlan(cmd.OutOrStdout(), plan, digest); err != nil {
				return err
			}
			dir, err := seedJournalDir(env, opts)
			if err != nil {
				return err
			}
			flags := "--journal-dir " + shellWord(dir)
			if opts.SSHIdentity != "" {
				flags += " --ssh-identity " + shellWord(opts.SSHIdentity)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "\nRun: %s\nApprove with: munibot seed %s apply %s --digest %s\n"+
				"Digest approval is local and is not proof of a human's identity.\n", plan.RunID, flags, plan.RunID, digest)
			return nil
		},
	}
	cmd.Flags().StringVar(&configPath, "config", "", "seed inputs file (YAML, see deploy/examples/seed.yaml)")
	_ = cmd.MarkFlagRequired("config")
	return cmd
}

func newSeedApplyCmd(env *seedEnv, opts *seedOptions, resume bool) *cobra.Command {
	var digest string
	use, short := "apply RUN_ID --digest DIGEST", "Approve and execute a planned run"
	if resume {
		use, short = "resume RUN_ID --digest DIGEST", "Continue an interrupted or failed run"
	}
	cmd := &cobra.Command{
		Use:   use,
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if digest == "" {
				return seed.ErrMissingDigest
			}
			deliver := func(_ context.Context, e bootstrap.Enrollment) error { return deliverEnrollment(env, e) }
			eng, err := newSeedEngine(cmd, env, opts, deliver)
			if err != nil {
				return err
			}
			req := seed.ApplyRequest{RunID: args[0], Digest: digest, Actor: localActor()}
			var run *seed.Run
			if resume {
				run, err = eng.Resume(cmd.Context(), req)
			} else {
				run, err = eng.Apply(cmd.Context(), req)
			}
			return finishSeed(cmd, opts, run, err)
		},
	}
	cmd.Flags().StringVar(&digest, "digest", "", "the exact digest shown by `munibot seed plan`")
	return cmd
}

func newSeedStatusCmd(env *seedEnv, opts *seedOptions) *cobra.Command {
	return &cobra.Command{
		Use:   "status [RUN_ID]",
		Short: "Show a run, or list runs",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, err := newSeedEngine(cmd, env, opts, nil)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if len(args) == 0 {
				ids, err := eng.Runs(cmd.Context())
				if err != nil {
					return err
				}
				slices.Sort(ids)
				if opts.JSON {
					return writeJSON(out, ids)
				}
				for _, id := range ids {
					run, err := eng.Status(cmd.Context(), id)
					if err != nil {
						fmt.Fprintf(out, "%s\tunreadable: %v\n", id, err)
						continue
					}
					fmt.Fprintf(out, "%s\t%s\n", id, run.State)
				}
				return nil
			}
			run, err := eng.Status(cmd.Context(), args[0])
			if err != nil {
				return err
			}
			if opts.JSON {
				return writeJSON(out, statusView(run))
			}
			renderRun(out, run)
			return nil
		},
	}
}

// deliverEnrollment shows the plaintext code only on the controlling
// terminal, never through the command's output streams, which may be piped or
// captured. A write failure means the code was not delivered.
func deliverEnrollment(env *seedEnv, e bootstrap.Enrollment) error {
	tty, err := env.OpenTTY()
	if err != nil {
		return fmt.Errorf("open controlling terminal for the enrollment code: %w", err)
	}
	_, werr := fmt.Fprintf(tty, "\nOwner enrollment (shown once; it expires %s):\n  URL:  %s\n  Code: %s\n\n",
		e.ExpiresAt.UTC().Format("2006-01-02 15:04 MST"), e.URL, e.Code.Reveal())
	cerr := tty.Close()
	if werr != nil {
		return fmt.Errorf("write the enrollment code to the terminal: %w", werr)
	}
	if cerr != nil {
		return fmt.Errorf("close the terminal: %w", cerr)
	}
	return nil
}

// shellWord quotes s for display in a copy-pasteable shell command.
func shellWord(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@%+=:,./-_") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// finishSeed prints the outcome of apply or resume and maps engine errors to
// operator guidance.
func finishSeed(cmd *cobra.Command, opts *seedOptions, run *seed.Run, err error) error {
	out := cmd.OutOrStdout()
	var (
		fr    *seed.FailureReport
		stale *seed.StaleError
		block *seed.BlockedError
	)
	switch {
	case err == nil:
		if opts.JSON {
			return writeJSON(out, statusView(run))
		}
		renderRun(out, run)
		fmt.Fprintf(out, "Seed run %s is complete.\n", run.ID)
		return nil
	case errors.As(err, &fr):
		_ = seed.RenderFailure(cmd.ErrOrStderr(), fr)
		return err
	case errors.As(err, &stale):
		_ = seed.RenderChanges(cmd.ErrOrStderr(), stale.Changes)
		return err
	case errors.As(err, &block):
		fmt.Fprintln(cmd.ErrOrStderr(), "The plan has unresolved blockers:")
		for _, c := range block.Blockers {
			fmt.Fprintf(cmd.ErrOrStderr(), "  %s: %s\n", c.Name, c.Detail)
		}
		return err
	case errors.Is(err, seed.ErrRunLocked):
		return fmt.Errorf("another munibot seed process is working on this run; wait for it to finish: %w", err)
	}
	return err
}

// runView is the JSON shape of status output. It omits the full plan; use
// `seed plan --json` output for that.
type runView struct {
	ID        string             `json:"id"`
	State     seed.State         `json:"state"`
	Digest    seed.Digest        `json:"digest"`
	Approved  bool               `json:"approved"`
	Stages    []seed.StageRecord `json:"stages"`
	Outputs   map[string]string  `json:"outputs,omitempty"`
	Resources []seed.ResourceRef `json:"resources,omitempty"`
	LastError string             `json:"last_error,omitempty"`
	Secrets   []seed.SecretRef   `json:"secret_references,omitempty"`
	Updated   string             `json:"updated_at"`
}

func statusView(r *seed.Run) runView {
	v := runView{
		ID: r.ID, State: r.State, Digest: r.Digest, Approved: r.Approval != nil,
		Stages: r.Stages, Outputs: r.Outputs, Resources: r.Resources, LastError: r.LastError,
		Updated: r.UpdatedAt.UTC().Format("2006-01-02T15:04:05Z"),
	}
	if r.Plan != nil {
		v.Secrets = r.Plan.Inputs.Secrets
	}
	return v
}

func renderRun(w io.Writer, r *seed.Run) {
	fmt.Fprintf(w, "Run:      %s\nState:    %s\nDigest:   %s\n", r.ID, r.State, r.Digest)
	if r.Approval != nil {
		fmt.Fprintf(w, "Approved: %s by %s\n", r.Approval.At.UTC().Format("2006-01-02 15:04 MST"), r.Approval.Actor)
	}
	if r.LastError != "" {
		fmt.Fprintf(w, "Blocker:  %s\n", r.LastError)
	}
	fmt.Fprintln(w, "Stages:")
	for _, s := range r.Stages {
		line := fmt.Sprintf("  %-34s %-10s attempts=%d", s.Name, s.Status, s.Attempts)
		if s.LastError != "" {
			line += "  error: " + s.LastError
		}
		fmt.Fprintln(w, line)
	}
	if len(r.Resources) > 0 {
		fmt.Fprintln(w, "Resources:")
		for _, res := range r.Resources {
			fmt.Fprintf(w, "  %s/%s %s\n", res.Kind, res.Name, res.ExternalID)
		}
	}
	if len(r.Outputs) > 0 {
		fmt.Fprintln(w, "Outputs:")
		keys := make([]string, 0, len(r.Outputs))
		for k := range r.Outputs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %s = %s\n", k, r.Outputs[k])
		}
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func localActor() string {
	if u, err := user.Current(); err == nil && u.Username != "" {
		return "local:" + u.Username
	}
	return "local"
}

func seedJournalDir(env *seedEnv, opts *seedOptions) (string, error) {
	switch {
	case opts.JournalDir != "":
		return opts.JournalDir, nil
	case env.Getenv("MUNIBOT_SEED_DIR") != "":
		return env.Getenv("MUNIBOT_SEED_DIR"), nil
	case env.Getenv("XDG_STATE_HOME") != "":
		return filepath.Join(env.Getenv("XDG_STATE_HOME"), "munibot", "seed"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("locate journal directory (use --journal-dir): %w", err)
	}
	return filepath.Join(home, ".local", "state", "munibot", "seed"), nil
}

func newSeedEngine(cmd *cobra.Command, env *seedEnv, opts *seedOptions, deliver func(context.Context, bootstrap.Enrollment) error) (*seed.Engine, error) {
	dir, err := seedJournalDir(env, opts)
	if err != nil {
		return nil, err
	}
	journal, err := seed.OpenFileJournal(dir)
	if err != nil {
		return nil, err
	}
	if deliver == nil {
		deliver = func(context.Context, bootstrap.Enrollment) error {
			return errors.New("enrollment delivery is only available during apply")
		}
	}
	o := *opts
	o.JournalDir = dir
	stages, err := env.Stages(&o, deliver)
	if err != nil {
		return nil, err
	}
	return seed.New(seed.Config{
		Journal: journal,
		Stages:  stages,
		Secrets: newSecretSource(env),
		Logger:  env.Logger(cmd.ErrOrStderr()),
	})
}

func defaultSeedStages(o *seedOptions, deliver func(context.Context, bootstrap.Enrollment) error) ([]seed.Stage, error) {
	known := filepath.Join(o.JournalDir, "known_hosts")
	runner := &deadlineRunner{Runner: &bootstrap.OpenSSH{KnownHostsDir: known, IdentityFile: o.SSHIdentity}, timeout: sshCommandTimeout}
	if err := os.MkdirAll(known, 0o700); err != nil {
		return nil, fmt.Errorf("create known_hosts directory: %w", err)
	}
	hcfg := hetzner.Config{UserData: []byte(bootstrap.CloudInit())}
	boot, err := bootstrap.Stages(bootstrap.Config{
		Runner:            runner,
		DeliverEnrollment: deliver,
	})
	if err != nil {
		return nil, err
	}
	var issued atomic.Bool
	var enroll seed.Stage
	for i, st := range boot {
		if st.Name() == bootstrap.StageOwnerEnrollment {
			enroll = st
			boot[i] = &issuedTracker{Stage: st, issued: &issued}
		}
	}
	if enroll == nil {
		return nil, errors.New("bootstrap stages have no owner enrollment stage")
	}
	stages := hetzner.Stages(hcfg)
	stages = append(stages, boot...)
	stages = append(stages, hetzner.CloseBootstrapSSH(hcfg))
	// Last, so the run stays resumable until the owner has redeemed the code.
	return append(stages, &ownerConfirmedStage{
		runner: runner, reissue: enroll.Apply, recheck: enroll.Check, issued: &issued,
		checkTimeout: ownerCheckTimeout, wait: ownerConfirmWait, poll: ownerConfirmPoll,
	}), nil
}

// issuedTracker records that the enrollment stage issued a code in this process.
type issuedTracker struct {
	seed.Stage
	issued *atomic.Bool
}

func (t *issuedTracker) Apply(ctx context.Context, sc *seed.StageContext) error {
	err := t.Stage.Apply(ctx, sc)
	if err == nil {
		t.issued.Store(true)
	}
	return err
}

// Bounds that keep a stalled SSH session from holding the run lock forever.
const (
	sshCommandTimeout = 10 * time.Minute
	ownerCheckTimeout = 30 * time.Second
	ownerConfirmWait  = 2 * time.Minute
	ownerConfirmPoll  = 5 * time.Second
)

// deadlineRunner bounds every remote command and key scan.
type deadlineRunner struct {
	bootstrap.Runner
	timeout time.Duration
}

func (d *deadlineRunner) Run(ctx context.Context, t bootstrap.Target, c bootstrap.Command) (bootstrap.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	return d.Runner.Run(ctx, t, c)
}

func (d *deadlineRunner) ScanHostKeys(ctx context.Context, t bootstrap.Target) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	return d.Runner.ScanHostKeys(ctx, t)
}

// StageOwnerConfirmed keeps a run open until the daemon consumed the owner
// enrollment code.
//
// Daemon contract (issue #67): when the owner redeems a code, the daemon
// atomically renames bootstrap.EnrollmentPendingFile to
// bootstrap.EnrollmentConsumedFile; that file is the only proof of enrollment
// this stage accepts. The daemon must accept a code only if its hash equals
// code_sha256 of the current pending file, re-read on every attempt. A
// replacement issued by resume overwrites the pending file, so every earlier
// code stops working.
const StageOwnerConfirmed = "seed.owner_confirmed"

type ownerConfirmedStage struct {
	runner  bootstrap.Runner
	reissue func(context.Context, *seed.StageContext) error
	// recheck is the enrollment stage's Check; it journals the new expiry
	// after a reissue.
	recheck func(context.Context, *seed.StageContext) (bool, error)
	issued  *atomic.Bool
	// checkTimeout bounds one marker check; wait bounds the polling after a
	// code is issued, after which the run stays resumable.
	checkTimeout, wait, poll time.Duration
	sleep                    func(context.Context, time.Duration) error
}

func (*ownerConfirmedStage) Name() string      { return StageOwnerConfirmed }
func (*ownerConfirmedStage) Phase() seed.State { return seed.StateVerifying }

func (*ownerConfirmedStage) Describe(context.Context, seed.PlanContext) (seed.StagePlan, error) {
	return seed.StagePlan{
		Summary: "Wait until the owner has redeemed the enrollment code in the private console; the run stays resumable until then",
		Warnings: []string{
			"Resuming before the code is redeemed issues a replacement code, which invalidates the previous one. Resume also reissues an expired or lost code.",
		},
	}, nil
}

func (s *ownerConfirmedStage) target(sc *seed.StageContext) (bootstrap.Target, error) {
	ip, _ := sc.Output(bootstrap.OutputHostTailnetIP)
	keys := strings.Split(strings.TrimSpace(func() string { v, _ := sc.Output(bootstrap.OutputTailnetSSHKeys); return v }()), "\n")
	if ip == "" || len(keys) == 0 || keys[0] == "" {
		return bootstrap.Target{}, seed.NeedsOperator(errors.New("the host's tailnet address and SSH keys are not recorded; resume from the earlier bootstrap stages"))
	}
	user := sc.Plan.Inputs.Settings[bootstrap.SettingSSHUser]
	if user == "" {
		user = "root"
	}
	return bootstrap.Target{Host: ip, Port: 22, User: user, HostKeys: keys}, nil
}

func (s *ownerConfirmedStage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	t, err := s.target(sc)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(ctx, s.checkTimeout)
	defer cancel()
	res, err := s.runner.Run(ctx, t, bootstrap.Command{Name: "owner_confirmed.check", Script: "test -f " + bootstrap.EnrollmentConsumedFile})
	if err != nil {
		return false, seed.Transient(err)
	}
	switch res.ExitCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, seed.Transient(fmt.Errorf("owner enrollment status check exited %d", res.ExitCode))
}

func (s *ownerConfirmedStage) Apply(ctx context.Context, sc *seed.StageContext) error {
	if !s.issued.Load() {
		if err := s.reissue(ctx, sc); err != nil {
			return err
		}
		if _, err := s.recheck(ctx, sc); err != nil {
			return fmt.Errorf("record the replacement enrollment code expiry: %w", err)
		}
	}
	if err := s.waitForOwner(ctx, sc); err != nil {
		return err
	}
	return nil
}

// waitForOwner polls for the consumed marker for a bounded time and returns
// nil if the owner enrolled. Otherwise the run stays resumable.
func (s *ownerConfirmedStage) waitForOwner(ctx context.Context, sc *seed.StageContext) error {
	sleep := s.sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	deadline := time.Now().Add(s.wait)
	for {
		ok, err := s.Check(ctx, sc)
		if err == nil && ok {
			return nil
		}
		if ctx.Err() != nil || !time.Now().Add(s.poll).Before(deadline) {
			break
		}
		if sleep(ctx, s.poll) != nil {
			break
		}
	}
	return seed.NeedsOperator(errors.New("the owner has not redeemed the enrollment code yet; redeem it in the private console, then run `munibot seed resume` (resume issues a replacement code if it was lost or expired)"))
}

// Secret sources understood by the CLI.
const (
	secretSourcePrompt = "prompt"
	secretSourceEnv    = "env"
	secretSourceFile   = "file"
)

// newSecretSource resolves plan secret references. Prompted values are
// cached for the process so repeated stage checks do not ask twice.
func newSecretSource(env *seedEnv) seed.SecretSource {
	cache := map[string]seed.Secret{}
	return seed.SecretSourceFunc(func(_ context.Context, ref seed.SecretRef) (seed.Secret, error) {
		if s, ok := cache[ref.Purpose]; ok {
			return s, nil
		}
		var val string
		switch ref.Source {
		case secretSourceEnv:
			val = env.Getenv(ref.Ref)
			if val == "" {
				return seed.Secret{}, fmt.Errorf("secret %q: environment variable %s is empty or unset", ref.Purpose, ref.Ref)
			}
		case secretSourceFile:
			b, err := os.ReadFile(ref.Ref)
			if err != nil {
				return seed.Secret{}, fmt.Errorf("secret %q: read %s: %w", ref.Purpose, ref.Ref, err)
			}
			val = strings.TrimRight(string(b), "\r\n")
			if val == "" {
				return seed.Secret{}, fmt.Errorf("secret %q: file %s is empty", ref.Purpose, ref.Ref)
			}
		case secretSourcePrompt:
			v, err := env.ReadPassword(fmt.Sprintf("Enter %s: ", ref.Purpose))
			if err != nil {
				return seed.Secret{}, fmt.Errorf("secret %q: %w", ref.Purpose, err)
			}
			if v == "" {
				return seed.Secret{}, fmt.Errorf("secret %q: empty value", ref.Purpose)
			}
			val = v
		default:
			return seed.Secret{}, fmt.Errorf("secret %q: unsupported source %q", ref.Purpose, ref.Source)
		}
		s := seed.NewSecret(val)
		cache[ref.Purpose] = s
		return s, nil
	})
}

// terminalPassword reads a line from the controlling terminal without echo.
func terminalPassword(prompt string) (string, error) {
	f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", errors.New("no terminal available for the prompt; use an env or file secret reference")
	}
	defer f.Close()
	fmt.Fprint(f, prompt)
	b, err := term.ReadPassword(int(f.Fd()))
	fmt.Fprintln(f)
	if err != nil {
		return "", fmt.Errorf("read secret: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

// seedHetznerConfig is the hetzner block of the seed config.
type seedHetznerConfig struct {
	ServerType string `yaml:"server_type"`
	// Architecture is the server type's linux architecture, amd64 or
	// arm64. Optional; derived from ServerType when empty.
	Architecture        string `yaml:"architecture"`
	Image               string `yaml:"image"`
	ServerName          string `yaml:"server_name"`
	SSHPublicKeyFile    string `yaml:"ssh_public_key_file"`
	BootstrapSSH        bool   `yaml:"bootstrap_ssh"`
	BootstrapSSHSources string `yaml:"bootstrap_ssh_sources"`
}

// seedConfig is the non-secret operator input file. Secrets appear only as
// references.
type seedConfig struct {
	InstanceID string `yaml:"instance_id"`
	Provider   struct {
		Project string `yaml:"project"`
		Region  string `yaml:"region"`
	} `yaml:"provider"`
	Hetzner seedHetznerConfig `yaml:"hetzner"`
	Access  struct {
		NodeName string `yaml:"node_name"`
		Hostname string `yaml:"hostname"`
	} `yaml:"access"`
	Owner struct {
		TailscaleUser string `yaml:"tailscale_user"`
	} `yaml:"owner"`
	Release struct {
		Version           string `yaml:"version"`
		InstallerSHA256   string `yaml:"installer_sha256"`
		ChecksumsSHA256   string `yaml:"checksums_sha256"`
		EnrollmentTTL     string `yaml:"enrollment_ttl"`
		SSHUser           string `yaml:"ssh_user"`
		TailscaleHostName string `yaml:"tailscale_host_name"`
		// LocalArchive and LocalInstaller select local artifact mode: a
		// locally built linux archive and the deploy/install.sh to upload
		// instead of downloading a published release.
		LocalArchive   string `yaml:"local_archive"`
		LocalInstaller string `yaml:"local_installer"`
	} `yaml:"release"`
	Secrets map[string]struct {
		Source string `yaml:"source"`
		Ref    string `yaml:"ref"`
	} `yaml:"secrets"`
}

// serverArch is the configured architecture or, when unset, the one
// Hetzner uses for the server type: the CAX family is arm64 (Ampere), every
// other family is amd64.
func (h seedHetznerConfig) serverArch() string {
	switch {
	case h.Architecture != "":
		return h.Architecture
	case h.ServerType == "":
		return ""
	case strings.HasPrefix(strings.ToLower(h.ServerType), "cax"):
		return "arm64"
	}
	return "amd64"
}

func loadSeedConfig(path string) (*seedConfig, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read seed config: %w", err)
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	var c seedConfig
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parse seed config %s: %w", path, err)
	}
	return &c, nil
}

// requiredSecrets are the secret purposes the stages use, in plan order.
var requiredSecrets = []string{hetzner.TokenPurpose, bootstrap.SecretHostAuthKey, bootstrap.SecretDaemonAuthKey}

func (c *seedConfig) inputs(baseDir string) (seed.Inputs, error) {
	settings := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			settings[k] = v
		}
	}
	set(hetzner.SettingServerType, c.Hetzner.ServerType)
	set(bootstrap.SettingServerArch, c.Hetzner.serverArch())
	set(hetzner.SettingImage, c.Hetzner.Image)
	set(hetzner.SettingServerName, c.Hetzner.ServerName)
	set(hetzner.SettingBootstrapSSHSources, c.Hetzner.BootstrapSSHSources)
	if c.Hetzner.BootstrapSSH {
		settings[hetzner.SettingBootstrapSSH] = "true"
	}
	if !c.Hetzner.BootstrapSSH || c.Hetzner.SSHPublicKeyFile == "" {
		return seed.Inputs{}, errors.New("hetzner.bootstrap_ssh: true and hetzner.ssh_public_key_file are required; the host is bootstrapped over temporary SSH with your key")
	}
	key, err := readPublicKey(resolvePath(baseDir, c.Hetzner.SSHPublicKeyFile))
	if err != nil {
		return seed.Inputs{}, err
	}
	set(hetzner.SettingSSHPublicKey, key)
	set(bootstrap.SettingReleaseVersion, c.Release.Version)
	set(bootstrap.SettingInstallerSHA256, c.Release.InstallerSHA256)
	set(bootstrap.SettingChecksumsSHA256, c.Release.ChecksumsSHA256)
	if err := c.localRelease(baseDir, settings); err != nil {
		return seed.Inputs{}, err
	}
	set(bootstrap.SettingEnrollmentTTL, c.Release.EnrollmentTTL)
	set(bootstrap.SettingSSHUser, c.Release.SSHUser)
	set(bootstrap.SettingHostNodeName, c.Release.TailscaleHostName)

	var secrets []seed.SecretRef
	for purpose := range c.Secrets {
		if !slices.Contains(requiredSecrets, purpose) {
			return seed.Inputs{}, fmt.Errorf("secrets.%s is not a secret this seed uses (want %s)", purpose, strings.Join(requiredSecrets, ", "))
		}
	}
	for _, purpose := range requiredSecrets {
		s, ok := c.Secrets[purpose]
		if !ok {
			s.Source = secretSourcePrompt
		}
		switch s.Source {
		case secretSourcePrompt:
			if s.Ref != "" {
				return seed.Inputs{}, fmt.Errorf("secrets.%s: prompt sources take no ref", purpose)
			}
		case secretSourceEnv, secretSourceFile:
			if s.Ref == "" {
				return seed.Inputs{}, fmt.Errorf("secrets.%s: %s source needs a ref", purpose, s.Source)
			}
		default:
			return seed.Inputs{}, fmt.Errorf("secrets.%s: source %q must be prompt, env, or file", purpose, s.Source)
		}
		ref := s.Ref
		if s.Source == secretSourceFile {
			ref = resolvePath(baseDir, ref)
		}
		secrets = append(secrets, seed.SecretRef{Purpose: purpose, Source: s.Source, Ref: ref})
	}

	node := c.Access.NodeName
	if node == "" {
		node = "munibot"
	}
	in := seed.Inputs{
		InstanceID: c.InstanceID,
		Provider:   seed.ProviderTarget{Name: hetzner.ProviderName, Project: c.Provider.Project, Region: c.Provider.Region},
		Settings:   settings,
		Access:     seed.Access{Mode: seed.AccessTailscale, NodeName: node, Hostname: c.Access.Hostname},
		Owner:      seed.Owner{Method: bootstrap.OwnerMethodEnrollmentCode, Identity: c.Owner.TailscaleUser},
		Secrets:    secrets,
	}
	if c.Access.Hostname == "" {
		return seed.Inputs{}, errors.New("access.hostname is required (the daemon's MagicDNS name)")
	}
	if c.Owner.TailscaleUser == "" {
		return seed.Inputs{}, errors.New("owner.tailscale_user is required (login name or numeric user ID)")
	}
	return in, in.Validate()
}

// localRelease fills the local artifact mode settings, including the
// artifact digests, when release.local_archive is set. Pinned version and
// digests in the config, if any, must match the local files.
func (c *seedConfig) localRelease(baseDir string, settings map[string]string) error {
	if c.Release.LocalArchive == "" && c.Release.LocalInstaller == "" {
		return nil
	}
	if c.Release.LocalArchive == "" || c.Release.LocalInstaller == "" {
		return errors.New("release.local_archive and release.local_installer must be set together")
	}
	local, err := bootstrap.LocalReleaseSettings(resolvePath(baseDir, c.Release.LocalArchive), resolvePath(baseDir, c.Release.LocalInstaller))
	if err != nil {
		return err
	}
	for field, key := range map[string]string{
		"release.version":          bootstrap.SettingReleaseVersion,
		"release.installer_sha256": bootstrap.SettingInstallerSHA256,
		"release.checksums_sha256": bootstrap.SettingChecksumsSHA256,
	} {
		if v := settings[key]; v != "" && v != local[key] {
			return fmt.Errorf("%s %q does not match the local artifacts (%q); omit it or correct it", field, v, local[key])
		}
	}
	maps.Copy(settings, local)
	return nil
}

// resolvePath expands a leading ~/ and resolves relative paths against the
// config file's directory so plans are independent of the working directory.
func resolvePath(baseDir, p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(baseDir, p)
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// readPublicKey returns the single SSH public key in the file in normalized
// form. It never includes file content in errors, so a private key passed by
// mistake is not echoed.
func readPublicKey(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("read hetzner.ssh_public_key_file: %w", err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 16<<10+1))
	if err != nil {
		return "", fmt.Errorf("read hetzner.ssh_public_key_file: %w", err)
	}
	invalid := fmt.Errorf("hetzner.ssh_public_key_file %s must contain exactly one SSH public key", path)
	if len(b) > 16<<10 {
		return "", invalid
	}
	lines := 0
	for _, l := range strings.Split(string(b), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines++
		}
	}
	pub, _, options, rest, err := ssh.ParseAuthorizedKey(b)
	if err != nil || lines != 1 || len(options) > 0 {
		return "", invalid
	}
	if _, _, _, _, err := ssh.ParseAuthorizedKey(rest); err == nil || len(bytes.TrimSpace(rest)) > 0 && !onlyComments(rest) {
		return "", invalid
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))), nil
}

func onlyComments(b []byte) bool {
	for _, line := range strings.Split(string(b), "\n") {
		if l := strings.TrimSpace(line); l != "" && !strings.HasPrefix(l, "#") {
			return false
		}
	}
	return true
}
