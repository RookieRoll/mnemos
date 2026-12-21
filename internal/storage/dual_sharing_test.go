package storage

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

type dualEmbedder struct {
	dim int
	vec []float32
}

func (e dualEmbedder) Embed(context.Context, string) ([]float32, error) { return e.vec, nil }
func (e dualEmbedder) Dimension() int                                   { return e.dim }
func (e dualEmbedder) Model() string                                    { return "dual-fixed" }

func TestDualSharedKnowledgeEightTypesFourEntries(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Hour)
	vec := []float32{1, 0, 0, 0}
	hySvc := memory.NewService(memory.Config{
		Store: db.Observations(), Embedder: dualEmbedder{dim: 4, vec: vec},
		Clock: func() time.Time { return now },
	})
	ftsSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	ctxA := access.WithFixedScope(ctx, "bot-a", "proj")
	ctxB := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	ctxBPlain := access.WithFixedScope(ctx, "bot-b", "proj")
	ctxBOther := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "other-proj"))

	if len(memory.SharedKnowledgeTypes) != 8 {
		t.Fatalf("shared types=%d, want 8", len(memory.SharedKnowledgeTypes))
	}
	var primaryIDs []string
	for i, typ := range memory.SharedKnowledgeTypes {
		res, err := hySvc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj",
			Title:   fmt.Sprintf("shared %s %d", typ, i),
			Content: fmt.Sprintf("sharedcommon formal knowledge type=%s", typ),
			Type:    typ, Tags: []string{"shared", "project:proj"}, Importance: 6,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatalf("save shared type %s: %v", typ, err)
		}
		if err := db.Observations().UpdateEmbedding(ctx, res.Observation.ID, "dual-fixed", vec); err != nil {
			t.Fatalf("embed shared type %s: %v", typ, err)
		}
		primaryIDs = append(primaryIDs, res.Observation.ID)
	}
	var forbiddenIDs []string
	// Private types (same project, same common token, same vector).
	for _, typ := range []memory.ObsType{memory.TypePreference, memory.TypeContext, memory.TypeEpisodic, memory.TypeDream} {
		res, err := hySvc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj",
			Title:   fmt.Sprintf("private %s", typ),
			Content: fmt.Sprintf("sharedcommon private type=%s", typ),
			Type:    typ, Tags: []string{"private"}, Importance: 6,
		})
		if err != nil {
			t.Fatalf("save private type %s: %v", typ, err)
		}
		if err := db.Observations().UpdateEmbedding(ctx, res.Observation.ID, "dual-fixed", vec); err != nil {
			t.Fatal(err)
		}
		forbiddenIDs = append(forbiddenIDs, res.Observation.ID)
	}
	mkHidden := func(id, project string, typ memory.ObsType, trust memory.TrustTier, validFrom, invalidatedAt, expiresAt *time.Time) {
		t.Helper()
		o := &memory.Observation{
			ID: id, AgentID: "bot-a", Project: project,
			Title: "hidden " + id, Content: "sharedcommon hidden " + id,
			Type: typ, Tags: []string{"hidden"}, Importance: 6,
			CreatedAt: now, ValidFrom: now, InvalidatedAt: invalidatedAt, ExpiresAt: expiresAt,
			TrustTier: trust, SourceKind: memory.SourceUser, Embedding: vec, EmbeddingModel: "dual-fixed",
		}
		if validFrom != nil {
			o.ValidFrom = *validFrom
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert hidden %s: %v", id, err)
		}
		forbiddenIDs = append(forbiddenIDs, id)
	}
	past := now.Add(-time.Hour)
	future := now.Add(24 * time.Hour)
	mkHidden("hidden-invalid", "proj", memory.TypePattern, memory.TrustCurated, &past, &now, nil)
	mkHidden("hidden-expired", "proj", memory.TypePattern, memory.TrustCurated, &past, nil, &past)
	mkHidden("hidden-future", "proj", memory.TypePattern, memory.TrustCurated, &future, nil, nil)
	mkHidden("hidden-raw", "proj", memory.TypePattern, memory.TrustRaw, &past, nil, nil)
	mkHidden("hidden-other-project", "other-proj", memory.TypePattern, memory.TrustCurated, &past, nil, nil)

	// --- Entry 1: full-text search ---
	results, mode, err := ftsSvc.SearchWithMode(ctxB, memory.SearchInput{Query: "sharedcommon", Limit: 100})
	if err != nil {
		t.Fatalf("fts search: %v", err)
	}
	if mode != memory.RetrievalFTS {
		t.Fatalf("fts mode=%s", mode)
	}
	foundFTS := map[string]memory.Observation{}
	for _, r := range results {
		foundFTS[r.Observation.ID] = r.Observation
	}
	for _, typ := range memory.SharedKnowledgeTypes {
		matched := false
		for _, id := range primaryIDs {
			o, ok := foundFTS[id]
			if ok && o.Type == typ {
				matched = o.AgentID == "bot-a"
			}
		}
		if !matched {
			t.Fatalf("full-text entry missing shared type %s (results=%d)", typ, len(results))
		}
	}
	for _, id := range forbiddenIDs {
		if _, ok := foundFTS[id]; ok {
			t.Fatalf("full-text entry leaked forbidden %s", id)
		}
	}
	plainResults, _, err := ftsSvc.SearchWithMode(ctxBPlain, memory.SearchInput{Query: "sharedcommon", Limit: 100})
	if err != nil || len(plainResults) != 0 {
		t.Fatalf("non-sharing fixed context exposed rows: %d %v", len(plainResults), err)
	}

	// --- Entry 2: vector recall (scoped embedding scan) ---
	vecRows, err := db.Observations().ListEmbeddings(ctxB, memory.SearchInput{AgentID: "bot-b", Project: "proj"})
	if err != nil {
		t.Fatalf("vector list: %v", err)
	}
	foundVec := map[string]bool{}
	for _, o := range vecRows {
		foundVec[o.ID] = true
		if o.AgentID != "bot-a" {
			t.Fatalf("unexpected vector author %s", o.AgentID)
		}
	}
	for _, id := range primaryIDs {
		if !foundVec[id] {
			t.Fatalf("vector entry missing shared %s", id)
		}
	}
	for _, id := range forbiddenIDs {
		if foundVec[id] {
			t.Fatalf("vector entry leaked forbidden %s", id)
		}
	}
	vecOther, err := db.Observations().ListEmbeddings(ctxBOther, memory.SearchInput{AgentID: "bot-b", Project: "other-proj"})
	if err != nil {
		t.Fatal(err)
	}
	foundOtherProject := false
	for _, o := range vecOther {
		if o.Project == "proj" {
			t.Fatalf("cross-project vector leak: %s project=%s", o.ID, o.Project)
		}
		if o.ID == "hidden-other-project" {
			foundOtherProject = true
		}
	}
	if !foundOtherProject {
		t.Fatal("other-project shared formal row missing within its own project")
	}

	// --- Entry 3: hybrid search ---
	hyRes, hyMode, err := hySvc.SearchWithMode(ctxB, memory.SearchInput{Query: "sharedcommon", Limit: 100})
	if err != nil || hyMode != memory.RetrievalHybrid {
		t.Fatalf("hybrid search mode=%s err=%v", hyMode, err)
	}
	foundHybrid := map[string]bool{}
	for _, r := range hyRes {
		foundHybrid[r.Observation.ID] = true
	}
	for _, id := range primaryIDs {
		if !foundHybrid[id] {
			t.Fatalf("hybrid entry missing shared %s", id)
		}
	}
	for _, id := range forbiddenIDs {
		if foundHybrid[id] {
			t.Fatalf("hybrid entry leaked forbidden %s", id)
		}
	}
	// Vector-only query (no FTS keyword) also surfaces every shared type.
	vecOnly, vecMode, err := hySvc.SearchWithMode(ctxB, memory.SearchInput{Query: "zzz-no-keyword-match", Limit: 100})
	if err != nil || vecMode != memory.RetrievalHybrid {
		t.Fatalf("vector-only hybrid mode=%s err=%v", vecMode, err)
	}
	foundVecOnly := map[string]bool{}
	for _, r := range vecOnly {
		foundVecOnly[r.Observation.ID] = true
	}
	for _, id := range primaryIDs {
		if !foundVecOnly[id] {
			t.Fatalf("vector-only hybrid entry missing shared %s", id)
		}
	}
	for _, id := range forbiddenIDs {
		if foundVecOnly[id] {
			t.Fatalf("vector-only hybrid entry leaked forbidden %s", id)
		}
	}
	// Cross-project search must not see project rows or the other-project row.
	crossRes, _, err := hySvc.SearchWithMode(ctxBOther, memory.SearchInput{Query: "sharedcommon", Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range crossRes {
		if r.Observation.Project == "proj" {
			t.Fatalf("cross-project search leaked %s", r.Observation.ID)
		}
	}

	// --- Entry 4: read by ID ---
	allIDs := append(append([]string{}, primaryIDs...), forbiddenIDs...)
	batch, err := hySvc.GetMany(ctxB, memory.GetManyInput{IDs: allIDs, Project: "proj", MaxBytes: 262144})
	if err != nil {
		t.Fatalf("get many: %v", err)
	}
	if len(batch.Items) != len(allIDs) {
		t.Fatalf("get many items=%d want %d", len(batch.Items), len(allIDs))
	}
	for i, id := range primaryIDs {
		item := batch.Items[i]
		if item.Status != memory.ReadOK || item.AgentID != "bot-a" || item.Observation == nil || item.Observation.ID != id {
			t.Fatalf("by-id shared item %s = %+v", id, item)
		}
	}
	for _, id := range forbiddenIDs {
		var item *memory.ReadResult
		for i := range batch.Items {
			if batch.Items[i].ID == id {
				item = &batch.Items[i]
				break
			}
		}
		if item == nil || item.Status != memory.ReadUnavailable || item.Observation != nil {
			t.Fatalf("by-id leaked forbidden %s: %+v", id, item)
		}
	}
	// Short ID prefix resolves for another Bot's shared row.
	shortBatch, err := hySvc.GetMany(ctxB, memory.GetManyInput{IDs: []string{primaryIDs[0][:12]}, Project: "proj"})
	if err != nil || len(shortBatch.Items) != 1 || shortBatch.Items[0].ID != primaryIDs[0] || shortBatch.Items[0].Status != memory.ReadOK {
		t.Fatalf("short shared read: %+v %v", shortBatch, err)
	}
	for _, id := range primaryIDs {
		var accessCount int
		if err := db.sql.QueryRowContext(ctx, `SELECT access_count FROM observations WHERE id=?`, id).Scan(&accessCount); err != nil {
			t.Fatal(err)
		}
		if accessCount != 0 {
			t.Fatalf("shared read changed access_count for %s: %d", id, accessCount)
		}
	}

	// --- Author keeps read/write/delete; another Bot cannot delete ---
	authBatch, err := hySvc.GetMany(ctxA, memory.GetManyInput{IDs: primaryIDs, Project: "proj", MaxBytes: 262144})
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range authBatch.Items {
		if item.Status != memory.ReadOK {
			t.Fatalf("author read failed: %+v", item)
		}
	}
	extra, err := hySvc.Save(ctx, memory.SaveInput{
		AgentID: "bot-a", Project: "proj", Title: "author delete fixture", Content: "authorowned delete content",
		Type: memory.TypePattern, Importance: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hySvc.Delete(ctxB, extra.Observation.ID); err == nil || !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("foreign delete err=%v", err)
	}
	un, ok := db.Observations().(memory.UntrackedGetter)
	if !ok {
		t.Fatal("store lacks UntrackedGetter")
	}
	if _, err := un.GetUntracked(ctx, extra.Observation.ID); err != nil {
		t.Fatalf("foreign delete removed row: %v", err)
	}
	if err := hySvc.Delete(ctxA, extra.Observation.ID); err != nil {
		t.Fatalf("author delete: %v", err)
	}
	if _, err := un.GetUntracked(ctx, extra.Observation.ID); !errors.Is(err, memory.ErrNotFound) {
		t.Fatalf("author delete left row: %v", err)
	}
	t.Logf("backend=%s shared_types=8 fts=8/8 vector=8/8 hybrid=8/8 by_id=8/8 private=4 hidden=5 cross_project=isolated author_rw_delete=ok foreign_delete=denied", b.kind)
}
