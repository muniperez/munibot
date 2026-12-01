package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/muniperez/munibot/internal/config"
	"github.com/muniperez/munibot/internal/console"
	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/orchestrator/chat"
	"github.com/muniperez/munibot/internal/ports"
	"go.yaml.in/yaml/v3"
)

// --- jobs dashboard ---

type jobsReader struct{ s ports.Store }

func (r jobsReader) ListJobs(ctx context.Context, ws domain.WorkspaceID, f ports.JobFilter) ([]domain.Job, error) {
	return r.s.Jobs().ListJobs(ctx, ws, f)
}
func (r jobsReader) GetJob(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) (domain.Job, error) {
	return r.s.Jobs().GetJob(ctx, ws, id)
}
func (r jobsReader) GetPlan(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, rev int) (domain.Plan, error) {
	return r.s.Plans().GetPlan(ctx, ws, id, rev)
}
func (r jobsReader) ListRuns(ctx context.Context, ws domain.WorkspaceID, id domain.JobID) ([]domain.Run, error) {
	return r.s.Runs().ListRuns(ctx, ws, id)
}
func (r jobsReader) GetRun(ctx context.Context, ws domain.WorkspaceID, id domain.RunID) (domain.Run, error) {
	return r.s.Runs().GetRun(ctx, ws, id)
}
func (r jobsReader) ListJobEvents(ctx context.Context, ws domain.WorkspaceID, id domain.JobID, after int64) ([]domain.JobEvent, error) {
	return r.s.Jobs().ListJobEvents(ctx, ws, id, after)
}
func (r jobsReader) ListWorkerEvents(ctx context.Context, ws domain.WorkspaceID, id domain.RunID, after int64, limit int) ([]domain.WorkerEvent, error) {
	return r.s.WorkerEvents().ListWorkerEvents(ctx, ws, id, after, limit)
}

// --- console chat ---

const maxStashedReplies = 256

// chatBroker hands console chat replies to the request waiting for them.
// Replies that arrive before the waiter (or after it left) are stashed
// briefly; they remain available through History either way.
type chatBroker struct {
	mu      sync.Mutex
	waiters map[domain.ChatMessageID]chan domain.ChatMessage
	stash   map[domain.ChatMessageID]domain.ChatMessage
	order   []domain.ChatMessageID
}

func newChatBroker() *chatBroker {
	return &chatBroker{waiters: map[domain.ChatMessageID]chan domain.ChatMessage{}, stash: map[domain.ChatMessageID]domain.ChatMessage{}}
}

func (b *chatBroker) NotifyChat(_ context.Context, r ports.ChatReply) error {
	if r.Route.Source != domain.SourceConsole || !r.Route.Private {
		return domain.Permanent(domain.KindPermissionDenied, "reply_route_not_private", "chat replies require a private console destination", nil)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if ch, ok := b.waiters[r.Message.ReplyTo]; ok {
		delete(b.waiters, r.Message.ReplyTo)
		ch <- r.Message
		return nil
	}
	if len(b.order) >= maxStashedReplies {
		delete(b.stash, b.order[0])
		b.order = b.order[1:]
	}
	b.stash[r.Message.ReplyTo] = r.Message
	b.order = append(b.order, r.Message.ReplyTo)
	return nil
}

func (b *chatBroker) wait(ctx context.Context, turn domain.ChatMessageID) (domain.ChatMessage, error) {
	b.mu.Lock()
	if m, ok := b.stash[turn]; ok {
		delete(b.stash, turn)
		b.mu.Unlock()
		return m, nil
	}
	ch := make(chan domain.ChatMessage, 1)
	b.waiters[turn] = ch
	b.mu.Unlock()
	select {
	case m := <-ch:
		return m, nil
	case <-ctx.Done():
		b.mu.Lock()
		delete(b.waiters, turn)
		b.mu.Unlock()
		return domain.ChatMessage{}, ctx.Err()
	}
}

// consoleChat adapts the control plane and chat service to the console page.
type consoleChat struct {
	cp      ports.ControlPlane
	chat    chat.Service
	broker  *chatBroker
	timeout time.Duration
}

func (c consoleChat) Reply(ctx context.Context, req console.ChatRequest, emit func(string) error) error {
	sess, ok := console.SessionFrom(ctx)
	if !ok || sess.User.ID != req.UserID {
		return domain.Permanent(domain.KindPermissionDenied, "console_session_missing", "no console session", nil)
	}
	event := req.Source
	// The console sends a per-user constant Key with a fresh EventID; the
	// idempotency key must identify the turn, not the user.
	if event.EventID != "" && !strings.HasSuffix(event.Key, ":"+event.EventID) {
		event.Key += ":" + event.EventID
	}
	msg, err := c.cp.Chat(ctx, ports.ChatInput{
		Inbound: ports.Inbound{Identity: sess.Identity, Binding: ports.Binding{Source: domain.SourceConsole, Key: "console"}, Event: event},
		Route:   domain.ReplyRoute{Source: domain.SourceConsole, Destination: "console", Recipient: sess.Identity, Private: true},
		Text:    req.Text,
	})
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	reply, err := c.broker.wait(wctx, msg.ID)
	if err != nil {
		return err
	}
	if reply.Status == domain.ChatFailed {
		return domain.Permanent(domain.KindUnavailable, "chat_failed", "the manager could not answer", nil)
	}
	return emit(reply.Content)
}

func (c consoleChat) History(ctx context.Context, s console.ChatScope) ([]console.ChatTurn, error) {
	msgs, err := c.chat.History(ctx, chat.HistoryQuery{WorkspaceID: s.WorkspaceID, UserID: s.UserID, Limit: 50})
	if err != nil {
		return nil, err
	}
	out := make([]console.ChatTurn, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, console.ChatTurn{FromUser: m.Role == domain.ChatUser, Text: m.Content, At: m.CreatedAt})
	}
	return out, nil
}

// --- settings ---

// fileSettings stores the instance configuration in the YAML config file.
// Changes take effect on the next restart. Revisions hash the file bytes.
type fileSettings struct {
	path string
	mu   sync.Mutex
}

func (f *fileSettings) Config(context.Context, domain.WorkspaceID) (config.Config, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.load()
}

func (f *fileSettings) load() (config.Config, string, error) {
	cfg, b, err := f.loadRaw()
	return cfg, revision(b), err
}

func (f *fileSettings) loadRaw() (config.Config, []byte, error) {
	if f.path == "" {
		return config.Config{}, nil, domain.Permanent(domain.KindFailedPrecondition, "settings_no_file", "no configuration file is in use", nil)
	}
	b, err := os.ReadFile(f.path)
	if err != nil {
		return config.Config{}, nil, err
	}
	cfg, err := config.Load(f.path)
	if err != nil {
		return config.Config{}, nil, err
	}
	return *cfg, b, nil
}

func (f *fileSettings) Apply(_ context.Context, _ domain.WorkspaceID, cfg config.Config, rev string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	eff, raw, err := f.loadRaw()
	if err != nil {
		return err
	}
	if revision(raw) != rev {
		return domain.ErrConflict
	}
	// Patch only the fields the caller changed into the file's own values, so
	// defaults and environment overrides are never persisted.
	file := map[string]any{}
	if err := yaml.Unmarshal(raw, &file); err != nil {
		return err
	}
	if file == nil {
		file = map[string]any{}
	}
	patchChanged(file, asMap(configMap(reflect.ValueOf(eff))), asMap(configMap(reflect.ValueOf(cfg))))
	b, err := yaml.Marshal(file)
	if err != nil {
		return err
	}
	return writeFileAtomic(f.path, b, 0o600)
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// patchChanged writes into dst every key whose value differs between old and
// next, deleting keys absent from next. Unchanged keys in dst are untouched.
func patchChanged(dst, old, next map[string]any) {
	keys := map[string]bool{}
	for k := range old {
		keys[k] = true
	}
	for k := range next {
		keys[k] = true
	}
	for k := range keys {
		o, n := old[k], next[k]
		if reflect.DeepEqual(o, n) {
			continue
		}
		om, oIsMap := o.(map[string]any)
		nm, nIsMap := n.(map[string]any)
		if oIsMap && nIsMap {
			sub, ok := dst[k].(map[string]any)
			if !ok {
				sub = map[string]any{}
			}
			patchChanged(sub, om, nm)
			if len(sub) == 0 {
				delete(dst, k)
			} else {
				dst[k] = sub
			}
			continue
		}
		if n == nil {
			delete(dst, k)
		} else {
			dst[k] = n
		}
	}
}

func revision(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// configMap converts a config value into koanf-keyed YAML data, omitting
// zero values.
func configMap(v reflect.Value) any {
	if d, ok := v.Interface().(time.Duration); ok {
		return d.String()
	}
	switch v.Kind() {
	case reflect.Struct:
		m := map[string]any{}
		for i := 0; i < v.NumField(); i++ {
			tag := v.Type().Field(i).Tag.Get("koanf")
			if tag == "" || v.Field(i).IsZero() {
				continue
			}
			if x := configMap(v.Field(i)); x != nil {
				m[tag] = x
			}
		}
		if len(m) == 0 {
			return nil
		}
		return m
	case reflect.Slice:
		if v.Len() == 0 {
			return nil
		}
		out := make([]any, v.Len())
		for i := range out {
			out[i] = configMap(v.Index(i))
		}
		return out
	case reflect.Map:
		if v.Len() == 0 {
			return nil
		}
		m := map[string]any{}
		for _, k := range v.MapKeys() {
			m[fmt.Sprint(k.Interface())] = configMap(v.MapIndex(k))
		}
		return m
	}
	return v.Interface()
}

func writeFileAtomic(path string, b []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// fileSecrets writes console-submitted secrets to the file their config
// reference names. Environment-backed references cannot be written.
type fileSecrets struct{ settings *fileSettings }

func (s fileSecrets) ref(name string) (config.SecretRef, error) {
	s.settings.mu.Lock()
	cfg, _, err := s.settings.load()
	s.settings.mu.Unlock()
	if err != nil {
		return config.SecretRef{}, err
	}
	switch name {
	case "database.url":
		return cfg.Database.URL, nil
	case "tailscale.auth_key":
		return cfg.Tailscale.AuthKey, nil
	case "discord.bot_token":
		return cfg.Discord.BotToken, nil
	case "github.private_key":
		return cfg.GitHub.PrivateKey, nil
	}
	return config.SecretRef{}, domain.ErrNotFound
}

func (s fileSecrets) SetSecret(_ context.Context, _ domain.WorkspaceID, name, value string) error {
	ref, err := s.ref(name)
	if err != nil {
		return err
	}
	if ref.File == "" || !filepath.IsAbs(ref.File) {
		return domain.Permanent(domain.KindFailedPrecondition, "secret_not_file_backed", "set an absolute file reference for this secret first", nil)
	}
	if err := os.MkdirAll(filepath.Dir(ref.File), 0o700); err != nil {
		return err
	}
	return writeFileAtomic(ref.File, []byte(value), 0o600)
}

func (s fileSecrets) SecretStatus(_ context.Context, _ domain.WorkspaceID, name string) (console.SecretStatus, error) {
	ref, err := s.ref(name)
	if err != nil {
		return console.SecretStatus{}, err
	}
	switch {
	case ref.File != "":
		st, err := os.Stat(ref.File)
		if errors.Is(err, os.ErrNotExist) {
			return console.SecretStatus{}, nil
		}
		if err != nil {
			return console.SecretStatus{}, err
		}
		return console.SecretStatus{Set: st.Size() > 0}, nil
	case ref.Env != "":
		return console.SecretStatus{Set: os.Getenv(ref.Env) != ""}, nil
	}
	return console.SecretStatus{}, nil
}

// --- provider login terminal ---

// providerLogins maps provider names to their CLI binary and login args.
var providerLogins = map[string]struct {
	bin  string
	args []string
}{
	"claude":   {"claude", []string{"auth", "login"}},
	"codex":    {"codex", []string{"login"}},
	"copilot":  {"copilot", []string{"login"}},
	"gemini":   {"gemini", nil},
	"grok":     {"grok", []string{"login"}},
	"muse":     {"muse", []string{"login"}},
	"opencode": {"opencode", []string{"auth", "login"}},
}

// logins exposes one "default" account per enabled provider. Homes live at
// <homeRoot>/<provider>/default.
type logins struct {
	enabled  []string
	homeRoot string
	lookPath func(string) (string, error)
}

func providerHome(root, provider string) string { return filepath.Join(root, provider, "default") }

func (l logins) LoginAccounts(context.Context, domain.WorkspaceID) ([]console.LoginAccount, error) {
	var out []console.LoginAccount
	for _, p := range l.enabled {
		if _, ok := providerLogins[p]; ok {
			out = append(out, console.LoginAccount{ID: p, Provider: p, Label: p + " (default account)"})
		}
	}
	return out, nil
}

func (l logins) LoginCommand(_ context.Context, _ domain.WorkspaceID, id string) (console.LoginCommand, error) {
	spec, ok := providerLogins[id]
	if !ok || !slices.Contains(l.enabled, id) {
		return console.LoginCommand{}, domain.ErrNotFound
	}
	exe, err := l.lookPath(spec.bin)
	if err != nil {
		return console.LoginCommand{}, domain.Permanent(domain.KindFailedPrecondition, "provider_cli_missing", "provider CLI is not installed", err)
	}
	return console.LoginCommand{Executable: exe, Args: slices.Clone(spec.args), Home: providerHome(l.homeRoot, id), Provider: id}, nil
}
