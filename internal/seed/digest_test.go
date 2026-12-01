package seed

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func fixturePlan() *Plan {
	return &Plan{
		SchemaVersion: SchemaVersion,
		RunID:         "seed-fixture",
		CreatedAt:     time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		Inputs: Inputs{
			InstanceID: "inst-1",
			Provider:   ProviderTarget{Name: "hetzner", Project: "demo", Region: "fsn1"},
			Settings:   map[string]string{"server_type": "cx22", "image": "ubuntu-24.04", "release": "v0.1.0"},
			Access:     Access{Mode: AccessTailscale, NodeName: "munibot", Hostname: "munibot.example.ts.net"},
			Owner:      Owner{Method: "tailscale_whois", Identity: "owner@example.com"},
			Secrets: []SecretRef{
				{Purpose: "hetzner_token", Source: "env", Ref: "MUNIBOT_EXAMPLE_TOKEN"},
				{Purpose: "tailscale_auth", Source: "prompt"},
			},
		},
		Stages: []StagePlan{
			{
				Name: "server", Phase: StateProvisioning,
				Resources: []ResourcePlan{
					{Kind: "server", Name: "munibot", Action: ActionCreate, Desired: map[string]string{"type": "cx22"}},
					{Kind: "firewall", Name: "munibot", Action: ActionCreate, Desired: map[string]string{"inbound": "none"}},
				},
				Exposures: []Exposure{
					{Direction: "inbound", Protocol: "tcp", Port: "22", Source: "203.0.113.7/32", Reason: "bootstrap", Temporary: true, RemovalCheck: "firewall rule absent"},
					{Direction: "outbound", Protocol: "tcp", Port: "443", Source: "any", Reason: "packages"},
				},
				Checks: []Check{
					{Name: "provider access", Status: CheckPassed, Blocking: true, Detail: "ok"},
					{Name: "quota", Status: CheckUnverifiable, Detail: "no API"},
				},
				Warnings: []string{"w"},
			},
			{Name: "verify", Phase: StateVerifying},
		},
	}
}

func mustDigest(t *testing.T, p *Plan) Digest {
	t.Helper()
	d, err := ComputeDigest(p)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// The golden digest pins canonical format v1. If this changes, the canonical
// rules changed and CanonicalFormat must be bumped.
func TestDigestGolden(t *testing.T) {
	const want = Digest("sha256:b7476ecafe05591877ec155312cd759ab47c550c9df54ef0d1b593474273b875")
	if got := mustDigest(t, fixturePlan()); got != want {
		t.Fatalf("digest = %s, want %s", got, want)
	}
}

func TestDigestIgnoresOrderingAndInformationalFields(t *testing.T) {
	base := mustDigest(t, fixturePlan())
	p := fixturePlan()
	r := p.Stages[0].Resources
	r[0], r[1] = r[1], r[0]
	x := p.Stages[0].Exposures
	x[0], x[1] = x[1], x[0]
	s := p.Inputs.Secrets
	s[0], s[1] = s[1], s[0]
	p.CreatedAt = p.CreatedAt.Add(time.Hour)
	p.Stages[0].Warnings = []string{"different"}
	p.Stages[0].Summary = "reworded"
	p.Stages[0].Resources[0].Observed = map[string]string{"status": "running"}
	p.Stages[0].Checks[0].Detail = "reworded diagnostic"
	p.Stages[0].Checks = append(p.Stages[0].Checks, Check{Name: "api", Status: CheckPassed})
	c := p.Stages[0].Checks
	c[0], c[2] = c[2], c[0]
	p.Stages[0].EstimatedCost = "€5"
	if got := mustDigest(t, p); got != base {
		t.Fatalf("digest changed for non-effect edit: %s != %s", got, base)
	}
}

func TestDigestChangesOnEffectBearingFields(t *testing.T) {
	base := mustDigest(t, fixturePlan())
	cases := map[string]func(p *Plan){
		"run":         func(p *Plan) { p.RunID = "seed-other" },
		"instance":    func(p *Plan) { p.Inputs.InstanceID = "inst-2" },
		"region":      func(p *Plan) { p.Inputs.Provider.Region = "nbg1" },
		"setting":     func(p *Plan) { p.Inputs.Settings["release"] = "v0.2.0" },
		"access":      func(p *Plan) { p.Inputs.Access.Mode = AccessPublic },
		"owner":       func(p *Plan) { p.Inputs.Owner.Identity = "other@example.com" },
		"secret ref":  func(p *Plan) { p.Inputs.Secrets[0].Ref = "OTHER" },
		"action":      func(p *Plan) { p.Stages[0].Resources[0].Action = ActionReuse },
		"external id": func(p *Plan) { p.Stages[0].Resources[0].ExternalID = "42" },
		"desired":     func(p *Plan) { p.Stages[0].Resources[0].Desired["type"] = "cx32" },
		"exposure":    func(p *Plan) { p.Stages[0].Exposures[0].Port = "2222" },
		"new exposure": func(p *Plan) {
			p.Stages[1].Exposures = []Exposure{{Direction: "inbound", Protocol: "tcp", Port: "443", Source: "any"}}
		},
		"remove blocking check":    func(p *Plan) { p.Stages[0].Checks = p.Stages[0].Checks[1:] },
		"downgrade blocking check": func(p *Plan) { p.Stages[0].Checks[0].Blocking = false },
		"blocking check status":    func(p *Plan) { p.Stages[0].Checks[0].Status = CheckUnverifiable },
		"stage order":              func(p *Plan) { p.Stages[0], p.Stages[1] = p.Stages[1], p.Stages[0] },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := fixturePlan()
			mutate(p)
			if mustDigest(t, p) == base {
				t.Fatal("digest did not change")
			}
			if len(Diff(fixturePlan(), p)) == 0 {
				t.Fatal("diff reported no change")
			}
		})
	}
}

func TestDiffNamesField(t *testing.T) {
	p := fixturePlan()
	p.Stages[0].Resources[0].Action = ActionReuse
	p.Stages[0].Resources[0].ExternalID = "42"
	got := Diff(fixturePlan(), p)
	if len(got) != 2 || got[0].Field != "stages[server].resources[server/munibot].action" || got[0].New != ActionReuse {
		t.Fatalf("diff = %+v", got)
	}
}

func TestParseDigest(t *testing.T) {
	good := string(mustDigest(t, fixturePlan()))
	if _, err := ParseDigest(good); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseDigest(""); !errors.Is(err, ErrMissingDigest) {
		t.Fatalf("empty: %v", err)
	}
	for _, bad := range []string{
		strings.TrimPrefix(good, "sha256:"),
		strings.ToUpper(good),
		good[:len(good)-1],
		good + "0",
		" " + good,
		"md5:" + strings.TrimPrefix(good, "sha256:"),
		"sha256:" + strings.Repeat("g", 64),
	} {
		if _, err := ParseDigest(bad); !errors.Is(err, ErrMalformedDigest) {
			t.Errorf("ParseDigest(%q) = %v", bad, err)
		}
	}
}
