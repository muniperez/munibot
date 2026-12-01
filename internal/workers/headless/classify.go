package headless

import (
	"regexp"

	"github.com/muniperez/munibot/internal/workers"
)

// Rule maps text matching Pattern to a typed error kind.
type Rule struct {
	Pattern   *regexp.Regexp
	Kind      workers.ErrorKind
	Retryable bool
}

// DefaultRules classify common CLI failure text. Provider adapters should
// prepend their own more specific rules. Quota is checked before rate limits.
var DefaultRules = []Rule{
	{regexp.MustCompile(`(?i)quota|usage limit|out of credits|insufficient credits|billing`), workers.ErrQuotaExhausted, false},
	{regexp.MustCompile(`(?i)rate.?limit|too many requests|\b429\b`), workers.ErrRateLimited, true},
	{regexp.MustCompile(`(?i)not logged in|login required|please (log ?in|sign ?in)|authentication required`), workers.ErrAuthenticationRequired, false},
	{regexp.MustCompile(`(?i)unauthorized|invalid (api )?(key|token|credentials)|forbidden|\b401\b`), workers.ErrAuthenticationRejected, false},
	{regexp.MustCompile(`(?i)session not found|unknown session|no such session|cannot resume`), workers.ErrResumeExpired, false},
	{regexp.MustCompile(`(?i)network|connection (refused|reset)|timed? ?out|dns|unreachable`), workers.ErrNetworkFailure, true},
}

var kindDiagnostics = map[workers.ErrorKind]string{
	workers.ErrQuotaExhausted:         "provider reported quota exhausted",
	workers.ErrRateLimited:            "provider reported rate limiting",
	workers.ErrAuthenticationRequired: "CLI account is not authenticated",
	workers.ErrAuthenticationRejected: "CLI account was rejected",
	workers.ErrResumeExpired:          "session could not be restored",
	workers.ErrNetworkFailure:         "network failure",
}

// ClassifyText returns a typed error for the first matching rule, or nil. The
// diagnostic is fixed per kind and never includes the matched text.
func ClassifyText(rules []Rule, text string) *workers.Error {
	for _, r := range rules {
		if r.Pattern.MatchString(text) {
			return &workers.Error{Kind: r.Kind, Retryable: r.Retryable, Diagnostic: kindDiagnostics[r.Kind]}
		}
	}
	return nil
}

// DefaultClassify classifies a process exit using DefaultRules and falls back
// to a non-retryable session failure.
func DefaultClassify(info ExitInfo) *workers.Error {
	if e := ClassifyText(DefaultRules, info.Stderr); e != nil {
		e.Cause = info.Err
		return e
	}
	return &workers.Error{Kind: workers.ErrSessionFailed, Diagnostic: "CLI exited unsuccessfully", Cause: info.Err}
}
