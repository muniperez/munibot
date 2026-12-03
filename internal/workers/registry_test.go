package workers_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/fake"
)

func TestSelect(t *testing.T) {
	const native = workers.ProviderCodex
	const mode workers.Transport = "json"
	for _, tt := range []struct {
		name    string
		change  func(*workers.SelectionRequest, *workers.Capabilities, *workers.Capabilities)
		want    workers.Transport
		wantErr workers.ErrorKind
	}{
		{name: "prefers verified ACP", want: workers.ACP},
		{
			name: "unverified version uses configured headless", want: mode,
			change: func(_ *workers.SelectionRequest, acp, _ *workers.Capabilities) {
				acp.Runtime.CLIVersion = "unverified"
			},
		},
		{
			name: "never auto selects a headless registration", wantErr: workers.ErrTransportUnavailable,
			change: func(r *workers.SelectionRequest, acp, _ *workers.Capabilities) {
				r.Headless = ""
				acp.Transports[workers.ACP] = workers.Unknown
			},
		},
		{
			name: "authentication failure stops selection", wantErr: workers.ErrAuthenticationRequired,
			change: func(_ *workers.SelectionRequest, acp, _ *workers.Capabilities) {
				acp.Authentication = workers.Unsupported
			},
		},
		{
			name: "unknown permission pause fails closed", wantErr: workers.ErrCapabilityUnsupported,
			change: func(r *workers.SelectionRequest, acp, _ *workers.Capabilities) {
				r.Policy.RequirePermissionMediation = true
				delete(acp.Features, workers.FeaturePermissionPause)
			},
		},
		{
			name: "headless must also enforce permission policy", wantErr: workers.ErrCapabilityUnsupported,
			change: func(r *workers.SelectionRequest, acp, headless *workers.Capabilities) {
				r.Policy.RequirePermissionMediation = true
				acp.Transports[workers.ACP] = workers.Unsupported
				headless.Features[workers.FeaturePermissionRequests] = workers.Unsupported
			},
		},
		{
			name: "account must match", wantErr: workers.ErrProviderUnavailable,
			change: func(r *workers.SelectionRequest, _, _ *workers.Capabilities) {
				r.CredentialRef = "different-account"
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			acp, headless := fake.DefaultCapabilities(workers.ACP), fake.DefaultCapabilities(mode)
			acp.Models[0].Aliases, headless.Models[0].Aliases = []string{"alias"}, []string{"alias"}
			req := workers.SelectionRequest{Provider: native, Headless: mode, Model: "alias"}
			if tt.change != nil {
				tt.change(&req, &acp, &headless)
			}
			r, err := workers.NewRegistry(
				workers.Registration{Transport: workers.ACP, Worker: fake.New(fake.Options{Provider: native, Transport: workers.ACP, Capabilities: &acp})},
				workers.Registration{Transport: mode, Worker: fake.New(fake.Options{Provider: native, Transport: mode, Capabilities: &headless})},
			)
			if err != nil {
				t.Fatal(err)
			}
			got, err := r.Select(t.Context(), req)
			if tt.wantErr != "" {
				if !errors.Is(err, tt.wantErr) || got.Worker != nil {
					t.Fatalf("want %v without worker, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil || got.Provider != native || got.Transport != tt.want || got.Model != "test-model" || got.RequestedModel != "alias" || got.Reason == "" {
				t.Fatalf("unexpected selection: %+v, %v", got, err)
			}
		})
	}
}

func TestOpenCodeRequiresExplicitUncoveredModel(t *testing.T) {
	const mode = fake.Headless
	openCode := fake.New(fake.Options{Provider: workers.ProviderOpenCode})
	r, err := workers.NewRegistry(workers.Registration{Transport: mode, Worker: openCode})
	if err != nil {
		t.Fatal(err)
	}
	req := workers.SelectionRequest{Headless: mode, Model: "test-model"}
	if _, err := r.Select(t.Context(), req); !errors.Is(err, workers.ErrConfigurationInvalid) {
		t.Fatalf("unconfigured OpenCode route: %v", err)
	}
	req.UncoveredModels = map[string]bool{req.Model: true}
	req.Provider = workers.ProviderCodex
	if got, err := r.Select(t.Context(), req); !errors.Is(err, workers.ErrProviderUnavailable) || got.Worker != nil {
		t.Fatalf("missing native CLI selected a substitute: %+v, %v", got, err)
	}
	req.Provider = ""
	if got, err := r.Select(t.Context(), req); err != nil || got.Worker != openCode || !strings.Contains(got.Reason, "uncovered") {
		t.Fatalf("explicit uncovered model: %+v, %v", got, err)
	}
}

func TestErrorKeepsUnsafeCauseOutOfOutput(t *testing.T) {
	cause := errors.New("synthetic secret")
	err := fmt.Errorf("start worker: %w", &workers.Error{
		Kind: workers.ErrAuthenticationRequired, Diagnostic: "sign in first", Cause: cause,
	})
	var typed *workers.Error
	if !errors.As(err, &typed) || !errors.Is(err, workers.ErrAuthenticationRequired) || !errors.Is(err, cause) {
		t.Fatal("typed error and cause should survive wrapping")
	}
	wire, marshalErr := json.Marshal(typed)
	if marshalErr != nil || strings.Contains(string(wire), cause.Error()) || strings.Contains(err.Error(), cause.Error()) {
		t.Fatal("worker diagnostic exposed its underlying cause")
	}
}
