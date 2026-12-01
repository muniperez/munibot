package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"
	"go.yaml.in/yaml/v3"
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
			in, err := cfg.inputs()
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
			fmt.Fprintf(cmd.OutOrStdout(), "\nRun: %s\nApprove with: munibot seed apply %s --digest %s\n"+
				"Digest approval is local and is not proof of a human's identity.\n", plan.RunID, plan.RunID, digest)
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
			deliver := func(_ context.Context, e bootstrap.Enrollment) error {
				w := cmd.ErrOrStderr()
				fmt.Fprintf(w, "\nOwner enrollment (shown once; it expires %s):\n  URL:  %s\n  Code: %s\n\n",
					e.ExpiresAt.UTC().Format("2006-01-02 15:04 MST"), e.URL, e.Code.Reveal())
				return nil
			}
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
	if err := os.MkdirAll(known, 0o700); err != nil {
		return nil, fmt.Errorf("create known_hosts directory: %w", err)
	}
	hcfg := hetzner.Config{UserData: []byte(bootstrap.CloudInit())}
	boot, err := bootstrap.Stages(bootstrap.Config{
		Runner:            &bootstrap.OpenSSH{KnownHostsDir: known, IdentityFile: o.SSHIdentity},
		DeliverEnrollment: deliver,
	})
	if err != nil {
		return nil, err
	}
	stages := hetzner.Stages(hcfg)
	stages = append(stages, boot...)
	return append(stages, hetzner.CloseBootstrapSSH(hcfg)), nil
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

// seedConfig is the non-secret operator input file. Secrets appear only as
// references.
type seedConfig struct {
	InstanceID string `yaml:"instance_id"`
	Provider   struct {
		Project string `yaml:"project"`
		Region  string `yaml:"region"`
	} `yaml:"provider"`
	Hetzner struct {
		ServerType          string `yaml:"server_type"`
		Image               string `yaml:"image"`
		ServerName          string `yaml:"server_name"`
		SSHPublicKeyFile    string `yaml:"ssh_public_key_file"`
		BootstrapSSH        bool   `yaml:"bootstrap_ssh"`
		BootstrapSSHSources string `yaml:"bootstrap_ssh_sources"`
	} `yaml:"hetzner"`
	Access struct {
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
	} `yaml:"release"`
	Secrets map[string]struct {
		Source string `yaml:"source"`
		Ref    string `yaml:"ref"`
	} `yaml:"secrets"`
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

func (c *seedConfig) inputs() (seed.Inputs, error) {
	settings := map[string]string{}
	set := func(k, v string) {
		if v != "" {
			settings[k] = v
		}
	}
	set(hetzner.SettingServerType, c.Hetzner.ServerType)
	set(hetzner.SettingImage, c.Hetzner.Image)
	set(hetzner.SettingServerName, c.Hetzner.ServerName)
	set(hetzner.SettingBootstrapSSHSources, c.Hetzner.BootstrapSSHSources)
	if c.Hetzner.BootstrapSSH {
		settings[hetzner.SettingBootstrapSSH] = "true"
	}
	if c.Hetzner.SSHPublicKeyFile != "" {
		b, err := os.ReadFile(c.Hetzner.SSHPublicKeyFile)
		if err != nil {
			return seed.Inputs{}, fmt.Errorf("read hetzner.ssh_public_key_file: %w", err)
		}
		set(hetzner.SettingSSHPublicKey, strings.TrimSpace(string(b)))
	}
	set(bootstrap.SettingReleaseVersion, c.Release.Version)
	set(bootstrap.SettingInstallerSHA256, c.Release.InstallerSHA256)
	set(bootstrap.SettingChecksumsSHA256, c.Release.ChecksumsSHA256)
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
		secrets = append(secrets, seed.SecretRef{Purpose: purpose, Source: s.Source, Ref: s.Ref})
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
