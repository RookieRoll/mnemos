package memory_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestFixedSharedProjectHybridSearchAndGetMany(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "shared-hybrid.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{
		Store:    db.Observations(),
		Embedder: fixedEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
	})
	bg := context.Background()
	seed := func(agent, project, title, content string, typ memory.ObsType) *memory.Observation {
		t.Helper()
		res, err := svc.Save(bg, memory.SaveInput{
			Title: title, Content: content, Type: typ, AgentID: agent, Project: project, Importance: 6,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res.Observation
	}
	shared := seed("bot-a", "proj", "shared vector pattern", "shared vector body", memory.TypePattern)
	private := seed("bot-a", "proj", "private preference", "private preference body", memory.TypePreference)
	own := seed("bot-b", "proj", "own vector decision", "own vector body", memory.TypeDecision)

	plainCtx := access.WithFixedScope(ctx, "bot-b", "proj")
	sharedCtx := access.WithSharedProjectRead(plainCtx)

	results, mode, err := svc.SearchWithMode(sharedCtx, memory.SearchInput{Query: "zzz-no-keyword-match"})
	if err != nil {
		t.Fatal(err)
	}
	if mode != memory.RetrievalHybrid {
		t.Fatalf("mode=%s want hybrid", mode)
	}
	found := map[string]memory.Observation{}
	for _, hit := range results {
		found[hit.Observation.ID] = hit.Observation
	}
	if _, ok := found[shared.ID]; !ok || found[shared.ID].AgentID != "bot-a" {
		t.Fatalf("hybrid shared recall missed shared pattern or author: %+v", results)
	}
	if _, ok := found[own.ID]; !ok {
		t.Fatalf("hybrid shared recall missed own row: %+v", results)
	}
	if _, ok := found[private.ID]; ok {
		t.Fatalf("hybrid recall exposed private preference: %+v", results)
	}

	// Without the sharing marker the same fixed scope stays author-isolated.
	plainResults, _, err := svc.SearchWithMode(plainCtx, memory.SearchInput{Query: "zzz-no-keyword-match"})
	if err != nil {
		t.Fatal(err)
	}
	for _, hit := range plainResults {
		if hit.Observation.ID == shared.ID || hit.Observation.ID == private.ID {
			t.Fatalf("non-sharing fixed ctx exposed foreign row: %+v", plainResults)
		}
	}

	// GetMany resolves a foreign short ID only under sharing, and leaves the
	// shared row's access bookkeeping untouched.
	short := shared.ID[:10]
	batch, err := svc.GetMany(sharedCtx, memory.GetManyInput{IDs: []string{short, private.ID}, Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.Items) != 2 || batch.Items[0].ID != shared.ID || batch.Items[0].Status != memory.ReadOK || batch.Items[0].AgentID != "bot-a" {
		t.Fatalf("shared short get_many=%+v", batch.Items)
	}
	if batch.Items[1].Status != memory.ReadUnavailable || batch.Items[1].Observation != nil {
		t.Fatalf("private get_many leaked=%+v", batch.Items[1])
	}
	var accessCount int
	if err := db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, shared.ID).Scan(&accessCount); err != nil {
		t.Fatal(err)
	}
	if accessCount != 0 {
		t.Fatalf("shared get_many mutated access_count=%d", accessCount)
	}
	plainBatch, err := svc.GetMany(plainCtx, memory.GetManyInput{IDs: []string{short}, Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if plainBatch.Items[0].Status != memory.ReadUnavailable {
		t.Fatalf("non-sharing fixed get_many exposed foreign row: %+v", plainBatch)
	}
}
