package memory_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestReplayedSaveOmitsStaleCrossAuthorConflictHints(t *testing.T) {
	ctx := context.Background()
	scenarios := []struct {
		name   string
		mutate func(t *testing.T, db *storage.DB, id string)
	}{
		{
			name: "demoted_to_raw",
			mutate: func(t *testing.T, db *storage.DB, id string) {
				t.Helper()
				if err := db.Observations().SetTrustTier(ctx, id, memory.TrustRaw); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "invalidated",
			mutate: func(t *testing.T, db *storage.DB, id string) {
				t.Helper()
				if _, err := db.SQL().Exec(`UPDATE observations SET invalidated_at=? WHERE id=?`, time.Now().UTC(), id); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "expired",
			mutate: func(t *testing.T, db *storage.DB, id string) {
				t.Helper()
				if _, err := db.SQL().Exec(`UPDATE observations SET expires_at=? WHERE id=?`, time.Now().UTC().Add(-time.Hour), id); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "deleted",
			mutate: func(t *testing.T, db *storage.DB, id string) {
				t.Helper()
				if err := db.Observations().Delete(ctx, id); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for i, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "replay-hints.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = db.Close() })
			svc := memory.NewService(memory.Config{Store: db.Observations()})
			ctxA := access.WithFixedScope(ctx, "bot-a", "proj")
			ctxB := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
			topic := "replay-hint-" + sc.name
			a, err := svc.Save(ctxA, memory.SaveInput{
				AgentID: "bot-a", Project: "proj", TopicKey: topic, Type: memory.TypeDecision,
				Title: "auth policy " + sc.name, Content: "启用 JWT 鉴权 " + sc.name,
				SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			})
			if err != nil {
				t.Fatal(err)
			}
			inB := memory.SaveInput{
				AgentID: "bot-b", Project: "proj", TopicKey: topic, Type: memory.TypeDecision,
				Title: "auth reversal " + string(rune('a'+i)), Content: "禁用 JWT 鉴权 " + sc.name,
				SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
				EventKey: "replay-hint-key-" + sc.name,
			}
			first, err := svc.Save(ctxB, inB)
			if err != nil {
				t.Fatal(err)
			}
			foundCross := false
			for _, h := range first.ConflictHints {
				if h.ID == a.Observation.ID && h.AgentID == "bot-a" {
					foundCross = true
				}
			}
			if !foundCross {
				t.Fatalf("initial save did not report cross-author hint: %+v", first.ConflictHints)
			}
			sc.mutate(t, db, a.Observation.ID)
			replay, err := svc.Save(ctxB, inB)
			if err != nil {
				t.Fatal(err)
			}
			if !replay.Replayed || replay.Observation == nil || replay.Observation.ID != first.Observation.ID {
				t.Fatalf("replay did not preserve write result/id: %+v first=%s", replay, first.Observation.ID)
			}
			for _, h := range replay.ConflictHints {
				if h.AgentID == "bot-a" {
					t.Fatalf("replay re-exposed stale cross-author hint: %+v", h)
				}
			}
		})
	}
}
