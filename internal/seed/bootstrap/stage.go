package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/seed"
)

// Exit codes used by check scripts.
const (
	// exitUnsatisfied means the postcondition does not hold yet.
	exitUnsatisfied = 3
	// exitNeedsOperator means the host is in a state seed must not change,
	// such as an unsupported OS.
	exitNeedsOperator = 4
)

// stage adapts per-stage functions to [seed.Stage].
type stage struct {
	cfg   *Config
	name  string
	phase seed.State
	// tailnet requires the host's tailnet address. Every stage uses it once
	// it is recorded.
	tailnet bool
	plan    func(in seed.Inputs, s settings, settingErrs []error) seed.StagePlan
	check   func(ctx context.Context, h *host) (bool, error)
	apply   func(ctx context.Context, h *host) error
}

func (st *stage) Name() string      { return st.name }
func (st *stage) Phase() seed.State { return st.phase }

func (st *stage) Describe(_ context.Context, pc seed.PlanContext) (seed.StagePlan, error) {
	s, errs := parseSettings(pc.Inputs)
	sp := st.plan(pc.Inputs, s, errs)
	sp.Name, sp.Phase = st.name, st.phase
	return sp, nil
}

func (st *stage) Check(ctx context.Context, sc *seed.StageContext) (bool, error) {
	h, err := st.host(ctx, sc)
	if err != nil {
		return false, err
	}
	return st.check(ctx, h)
}

func (st *stage) Apply(ctx context.Context, sc *seed.StageContext) error {
	h, err := st.host(ctx, sc)
	if err != nil {
		return err
	}
	return st.apply(ctx, h)
}

// host binds a stage invocation to its target host and approved settings.
type host struct {
	cfg    *Config
	sc     *seed.StageContext
	s      settings
	target Target
	log    *slog.Logger
}

func (st *stage) host(ctx context.Context, sc *seed.StageContext) (*host, error) {
	s, errs := parseSettings(sc.Plan.Inputs)
	if len(errs) > 0 {
		return nil, seed.NeedsOperator(fmt.Errorf("invalid bootstrap settings: %w", errors.Join(errs...)))
	}
	log := st.cfg.Logger
	if log == nil {
		log = sc.Logger
	}
	if log == nil {
		log = slog.Default()
	}
	t, err := st.target(ctx, sc, s)
	if err != nil {
		return nil, err
	}
	return &host{
		cfg: st.cfg, sc: sc, s: s, target: t,
		log: log.With("stage", st.name, "host", t.Host),
	}, nil
}

// target selects the endpoint and its pinned host keys. Once the host's
// tailnet address is recorded every stage uses it, because the firewall may
// already block public SSH. Before that, the public endpoint's keys come
// from the provider or, on first contact, from a scan that is journaled so
// every later connection is pinned to it.
func (st *stage) target(ctx context.Context, sc *seed.StageContext, s settings) (Target, error) {
	if ip, ok := sc.Output(OutputHostTailnetIP); ok && ip != "" {
		keys := splitKeys(outputOr(sc, OutputTailnetSSHKeys))
		if len(keys) == 0 {
			return Target{}, seed.NeedsOperator(fmt.Errorf("output %q is not recorded; resume from the %s stage", OutputTailnetSSHKeys, StageTailscaleHost))
		}
		return Target{Host: ip, Port: 22, User: s.sshUser, HostKeys: keys}, nil
	}
	if st.tailnet {
		return Target{}, seed.NeedsOperator(fmt.Errorf("host address output %q is not recorded; the %s stage must succeed first", OutputHostTailnetIP, StageTailscaleHost))
	}
	addr, ok := sc.Output(st.cfg.AddressOutput)
	if !ok || addr == "" {
		return Target{}, seed.NeedsOperator(fmt.Errorf("host address output %q is not recorded; the provider stage must succeed first", st.cfg.AddressOutput))
	}
	t := Target{Host: addr, Port: 22, User: s.sshUser}
	if t.HostKeys = splitKeys(outputOr(sc, OutputHostSSHKeys)); len(t.HostKeys) > 0 {
		return t, nil
	}
	t.HostKeys = splitKeys(outputOr(sc, st.cfg.HostKeysOutput))
	if len(t.HostKeys) == 0 {
		if st.name != StageHostReady {
			return Target{}, seed.NeedsOperator(fmt.Errorf("output %q is not recorded; resume from the %s stage", OutputHostSSHKeys, StageHostReady))
		}
		// Trust on first use. host_ready sends no secrets, and the keys
		// are journaled before any command runs.
		keys, err := st.cfg.Runner.ScanHostKeys(ctx, t)
		if err != nil {
			return Target{}, seed.Transient(err)
		}
		if t.HostKeys = splitKeys(joinKeys(keys)); len(t.HostKeys) == 0 {
			return Target{}, seed.Transient(fmt.Errorf("no valid host keys scanned from %s", addr))
		}
	}
	if err := sc.RecordOutput(ctx, OutputHostSSHKeys, joinKeys(t.HostKeys)); err != nil {
		return Target{}, err
	}
	return t, nil
}

func outputOr(sc *seed.StageContext, key string) string {
	v, _ := sc.Output(key)
	return v
}

// joinKeys encodes host keys as an output value: sorted, one per line.
func joinKeys(keys []string) string {
	var out []string
	for _, k := range keys {
		if f := strings.Fields(k); len(f) >= 2 && validKeyType(f[0]) {
			out = append(out, f[0]+" "+f[1])
		}
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), "\n")
}

func splitKeys(v string) []string {
	if v = joinKeys(strings.Split(v, "\n")); v == "" {
		return nil
	}
	return strings.Split(v, "\n")
}

func (h *host) run(ctx context.Context, c Command) (Result, error) {
	h.log.Debug("running host command", "command", c.Name)
	return h.cfg.Runner.Run(ctx, h.target, c)
}

// failure formats a failed command without its stdin, redacting any known
// secret from its output.
func (h *host) failure(c Command, res Result) error {
	msg := tail(res.Stderr)
	if msg == "" {
		msg = tail(res.Stdout)
	}
	return fmt.Errorf("%s exited %d: %s", c.Name, res.ExitCode, h.sc.Redact(msg))
}

// probe runs a read-only check script. It reports satisfied on exit 0 and
// unsatisfied on exit 3, and returns stdout in both cases.
func (h *host) probe(ctx context.Context, c Command) (bool, string, error) {
	res, err := h.run(ctx, c)
	if err != nil {
		return false, "", seed.Transient(errors.New(h.sc.Redact(err.Error())))
	}
	switch res.ExitCode {
	case 0:
		return true, res.Stdout, nil
	case exitUnsatisfied:
		return false, res.Stdout, nil
	case exitNeedsOperator:
		return false, "", seed.NeedsOperator(h.failure(c, res))
	default:
		return false, "", seed.Transient(h.failure(c, res))
	}
}

// exec runs a mutating script. A transport failure is uncertain because the
// script may have run; the engine reconciles with Check before retrying.
func (h *host) exec(ctx context.Context, c Command) (string, error) {
	res, err := h.run(ctx, c)
	if err != nil {
		return "", seed.Uncertain(errors.New(h.sc.Redact(err.Error())))
	}
	switch res.ExitCode {
	case 0:
		return res.Stdout, nil
	case exitNeedsOperator:
		return "", seed.NeedsOperator(h.failure(c, res))
	default:
		return "", seed.Transient(h.failure(c, res))
	}
}

// waitFor polls cond until it reports true or timeout elapses. It returns
// the last reason cond gave for not being ready.
func (h *host) waitFor(ctx context.Context, timeout time.Duration, cond func() (bool, string, error)) (bool, string, error) {
	deadline := h.cfg.Now().Add(timeout)
	for {
		ok, reason, err := cond()
		if err != nil || ok {
			return ok, reason, err
		}
		if !h.cfg.Now().Before(deadline) {
			return false, reason, nil
		}
		if err := h.cfg.Sleep(ctx, h.cfg.PollInterval); err != nil {
			return false, reason, err
		}
	}
}

func (h *host) output(key string) (string, error) {
	v, ok := h.sc.Output(key)
	if !ok || v == "" {
		return "", seed.NeedsOperator(fmt.Errorf("output %q is not recorded; resume from the stage that records it", key))
	}
	return v, nil
}

func script(lines ...string) string {
	return "set -eu\n" + strings.Join(lines, "\n") + "\n"
}

// checkResult is a Describe check helper.
func checkResult(name string, err error, blocking bool) seed.Check {
	if err != nil {
		return seed.Check{Name: name, Status: seed.CheckFailed, Detail: err.Error(), Blocking: blocking}
	}
	return seed.Check{Name: name, Status: seed.CheckPassed}
}

func secretDeclared(in seed.Inputs, purpose string) error {
	for _, s := range in.Secrets {
		if s.Purpose == purpose {
			return nil
		}
	}
	return fmt.Errorf("secret %q must be declared with a prompt, env, or file source", purpose)
}
