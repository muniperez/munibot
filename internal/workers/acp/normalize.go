package acp

import (
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/muniperez/munibot/internal/workers"
)

const maxTrackedTools = 1024

// handleUpdate normalizes one ACP session/update into contract events. Raw
// tool input/output, metadata and non-text content are never copied.
func (s *session) handleUpdate(u acpsdk.SessionUpdate) {
	switch {
	case u.AgentMessageChunk != nil:
		if t := u.AgentMessageChunk.Content.Text; t != nil {
			s.emitText(workers.EventAssistantMessage, t.Text)
		}
	case u.AgentThoughtChunk != nil:
		if t := u.AgentThoughtChunk.Content.Text; t != nil {
			s.emitText(workers.EventProgress, t.Text)
		}
	case u.ToolCall != nil:
		tc := u.ToolCall
		name := string(tc.Kind)
		if tc.Name != nil && *tc.Name != "" {
			name = *tc.Name
		}
		s.emitTool(tc.ToolCallId, name, tc.Title, string(tc.Status))
	case u.ToolCallUpdate != nil:
		tc := u.ToolCallUpdate
		status, ok := tc.Status.Value()
		if !ok {
			return
		}
		title, _ := tc.Title.Value()
		s.emitTool(tc.ToolCallId, "", title, string(status))
	case u.Plan != nil:
		done := 0
		for _, e := range u.Plan.Entries {
			if e.Status == acpsdk.PlanEntryStatusCompleted {
				done++
			}
		}
		s.emit(workers.Event{Kind: workers.EventProgress, Text: fmt.Sprintf("plan updated: %d of %d entries completed", done, len(u.Plan.Entries))})
	case u.UsageUpdate != nil:
		// Context-window occupancy is not consumption; only an explicitly
		// reported cost is normalized.
		if c := u.UsageUpdate.Cost; c != nil && identifier(c.Currency) != "" {
			amount := strconv.FormatFloat(c.Amount, 'f', -1, 64)
			s.emit(workers.Event{Kind: workers.EventUsage, Usage: &workers.Usage{
				Cost: &amount, Currency: c.Currency, Source: workers.SourceProvider,
			}})
		}
	}
}

// toolCall is what the adapter remembers about a native tool call. Native
// tool call IDs are untrusted provider output and are exposed only as a
// per-session alias.
type toolCall struct {
	name  string
	alias string
}

func (s *session) trackTool(id acpsdk.ToolCallId, name string) (string, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tools[id]
	if !ok {
		if len(s.tools) >= maxTrackedTools {
			if name == "" {
				name = "tool"
			}
			return name, ""
		}
		t = &toolCall{name: "tool", alias: "tool-" + strconv.Itoa(len(s.tools)+1)}
		s.tools[id] = t
	}
	if name != "" {
		t.name = name
	}
	return t.name, t.alias
}

func (s *session) emitTool(id acpsdk.ToolCallId, name, title, status string) {
	name, alias := s.trackTool(id, name)
	summary := s.text(title)
	if status = identifier(status); status != "" {
		summary = strings.TrimSpace(summary + " (" + status + ")")
	}
	s.emit(workers.Event{
		Kind: workers.EventToolActivity, ProviderEventID: alias,
		Tool: &workers.ToolActivity{Name: s.text(name), Summary: summary},
	})
}

func (s *session) emitText(kind workers.EventKind, text string) {
	if text = s.text(text); text != "" {
		s.emit(workers.Event{Kind: kind, Text: text})
	}
}

// text sanitizes untrusted provider text: valid UTF-8, no control characters
// other than newline and tab, optional operator redaction, bounded size.
func (s *session) text(t string) string {
	t = strings.ToValidUTF8(t, "\uFFFD")
	t = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, t)
	if s.w.cfg.Redact != nil {
		t = s.w.cfg.Redact(t)
	}
	if max := s.w.cfg.MaxTextBytes; len(t) > max {
		t = t[:max]
		for !utf8.ValidString(t) {
			t = t[:len(t)-1]
		}
	}
	return t
}
