package headless_test

import (
	"errors"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/headless"
)

func parse(t *testing.T, line string) ([]headless.Item, error) {
	t.Helper()
	return headless.NewJSONLParser(headless.NeutralMapper).Parse([]byte(line))
}

func TestNeutralParserPreservesAbsentVersusZero(t *testing.T) {
	items, err := parse(t, `{"type":"usage","input":0,"unit":"tokens"}`)
	if err != nil || len(items) != 1 {
		t.Fatalf("%v %v", items, err)
	}
	u := items[0].Event.Usage
	if u.Input == nil || *u.Input != 0 || u.Output != nil || u.Source != workers.SourceProvider {
		t.Fatalf("usage: %+v", u)
	}
}

func TestNeutralParserResultErrors(t *testing.T) {
	items, err := parse(t, `{"type":"result","outcome":"success","error":{"kind":"quota_exhausted"}}`)
	if err != nil {
		t.Fatal(err)
	}
	r := items[0].Finish
	if r.Outcome != workers.OutcomeFailed || !errors.Is(r.Error, workers.ErrQuotaExhausted) {
		t.Fatalf("%+v", r)
	}
	items, _ = parse(t, `{"type":"result","outcome":"failed","error":{"kind":"made_up"}}`)
	if !errors.Is(items[0].Finish.Error, workers.ErrSessionFailed) {
		t.Fatal("unknown kinds must not be trusted")
	}
}

func TestNeutralParserRejectsBadLines(t *testing.T) {
	for _, line := range []string{`not json`, `[1]`, `{"type":"result","outcome":"bogus"}`, `{"type":"usage","input":"x"}`} {
		if _, err := parse(t, line); !errors.Is(err, workers.ErrOutputProtocolInvalid) {
			t.Errorf("%q: %v", line, err)
		}
	}
	if items, err := parse(t, `{"type":"unheard_of"}`); err != nil || len(items) != 0 {
		t.Fatalf("unknown types are ignored: %v %v", items, err)
	}
}

func TestClassifyText(t *testing.T) {
	cases := map[string]workers.ErrorKind{
		"Usage limit reached":      workers.ErrQuotaExhausted,
		"HTTP 429 Too Many":        workers.ErrRateLimited,
		"You are not logged in":    workers.ErrAuthenticationRequired,
		"connection reset by peer": workers.ErrNetworkFailure,
	}
	for text, kind := range cases {
		e := headless.ClassifyText(headless.DefaultRules, text)
		if e == nil || e.Kind != kind {
			t.Errorf("%q: %+v", text, e)
		}
	}
	if headless.ClassifyText(headless.DefaultRules, "boom") != nil {
		t.Fatal("unexpected match")
	}
}
