package fake_test

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/muniperez/munibot/internal/workers"
	"github.com/muniperez/munibot/internal/workers/contracttest"
	"github.com/muniperez/munibot/internal/workers/fake"
)

func TestContract(t *testing.T) {
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	contracttest.Run(t, func(_ *testing.T, scenario contracttest.Scenario) contracttest.Fixture {
		options := fake.Options{}
		req := workers.StartRequest{
			Provider: fake.Provider, Transport: fake.Headless, WorkspaceID: "workspace", TaskID: "task",
			AttemptID: "attempt", WorkingDir: dir, Policy: workers.PolicyContext{Role: workers.RoleDelegated},
		}
		permission := workers.PermissionRequest{ID: "request", Operation: "test-operation", Required: true}
		switch scenario {
		case contracttest.MissingCLI, contracttest.WrongVersion:
			options.StartupError = &workers.Error{Kind: workers.ErrProviderUnavailable}
		case contracttest.Unauthenticated:
			options.StartupError = &workers.Error{Kind: workers.ErrAuthenticationRequired}
		case contracttest.InvalidStartup:
			options.StartupError = &workers.Error{Kind: workers.ErrOutputProtocolInvalid, Cause: errors.New(contracttest.SecretMarker)}
		case contracttest.StartupTimeout:
			req.Limits.Deadline = time.Now().Add(-time.Second)
		case contracttest.InvalidOutput:
			options.Script = []workers.Event{{Kind: workers.EventAssistantMessage, Text: strings.Repeat("x", workers.MaxEventBytes)}}
		case contracttest.Permission, contracttest.ExpiredPermission, contracttest.Cancellation, contracttest.SessionDeadline:
			if scenario == contracttest.ExpiredPermission {
				permission.ExpiresAt = time.Now().Add(20 * time.Millisecond)
			}
			if scenario == contracttest.SessionDeadline {
				req.Limits.SessionTimeout = 20 * time.Millisecond
			}
			options.Script = []workers.Event{{Kind: workers.EventPermissionRequested, Permission: &permission}}
		case contracttest.Signals:
			var zero int64
			options.Script = []workers.Event{
				{Kind: workers.EventUsage, Usage: &workers.Usage{Input: &zero, Unit: "tokens", Source: workers.SourceProvider}},
				{Kind: workers.EventQuota, Limit: &workers.Limit{Remaining: &zero, Unit: "requests", Source: workers.SourceProvider}},
				{Kind: workers.EventSessionFinished, Result: &workers.SessionResult{
					Outcome: workers.OutcomeIncomplete, Error: &workers.Error{Kind: workers.ErrQuotaExhausted},
				}},
			}
		case contracttest.OutputLimit:
			req.Limits.MaxOutputBytes = 20
			options.Script = []workers.Event{{Kind: workers.EventAssistantMessage, Text: "output exceeds the budget"}}
		}
		return contracttest.Fixture{
			Worker: fake.New(options), Request: req,
			ExpectedFeatures: map[workers.Feature]workers.Support{
				workers.FeatureStreaming:       workers.Supported,
				workers.FeatureSandboxControls: workers.Unsupported,
				workers.FeatureToolControls:    workers.Unknown,
			},
		}
	})
}
