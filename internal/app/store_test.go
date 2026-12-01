package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"go.yaml.in/yaml/v3"

	"github.com/muniperez/munibot/internal/config"

	"github.com/muniperez/munibot/internal/domain"
	"github.com/muniperez/munibot/internal/store/postgres"
	"github.com/muniperez/munibot/internal/store/postgres/pgtest"
)

func TestPGScannerQueriesSchema(t *testing.T) {
	store := newPGStore(postgres.New(pgtest.New(t)))
	ctx := context.Background()
	sc := store.Recovery()
	if jobs, err := sc.ScanNonterminalJobs(ctx, domain.JobID{}, 10); err != nil || len(jobs) != 0 {
		t.Errorf("jobs = %v, %v", jobs, err)
	}
	if runs, err := sc.ScanActiveRuns(ctx, domain.RunID{}, 10); err != nil || len(runs) != 0 {
		t.Errorf("runs = %v, %v", runs, err)
	}
	if ds, err := sc.ScanUnconfirmedDeliveries(ctx, domain.DeliveryID{}, 10); err != nil || len(ds) != 0 {
		t.Errorf("deliveries = %v, %v", ds, err)
	}
	if hs, err := store.Slots().ScanSlotHolders(ctx, domain.RunID{}, 10); err != nil || len(hs) != 0 {
		t.Errorf("slot holders = %v, %v", hs, err)
	}
}

func TestReceiptsRollBackWithTransaction(t *testing.T) {
	r := newMemReceipts()
	ctx := context.Background()
	rec := domain.Receipt{
		ID: domain.IDFromUUID[domain.ReceiptID](uuid.New()), WorkspaceID: domain.IDFromUUID[domain.WorkspaceID](uuid.New()),
		Source: domain.SourceRef{Source: domain.SourceGitHub, Key: "k1"}, Action: "job.cancel", Outcome: domain.ReceiptApplied,
	}
	abort := errors.New("abort")
	err := withUndo(ctx, func(ctx context.Context) error {
		if _, created, err := r.RecordReceipt(ctx, rec); err != nil || !created {
			t.Fatalf("record = %v, %v", created, err)
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("withUndo = %v", err)
	}
	if _, err := r.ReceiptBySource(ctx, rec.WorkspaceID, rec.Source.Source, rec.Source.Key); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("receipt survived rollback: %v", err)
	}
	if err := withUndo(ctx, func(ctx context.Context) error { _, _, err := r.RecordReceipt(ctx, rec); return err }); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReceiptBySource(ctx, rec.WorkspaceID, rec.Source.Source, rec.Source.Key); err != nil {
		t.Errorf("committed receipt missing: %v", err)
	}
}

func TestSettingsApplyPatchesOnlyEditedFileValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	orig := "database:\n  url:\n    env: DB_URL\ntailscale:\n  state_dir: " + dir + "\nsandbox:\n  root: " + dir + "\n"
	if err := os.WriteFile(path, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MUNIBOT_TAILSCALE__HOSTNAME", "from-env")
	f := &fileSettings{path: path}
	ctx := context.Background()
	cfg, rev, err := f.Config(ctx, domain.WorkspaceID{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Policy.Default = config.PolicyPlan
	if err := f.Apply(ctx, domain.WorkspaceID{}, cfg, rev); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	var got map[string]any
	if err := yaml.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	if got["policy"].(map[string]any)["default"] != config.PolicyPlan {
		t.Errorf("edit not written: %s", b)
	}
	if strings.Contains(string(b), "from-env") || strings.Contains(string(b), "hostname") || strings.Contains(string(b), "capacity") {
		t.Errorf("env override or defaults persisted: %s", b)
	}
	if got["database"].(map[string]any)["url"].(map[string]any)["env"] != "DB_URL" {
		t.Errorf("untouched value lost: %s", b)
	}
	if err := f.Apply(ctx, domain.WorkspaceID{}, cfg, rev); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("stale revision = %v, want conflict", err)
	}
}
