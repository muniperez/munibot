package discord

import (
	"strings"
	"testing"

	"github.com/muniperez/munibot/internal/domain"
)

func TestGateButtonIDRoundTripsAndStaysWithinDiscordLimit(t *testing.T) {
	id, err := FormatGateButtonID(GateID(testJob, domain.GatePublish), 12, domain.GateReject)
	if err != nil {
		t.Fatal(err)
	}
	if len(id) > maxCustomIDLen {
		t.Fatalf("custom ID is %d characters", len(id))
	}
	got, err := ParseGateButtonID(id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GateID != GateID(testJob, domain.GatePublish) || got.Revision != 12 || got.Decision != domain.GateReject {
		t.Fatalf("round trip lost fields: %+v", got)
	}
}

func TestGateButtonIDRejectsForeignAndTamperedInput(t *testing.T) {
	valid, err := FormatGateButtonID(testGateID, 1, domain.GateApprove)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"",
		"other:gate:v1:x:1:approve",
		strings.Replace(valid, ":1:approve", ":0:approve", 1),
		strings.Replace(valid, ":approve", ":delete", 1),
		valid + ":extra",
	} {
		if _, err := ParseGateButtonID(bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	if _, err := FormatGateButtonID("bad:id", 1, domain.GateApprove); err == nil {
		t.Fatal("formatted a gate ID containing ':'")
	}
	if _, err := FormatGateButtonID(strings.Repeat("g", 90), 1, domain.GateApprove); err == nil {
		t.Fatal("formatted an ID over 100 characters")
	}
}
