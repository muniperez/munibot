package claude

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

// record covers the documented stream-json message types: system (init,
// api_retry), assistant, user, rate_limit_event and result. Unknown types and
// fields are ignored so new CLI releases do not break a session.
type record struct {
	Type            string         `json:"type"`
	Subtype         string         `json:"subtype"`
	SessionID       string         `json:"session_id"`
	UUID            string         `json:"uuid"`
	ParentToolUseID *string        `json:"parent_tool_use_id"`
	Message         *assistantBody `json:"message"`
	IsError         bool           `json:"is_error"`
	Result          string         `json:"result"`
	APIErrorStatus  *int           `json:"api_error_status"`
	TotalCostUSD    *float64       `json:"total_cost_usd"`
	Usage           *tokenUsage    `json:"usage"`
	Error           string         `json:"error"`
	Errors          []string       `json:"errors"`
	RetryDelayMS    *int64         `json:"retry_delay_ms"`
	RateLimit       *rateLimitInfo `json:"rate_limit_info"`
}

type assistantBody struct {
	Content []contentBlock `json:"content"`
}

type contentBlock struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Name string `json:"name"`
}

type tokenUsage struct {
	InputTokens  *int64 `json:"input_tokens"`
	OutputTokens *int64 `json:"output_tokens"`
}

type rateLimitInfo struct {
	Status    string `json:"status"`
	ResetsAt  *int64 `json:"resetsAt"`
	ErrorCode string `json:"errorCode"`
}

func newParser() headless.Parser { return headless.NewJSONLParser(mapRecord) }

func mapRecord(raw json.RawMessage) ([]headless.Item, error) {
	var r record
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Diagnostic: "stream-json record has invalid fields", Cause: err}
	}
	item := func(ev workers.Event) []headless.Item {
		ev.ProviderEventID = r.UUID
		return []headless.Item{{SessionID: r.SessionID, Event: ev}}
	}
	switch r.Type {
	case "system":
		switch r.Subtype {
		case "init":
			return []headless.Item{{SessionID: r.SessionID}}, nil
		case "api_retry":
			if r.Error == "rate_limit" {
				limit := &workers.Limit{Source: workers.SourceProvider}
				if r.RetryDelayMS != nil {
					d := time.Duration(*r.RetryDelayMS) * time.Millisecond
					limit.RetryAfter = &d
				}
				return item(workers.Event{Kind: workers.EventRateLimited, Limit: limit}), nil
			}
			return item(workers.Event{Kind: workers.EventDiagnostic, Diagnostic: &workers.Diagnostic{Message: "API request retry", ProviderCode: r.Error}}), nil
		}
	case "assistant":
		if r.Message == nil || r.ParentToolUseID != nil {
			return nil, nil
		}
		var items []headless.Item
		for _, b := range r.Message.Content {
			switch b.Type {
			case "text":
				if b.Text != "" {
					items = append(items, item(workers.Event{Kind: workers.EventAssistantMessage, Text: b.Text})...)
				}
			case "tool_use":
				// Name only: tool inputs may carry file contents or secrets.
				items = append(items, item(workers.Event{Kind: workers.EventToolActivity, Tool: &workers.ToolActivity{Name: b.Name}})...)
			}
		}
		return items, nil
	case "rate_limit_event":
		if r.RateLimit == nil || r.RateLimit.Status != "rejected" {
			return nil, nil
		}
		limit := &workers.Limit{Source: workers.SourceProvider}
		if r.RateLimit.ResetsAt != nil {
			t := time.Unix(*r.RateLimit.ResetsAt, 0).UTC()
			limit.ResetAt = &t
		}
		return item(workers.Event{Kind: workers.EventRateLimited, Limit: limit}), nil
	case "result":
		return mapResult(&r), nil
	}
	return nil, nil
}

func mapResult(r *record) []headless.Item {
	var items []headless.Item
	if r.Usage != nil || r.TotalCostUSD != nil {
		u := &workers.Usage{Unit: "tokens", Source: workers.SourceProvider}
		if r.Usage != nil {
			u.Input, u.Output = r.Usage.InputTokens, r.Usage.OutputTokens
		}
		if r.TotalCostUSD != nil {
			// Claude Code's cost is a client-side estimate, not billing.
			c := strconv.FormatFloat(*r.TotalCostUSD, 'f', -1, 64)
			u.Cost, u.Currency, u.Source = &c, "USD", workers.SourceEstimate
		}
		items = append(items, headless.Item{SessionID: r.SessionID, Event: workers.Event{Kind: workers.EventUsage, Usage: u, ProviderEventID: r.UUID}})
	}
	res := &workers.SessionResult{Outcome: workers.OutcomeSuccess}
	switch {
	case r.Subtype == "error_max_turns" || r.Subtype == "error_max_budget_usd":
		res.Outcome = workers.OutcomeIncomplete
	case r.IsError || r.Subtype != "success":
		res.Outcome = workers.OutcomeFailed
		res.Error = classifyResult(r)
	}
	return append(items, headless.Item{SessionID: r.SessionID, Finish: res})
}

func classifyResult(r *record) *workers.Error {
	e := headless.ClassifyText(headless.DefaultRules, r.Result+"\n"+strings.Join(r.Errors, "\n"))
	if e == nil && r.APIErrorStatus != nil {
		switch *r.APIErrorStatus {
		case 401, 403:
			e = &workers.Error{Kind: workers.ErrAuthenticationRejected, Diagnostic: "CLI account was rejected"}
		case 429:
			e = &workers.Error{Kind: workers.ErrRateLimited, Retryable: true, Diagnostic: "provider reported rate limiting"}
		}
	}
	if e == nil {
		e = &workers.Error{Kind: workers.ErrSessionFailed, Diagnostic: "Claude Code reported a failed run"}
	}
	e.Provider, e.Transport = workers.ProviderClaudeCode, Transport
	if r.Subtype != "" && r.Subtype != "success" {
		e.ProviderCode = r.Subtype
	}
	return e
}

func classify(info headless.ExitInfo) *workers.Error {
	e := headless.DefaultClassify(info)
	e.Provider, e.Transport = workers.ProviderClaudeCode, Transport
	return e
}
