package headless

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/muniperez/munibot/internal/workers"
)

var costPattern = regexp.MustCompile(`^[0-9]{1,18}(\.[0-9]{1,18})?$`)

const (
	maxTextBytes    = 16 << 10
	maxShortBytes   = 512
	maxProviderCode = 128
)

// tokenPattern is a last line of defense against credential-shaped text in
// provider output. Callers must still redact before persistence.
var tokenPattern = regexp.MustCompile(`(?i)(bearer\s+[a-z0-9._~+/=-]{8,}|\bsk-[a-z0-9_-]{8,}|\bgh[pousr]_[a-z0-9]{16,}|\b(?:api[_-]?key|token|secret|password)\s*[=:]\s*\S+)`)

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	s = s[:max]
	for !utf8.ValidString(s) && len(s) > 0 {
		s = s[:len(s)-1]
	}
	return s
}

func (w *Worker) clean(text string, max int) string {
	text = strings.ToValidUTF8(text, "\uFFFD")
	text = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, text)
	text = tokenPattern.ReplaceAllString(text, "[redacted]")
	if w.spec.Redact != nil {
		text = w.spec.Redact(text)
	}
	return truncate(text, max)
}

// normalize validates and sanitizes a parsed event. It never mutates the
// parser's pointers in place.
func (s *session) normalize(ev workers.Event) (workers.Event, *workers.Error) {
	bad := func(msg string) (workers.Event, *workers.Error) {
		return ev, s.worker.fail(workers.ErrOutputProtocolInvalid, msg, nil)
	}
	ev.ProviderEventID = s.worker.clean(ev.ProviderEventID, maxShortBytes)
	ev.Text = s.worker.clean(ev.Text, maxTextBytes)
	switch ev.Kind {
	case workers.EventAssistantMessage, workers.EventProgress, workers.EventHeartbeat:
	case workers.EventToolActivity:
		if ev.Tool == nil {
			return bad("tool activity without payload")
		}
		t := *ev.Tool
		t.Name, t.Summary = s.worker.clean(t.Name, maxShortBytes), s.worker.clean(t.Summary, maxTextBytes)
		ev.Tool = &t
	case workers.EventPermissionRequested:
		if ev.Permission == nil || ev.Permission.ID == "" {
			return bad("permission request without a stable ID")
		}
		p := *ev.Permission
		p.ID, p.Operation, p.Resource = truncate(p.ID, maxShortBytes), s.worker.clean(p.Operation, maxShortBytes), s.worker.clean(p.Resource, maxShortBytes)
		ev.Permission = &p
	case workers.EventUsage:
		if ev.Usage == nil {
			return bad("usage without payload")
		}
		u := *ev.Usage
		if u.Cost != nil && !costPattern.MatchString(*u.Cost) {
			return bad("usage cost is not an exact decimal")
		}
		u.Unit, u.Currency = s.worker.clean(u.Unit, maxShortBytes), s.worker.clean(u.Currency, maxShortBytes)
		ev.Usage = &u
	case workers.EventQuota, workers.EventRateLimited:
		if ev.Limit == nil {
			return bad("limit signal without payload")
		}
		l := *ev.Limit
		l.Unit, l.Confidence = s.worker.clean(l.Unit, maxShortBytes), s.worker.clean(l.Confidence, maxShortBytes)
		ev.Limit = &l
	case workers.EventDiagnostic:
		if ev.Diagnostic == nil {
			return bad("diagnostic without payload")
		}
		d := *ev.Diagnostic
		d.Message, d.ProviderCode = s.worker.clean(d.Message, maxTextBytes), s.worker.clean(d.ProviderCode, maxProviderCode)
		ev.Diagnostic = &d
	default:
		return bad("unsupported event kind from parser")
	}
	return ev, nil
}

// sanitizeError copies e with provider-influenced text scrubbed and the kind
// restricted to the known set. Every error leaving the adapter passes here.
func (w *Worker) sanitizeError(e *workers.Error) *workers.Error {
	cp := *e
	if !knownErrorKinds[cp.Kind] && cp.Kind != workers.ErrInternalAdapter {
		cp.Kind = workers.ErrSessionFailed
	}
	cp.ProviderCode = w.clean(cp.ProviderCode, maxProviderCode)
	cp.Diagnostic = w.clean(cp.Diagnostic, maxShortBytes)
	return w.stamp(&cp)
}

// outbound sanitizes any error returned to callers of the Worker.
func (w *Worker) outbound(err error) error {
	if err == nil {
		return nil
	}
	return w.sanitizeError(w.asError(err, workers.ErrInternalAdapter, "adapter error"))
}

func (s *session) sanitizeResult(r *workers.SessionResult) *workers.SessionResult {
	cp := *r
	if cp.Error != nil {
		cp.Error = s.worker.sanitizeError(cp.Error)
	}
	return &cp
}

func encodedSize(ev workers.Event) int {
	b, err := json.Marshal(ev)
	if err != nil {
		return workers.MaxEventBytes + 1
	}
	return len(b)
}
