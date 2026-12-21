package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type commitUnknownStore struct {
	memory.Store
	ev   memory.EvolutionStore
	fail bool
}

func (s *commitUnknownStore) SaveEvolution(ctx context.Context, in memory.EvolutionSave) (*memory.SaveResult, error) {
	if s.fail {
		return nil, memory.ErrCommitOutcomeUnknown
	}
	return s.ev.SaveEvolution(ctx, in)
}
func (s *commitUnknownStore) SupersedeAtomic(ctx context.Context, newID, oldID string, at time.Time) error {
	return s.ev.SupersedeAtomic(ctx, newID, oldID, at)
}
func (s *commitUnknownStore) CheckEvidenceState(ctx context.Context, in memory.EvidenceCheckInput, at time.Time) (*memory.EvidenceReference, error) {
	return s.ev.CheckEvidenceState(ctx, in, at)
}
func (s *commitUnknownStore) ExportHistoricalLinks(ctx context.Context) ([]memory.LinkEdge, error) {
	return s.ev.ExportHistoricalLinks(ctx)
}
func (s *commitUnknownStore) ExportEvolutionSnapshot(ctx context.Context) ([]memory.Observation, []memory.LinkEdge, error) {
	return s.ev.ExportEvolutionSnapshot(ctx)
}
func (s *commitUnknownStore) ValidateRestoreMetadata(ctx context.Context, owners []memory.Observation, links []memory.LinkEdge) error {
	return s.ev.ValidateRestoreMetadata(ctx, owners, links)
}
func (s *commitUnknownStore) RestoreEvolutionSnapshot(ctx context.Context, owners []memory.Observation, links []memory.LinkEdge) (int, error) {
	return s.ev.RestoreEvolutionSnapshot(ctx, owners, links)
}

func TestWriteStatsCommitUnknownAndResponseFailureAreSeparate(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "write-stats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	obs := db.Observations()
	store := &commitUnknownStore{Store: obs, ev: obs.(memory.EvolutionStore), fail: true}
	svc := memory.NewService(memory.Config{Store: store})
	srv := NewServer(Config{Memory: svc, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	scope := access.WithFixedScope(ctx, "bot-a", "proj")
	in := memory.SaveInput{
		Title: "commit unknown write", Content: "SECRET-COMMIT-UNKNOWN-BODY", Type: memory.TypePattern,
		Project: "proj", Importance: 6, EventKey: "evt-commit-unknown-secret",
		Evidence: []memory.EvidenceReference{},
	}

	// A commit-step failure is classified commit_unknown, never rejected.
	if _, err := svc.Save(scope, in); !errors.Is(err, memory.ErrCommitOutcomeUnknown) {
		t.Fatalf("commit unknown error not preserved: %v", err)
	}
	ws := svc.WriteStats()
	if ws.Requests != 1 || ws.CommitUnknown != 1 || ws.Rejected != 0 || ws.Conflict != 0 ||
		ws.CommitSucceeded != 0 || ws.New != 0 {
		t.Fatalf("commit unknown stats=%+v", ws)
	}
	if n := countRowsForTest(t, db, "observations"); n != 0 {
		t.Fatalf("fake failed commit wrote %d observations", n)
	}

	// Retrying the same payload after the unknown outcome commits once.
	store.fail = false
	res, err := svc.Save(scope, in)
	if err != nil {
		t.Fatalf("retry after commit unknown: %v", err)
	}
	ws = svc.WriteStats()
	if ws.Requests != 2 || ws.New != 1 || ws.CommitUnknown != 1 || ws.CommitSucceeded != 1 ||
		ws.ResponseOK != 0 || ws.ResponseFailed != 0 {
		t.Fatalf("post-retry stats=%+v", ws)
	}

	// Response assembly failure moves only response_failed; the committed
	// outcome and transaction counters stay untouched.
	if _, _, err := srv.saveResultJSON(res, map[string]any{"project": res.Observation.Project, "id": res.Observation.ID, "bad": func() {}}); err == nil {
		t.Fatal("expected jsonResult failure for unsupported value")
	}
	ws = svc.WriteStats()
	if ws.New != 1 || ws.CommitSucceeded != 1 || ws.ResponseSerializeFailed != 1 || ws.ResponseSerialized != 0 || ws.ResponseSendUnknown != 0 || ws.ResponseOK != 0 {
		t.Fatalf("ser response failure changed commit counters: %+v", ws)
	}
	result, _, err := srv.saveResultJSON(res, map[string]any{"id": res.Observation.ID})
	if err != nil || result == nil {
		t.Fatalf("normal response assembly failed: %v", err)
	}
	ws = svc.WriteStats()
	if ws.ResponseSerializeFailed != 1 || ws.ResponseSerialized != 1 || ws.ResponseSendUnknown != 1 ||
		ws.ResponseSendOK != 0 || ws.ResponseOK != 0 || ws.ResponseHostUnknown != 1 || ws.ResponseHostConfirmed != 0 ||
		ws.New != 1 || ws.CommitSucceeded != 1 {
		t.Fatalf("response success stats=%+v", ws)
	}
	// Transport send and host confirmation are distinct from serialization.
	svc.RecordWriteSend(memory.WriteSendFailed)
	svc.RecordWriteSend(memory.WriteSendOK)
	svc.RecordWriteSend(memory.WriteSendUnknown)
	svc.RecordWriteHostConfirmation(false)
	ws = svc.WriteStats()
	if ws.ResponseSendOK != 1 || ws.ResponseSendFailed != 1 || ws.ResponseSendUnknown != 2 ||
		ws.ResponseOK != 1 || ws.ResponseFailed != 2 || ws.ResponseHostConfirmed != 0 || ws.ResponseHostUnknown != 2 {
		t.Fatalf("send/host outcome stats=%+v", ws)
	}
	raw, _ := json.Marshal(ws)
	if strings.Contains(string(raw), "SECRET-COMMIT-UNKNOWN-BODY") || strings.Contains(string(raw), "evt-commit-unknown-secret") {
		t.Fatalf("write stats leaked content or raw event key: %s", raw)
	}
}

func countRowsForTest(t *testing.T, db *storage.DB, table string) int {
	t.Helper()
	var n int
	if err := db.SQL().QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
