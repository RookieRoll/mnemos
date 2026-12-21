package memory_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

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
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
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

// TestFixedSharedGraphQueriesFilterBeforeCapAndTime guards the review fixes:
// graph expansion/contradiction visibility and validity are filtered in SQL
// before the per-parent cap, and future valid_from rows cannot leak through
// links or contradiction edges.
func TestFixedSharedGraphQueriesFilterBeforeCapAndTime(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "shared-graph.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := db.Observations()
	svc := memory.NewService(memory.Config{Store: store})
	now := time.Now().UTC()
	base := now.Add(-2 * time.Hour)
	future := now.Add(time.Hour)
	expired := now.Add(-time.Hour)

	insert := func(o *memory.Observation) {
		t.Helper()
		if err := store.Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", o.ID, err)
		}
	}
	const parentID = "graph-parent"
	insert(&memory.Observation{
		ID: parentID, AgentID: "bot-b", Project: "proj",
		Title:   "zqxparenttoken postgres database tuning guide",
		Content: "zqxparenttoken comprehensive postgres database tuning performance guide",
		Type:    memory.TypeArchitecture, TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
		Importance: 10, CreatedAt: base, ValidFrom: base,
	})

	neighbor := func(id, agent string, typ memory.ObsType, tier memory.TrustTier, validFrom time.Time, offset time.Duration) {
		insert(&memory.Observation{
			ID: id, AgentID: agent, Project: "proj",
			Title: "neighbor " + id, Content: "unrelated neighbor body " + id,
			Type: typ, TrustTier: tier, SourceKind: memory.SourceUser,
			Importance: 5, CreatedAt: base.Add(offset), ValidFrom: validFrom,
		})
		if err := store.Link(ctx, parentID, id, memory.LinkRefines); err != nil {
			t.Fatalf("link %s: %v", id, err)
		}
	}
	// The first four neighbours are ineligible (raw, private type, future
	// shared/own validity); only the fifth may occupy the per-parent cap.
	neighbor("nb_a_raw", "bot-a", memory.TypePattern, memory.TrustRaw, base, 0)
	neighbor("nb_b_preference", "bot-a", memory.TypePreference, memory.TrustCurated, base, time.Second)
	neighbor("nb_c_future_shared", "bot-a", memory.TypePattern, memory.TrustCurated, future, 2*time.Second)
	neighbor("nb_d_future_own", "bot-b", memory.TypePattern, memory.TrustCurated, future, 3*time.Second)
	neighbor("nb_e_valid_shared", "bot-a", memory.TypePattern, memory.TrustCurated, base, 4*time.Second)

	refuter := func(id, agent string, tier memory.TrustTier, validFrom time.Time, validUntil *time.Time) {
		insert(&memory.Observation{
			ID: id, AgentID: agent, Project: "proj",
			Title: "refuter " + id, Content: "refuter body " + id,
			Type: memory.TypeCorrection, TrustTier: tier, SourceKind: memory.SourceUser,
			Importance: 7, CreatedAt: base, ValidFrom: validFrom, ValidUntil: validUntil,
		})
		if err := store.Link(ctx, id, parentID, memory.LinkContradicts); err != nil {
			t.Fatalf("link refuter %s: %v", id, err)
		}
	}
	refuter("ref_future", "bot-a", memory.TrustCurated, future, nil)
	refuter("ref_expired", "bot-a", memory.TrustCurated, base, &expired)
	refuter("ref_raw", "bot-a", memory.TrustRaw, base, nil)
	refuter("ref_valid", "bot-a", memory.TrustCurated, base, nil)

	sharedCtx := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	results, err := svc.Search(sharedCtx, memory.SearchInput{Query: "zqxparenttoken postgres database tuning"})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.SearchResult{}
	for _, r := range results {
		byID[r.Observation.ID] = r
	}
	parent, ok := byID[parentID]
	if !ok {
		t.Fatalf("parent missing from results: %+v", results)
	}
	good, ok := byID["nb_e_valid_shared"]
	if !ok {
		t.Fatalf("valid shared neighbour was squeezed out before visibility filtering: %+v", results)
	}
	if good.ExpandedFrom != parentID {
		t.Fatalf("valid neighbour ExpandedFrom=%q want %q", good.ExpandedFrom, parentID)
	}
	for _, hidden := range []string{"nb_a_raw", "nb_b_preference", "nb_c_future_shared", "nb_d_future_own"} {
		if _, ok := byID[hidden]; ok {
			t.Fatalf("ineligible neighbour %s leaked: %+v", hidden, results)
		}
	}
	if len(parent.ContradictedBy) != 1 || parent.ContradictedBy[0] != "ref_valid" {
		t.Fatalf("ContradictedBy=%v want [ref_valid] (future/expired/raw must not leak)", parent.ContradictedBy)
	}
}

// TestFixedSharedGraphTagFilterMatchesExactlyBeforeCap guards the LIKE
// wildcard/substring bug: teamAx/teamBx must not satisfy team_x or consume the
// per-parent expansion cap before the exact team_x neighbour is considered.
func TestFixedSharedGraphTagFilterMatchesExactlyBeforeCap(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "shared-tags.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := db.Observations()
	svc := memory.NewService(memory.Config{Store: store})
	base := time.Now().UTC().Add(-2 * time.Hour)

	insert := func(o *memory.Observation) {
		t.Helper()
		if err := store.Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", o.ID, err)
		}
	}
	const parentID = "tag-parent"
	insert(&memory.Observation{
		ID: parentID, AgentID: "bot-b", Project: "proj",
		Title:   "zqxtagparent postgres database tuning guide",
		Content: "zqxtagparent comprehensive postgres database tuning performance guide",
		Type:    memory.TypeArchitecture, Tags: []string{"team_x"},
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
		Importance: 10, CreatedAt: base, ValidFrom: base,
	})
	neighbor := func(id, tag string, offset time.Duration) {
		t.Helper()
		insert(&memory.Observation{
			ID: id, AgentID: "bot-a", Project: "proj",
			Title: "neighbor " + id, Content: "unrelated neighbor body " + id,
			Type: memory.TypePattern, Tags: []string{tag},
			TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
			Importance: 5, CreatedAt: base.Add(offset), ValidFrom: base,
		})
		if err := store.Link(ctx, parentID, id, memory.LinkRefines); err != nil {
			t.Fatalf("link %s: %v", id, err)
		}
	}
	neighbor("tag_bad_a", "teamAx", 0)
	neighbor("tag_bad_b", "teamBx", time.Second)
	neighbor("tag_good", "team_x", 2*time.Second)
	for i := 0; i < 6; i++ {
		insert(&memory.Observation{
			ID: fmt.Sprintf("tag-noise-%d", i), AgentID: "bot-a", Project: "proj",
			Title: "noise", Content: fmt.Sprintf("unrelated background record %d", i),
			Type: memory.TypeContext, TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
			Importance: 3, CreatedAt: base, ValidFrom: base,
		})
	}

	sharedCtx := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	results, err := svc.Search(sharedCtx, memory.SearchInput{
		Query: "zqxtagparent postgres database tuning",
		Tags:  []string{"team_x"},
	})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.SearchResult{}
	for _, r := range results {
		byID[r.Observation.ID] = r
	}
	good, ok := byID["tag_good"]
	if !ok {
		t.Fatalf("exact-tag shared neighbour was squeezed out by LIKE matches: %+v", results)
	}
	if good.ExpandedFrom != parentID {
		t.Fatalf("tag neighbour ExpandedFrom=%q want %q", good.ExpandedFrom, parentID)
	}
	for _, bad := range []string{"tag_bad_a", "tag_bad_b"} {
		if _, ok := byID[bad]; ok {
			t.Fatalf("non-exact tag neighbour %s leaked: %+v", bad, results)
		}
	}
}
