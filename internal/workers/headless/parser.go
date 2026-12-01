package headless

import (
	"bytes"
	"encoding/json"
	"fmt"
	"time"

	"github.com/muniperez/munibot/internal/workers"
)

// Item is one normalized record parsed from an output line. Event and Finish
// are optional. The adapter owns session_started, session_resumed and
// session_finished events and fills the envelope (session ID, sequence and
// timestamp), so parsers only set Kind and the matching payload.
type Item struct {
	// SessionID is the CLI's native session identifier, when the line has one.
	// The first reported ID becomes the worker session ID (and the resume key).
	SessionID string
	Event     workers.Event
	// Finish marks the terminal outcome reported in-band by the CLI.
	Finish *workers.SessionResult
}

// Parser translates output lines. Implementations are used by one session and
// may keep state. A returned *workers.Error terminates the session with that
// error; any other error is reported as an output protocol violation. Blank
// lines never reach the parser.
type Parser interface {
	Parse(line []byte) ([]Item, error)
}

// ParserFunc adapts a function to Parser.
type ParserFunc func(line []byte) ([]Item, error)

func (f ParserFunc) Parse(line []byte) ([]Item, error) { return f(line) }

// NewJSONLParser returns a Parser for JSON-lines output. Each line must be a
// JSON object; anything else is a protocol violation. mapper converts the
// decoded object into items.
func NewJSONLParser(mapper func(json.RawMessage) ([]Item, error)) Parser {
	return ParserFunc(func(line []byte) ([]Item, error) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] != '{' || !json.Valid(line) {
			return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: "output line is not a JSON object"}
		}
		return mapper(json.RawMessage(line))
	})
}

type neutralLine struct {
	Type              string     `json:"type"`
	SessionID         string     `json:"session_id"`
	ID                string     `json:"id"`
	EventID           string     `json:"event_id"`
	Text              string     `json:"text"`
	Name              string     `json:"name"`
	Summary           string     `json:"summary"`
	Operation         string     `json:"operation"`
	Resource          string     `json:"resource"`
	Required          bool       `json:"required"`
	ExpiresAt         *time.Time `json:"expires_at"`
	Input             *int64     `json:"input"`
	Output            *int64     `json:"output"`
	Unit              string     `json:"unit"`
	Cost              *string    `json:"cost"`
	Currency          string     `json:"currency"`
	Remaining         *int64     `json:"remaining"`
	Max               *int64     `json:"max"`
	ResetAt           *time.Time `json:"reset_at"`
	RetryAfterSeconds *float64   `json:"retry_after_seconds"`
	Message           string     `json:"message"`
	Code              string     `json:"code"`
	Outcome           string     `json:"outcome"`
	Error             *struct {
		Kind      string `json:"kind"`
		Retryable bool   `json:"retryable"`
		Code      string `json:"code"`
	} `json:"error"`
}

var knownErrorKinds = map[workers.ErrorKind]bool{
	workers.ErrProviderUnavailable: true, workers.ErrTransportUnavailable: true,
	workers.ErrAuthenticationRequired: true, workers.ErrAuthenticationRejected: true,
	workers.ErrConfigurationInvalid: true, workers.ErrCapabilityUnsupported: true,
	workers.ErrPermissionDenied: true, workers.ErrQuotaExhausted: true,
	workers.ErrRateLimited: true, workers.ErrNetworkFailure: true,
	workers.ErrStartupTimeout: true, workers.ErrSessionFailed: true,
	workers.ErrResumeUnsupported: true, workers.ErrResumeExpired: true,
	workers.ErrCancelled: true, workers.ErrOutputProtocolInvalid: true,
}

// NeutralMapper maps the adapter's documented neutral JSON-lines schema. Each
// object has a "type": session, message, progress, tool, permission, usage,
// quota, rate_limit, diagnostic or result. Unknown types are ignored so CLIs
// can add record types. Provider adapters with their own wire format supply a
// different mapper (or Parser) instead.
func NeutralMapper(raw json.RawMessage) ([]Item, error) {
	var l neutralLine
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: "output line has invalid fields", Cause: err}
	}
	ev := workers.Event{ProviderEventID: l.EventID, Text: l.Text}
	switch l.Type {
	case "session":
		return []Item{{SessionID: l.SessionID}}, nil
	case "message":
		ev.Kind = workers.EventAssistantMessage
	case "progress":
		ev.Kind = workers.EventProgress
	case "tool":
		ev.Kind, ev.Tool = workers.EventToolActivity, &workers.ToolActivity{Name: l.Name, Summary: l.Summary}
	case "permission":
		ev.Kind = workers.EventPermissionRequested
		p := &workers.PermissionRequest{ID: l.ID, Operation: l.Operation, Resource: l.Resource, Required: l.Required}
		if l.ExpiresAt != nil {
			p.ExpiresAt = *l.ExpiresAt
		}
		ev.Permission = p
	case "usage":
		ev.Kind = workers.EventUsage
		ev.Usage = &workers.Usage{Input: l.Input, Output: l.Output, Unit: l.Unit, Cost: l.Cost, Currency: l.Currency, Source: workers.SourceProvider}
	case "quota":
		ev.Kind = workers.EventQuota
		ev.Limit = &workers.Limit{Remaining: l.Remaining, Maximum: l.Max, Unit: l.Unit, ResetAt: l.ResetAt, Source: workers.SourceProvider}
	case "rate_limit":
		ev.Kind = workers.EventRateLimited
		limit := &workers.Limit{Remaining: l.Remaining, Maximum: l.Max, Unit: l.Unit, ResetAt: l.ResetAt, Source: workers.SourceProvider}
		if l.RetryAfterSeconds != nil {
			d := time.Duration(*l.RetryAfterSeconds * float64(time.Second))
			limit.RetryAfter = &d
		}
		ev.Limit = limit
	case "diagnostic":
		ev.Kind, ev.Diagnostic = workers.EventDiagnostic, &workers.Diagnostic{Message: l.Message, ProviderCode: l.Code}
	case "result":
		res := &workers.SessionResult{Outcome: workers.Outcome(l.Outcome)}
		switch res.Outcome {
		case workers.OutcomeSuccess, workers.OutcomeIncomplete, workers.OutcomeFailed:
		default:
			return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: fmt.Sprintf("unrecognized result outcome %q", truncate(l.Outcome, 32))}
		}
		if l.Error != nil {
			kind := workers.ErrorKind(l.Error.Kind)
			if !knownErrorKinds[kind] {
				kind = workers.ErrSessionFailed
			}
			res.Error = &workers.Error{Kind: kind, Retryable: l.Error.Retryable, ProviderCode: l.Error.Code, Diagnostic: kindDiagnostics[kind]}
			if res.Outcome == workers.OutcomeSuccess {
				res.Outcome = workers.OutcomeFailed
			}
		}
		return []Item{{SessionID: l.SessionID, Finish: res}}, nil
	default:
		return nil, nil
	}
	return []Item{{SessionID: l.SessionID, Event: ev}}, nil
}
