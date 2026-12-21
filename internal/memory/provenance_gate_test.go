package memory_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestCrossSourceExactAndNearDedupIsolation(t *testing.T) {
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "gate.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	ctx := context.Background()
	base := memory.SaveInput{
		AgentID: "bot-a", Project: "proj", Title: "deploy rule",
		Content: "Enable WAL for concurrent readers.", Type: memory.TypePattern,
	}
	save := func(mut func(*memory.SaveInput)) *memory.SaveResult {
		t.Helper()
		in := base
		if mut != nil {
			mut(&in)
		}
		res, err := svc.Save(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	// Same explicit source+tier dedups exactly; different source or tier never
	// folds across the provenance boundary.
	first := save(func(in *memory.SaveInput) { in.SourceKind = memory.SourceUser; in.TrustTier = memory.TrustCurated })
	again := save(func(in *memory.SaveInput) { in.SourceKind = memory.SourceUser; in.TrustTier = memory.TrustCurated })
	if !again.Deduped || again.Observation.ID != first.Observation.ID {
		t.Fatalf("same source+tier exact dedup failed: %+v", again)
	}
	defaulted := save(nil) // source_kind omitted => agent_inference, curated
	if defaulted.Deduped || defaulted.Observation.ID == first.Observation.ID {
		t.Fatalf("default source swallowed explicit user row: %+v", defaulted)
	}
	if defaulted.Observation.SourceKind != memory.SourceAgentInference || defaulted.Observation.TrustTier != memory.TrustCurated {
		t.Fatalf("unexpected default provenance: %s/%s", defaulted.Observation.SourceKind, defaulted.Observation.TrustTier)
	}
	skill := save(func(in *memory.SaveInput) { in.SourceKind = memory.SourceUser; in.TrustTier = memory.TrustSkill })
	if skill.Deduped || skill.Observation.ID == first.Observation.ID {
		t.Fatalf("different trust tier swallowed row: %+v", skill)
	}
	tool := save(func(in *memory.SaveInput) { in.SourceKind = memory.SourceTool; in.TrustTier = memory.TrustCurated })
	if tool.Deduped || tool.Observation.ID == first.Observation.ID || tool.Observation.SourceKind != memory.SourceTool || tool.Observation.TrustTier != memory.TrustRaw {
		t.Fatalf("non-user source crossed or escaped clamp: %+v", tool)
	}

	// Near-duplicate (normalized hash) must also require equal source+tier.
	nearBase := memory.SaveInput{
		AgentID: "bot-a", Project: "proj", Title: "session rule",
		Content: "Near duplicate WAL rule!", Type: memory.TypePattern,
	}
	userRow := nearBase
	userRow.SourceKind, userRow.TrustTier = memory.SourceUser, memory.TrustCurated
	firstNear, err := svc.Save(ctx, userRow)
	if err != nil {
		t.Fatal(err)
	}
	defaultNearInput := nearBase
	defaultNear, err := svc.Save(ctx, defaultNearInput)
	if err != nil {
		t.Fatal(err)
	}
	if defaultNear.NearDup != nil || defaultNear.Deduped || defaultNear.Observation.ID == firstNear.Observation.ID {
		t.Fatalf("near duplicate crossed source_kind boundary: %+v (incoming source=%s trust=%s)", defaultNear, defaultNearInput.SourceKind, defaultNearInput.TrustTier)
	}
	skillNearInput := nearBase
	skillNearInput.SourceKind, skillNearInput.TrustTier = memory.SourceUser, memory.TrustSkill
	skillNear, err := svc.Save(ctx, skillNearInput)
	if err != nil {
		t.Fatal(err)
	}
	if skillNear.NearDup != nil || skillNear.Deduped || skillNear.Observation.ID == firstNear.Observation.ID {
		t.Fatalf("near duplicate crossed trust_tier boundary: %+v", skillNear)
	}
}

func TestSharedReadGateRequiresExplicitUserCurated(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "gate-shared.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{Store: db.Observations()})
	ctxA := access.WithFixedScope(ctx, "bot-a", "proj")
	ctxB := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))

	save := func(in memory.SaveInput) string {
		t.Helper()
		in.AgentID, in.Project, in.Type = "bot-a", "proj", memory.TypeDecision
		res, err := svc.Save(ctxA, in)
		if err != nil {
			t.Fatal(err)
		}
		return res.Observation.ID
	}
	defaultID := save(memory.SaveInput{Title: "DEFAULT PRIVATE", Content: "sharedtoken default private"})
	explicitID := save(memory.SaveInput{Title: "EXPLICIT SHARED", Content: "sharedtoken explicit shared", SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
	skillID := save(memory.SaveInput{Title: "SKILL PRIVATE", Content: "sharedtoken skill private", SourceKind: memory.SourceUser, TrustTier: memory.TrustSkill})
	nonUserID := save(memory.SaveInput{Title: "TOOL PRIVATE", Content: "sharedtoken tool private", SourceKind: memory.SourceTool, TrustTier: memory.TrustCurated})

	hits, err := svc.Search(ctxB, memory.SearchInput{Query: "sharedtoken", Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]memory.Observation{}
	for _, h := range hits {
		byID[h.Observation.ID] = h.Observation
	}
	if _, ok := byID[explicitID]; !ok {
		t.Fatalf("explicit user+curated row not shared: %+v", byID)
	}
	for _, hidden := range []string{defaultID, skillID, nonUserID} {
		if _, ok := byID[hidden]; ok {
			t.Fatalf("non-compliant row leaked across Bots: %s", hidden)
		}
	}

	batch, err := svc.GetMany(ctxB, memory.GetManyInput{IDs: []string{explicitID, defaultID}, Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if batch.Items[0].Status != memory.ReadOK || batch.Items[0].SourceKind != memory.SourceUser || batch.Items[0].TrustTier != memory.TrustCurated || batch.Items[0].Observation.AgentID != "bot-a" {
		t.Fatalf("shared get_many provenance missing: %+v", batch.Items[0])
	}
	if batch.Items[1].Status != memory.ReadUnavailable {
		t.Fatalf("default private row readable by other Bot: %+v", batch.Items[1])
	}
}

func TestEventKeyReplayPreservesProvenanceAndRejectsChangedPayload(t *testing.T) {
	svc := newService(t, nil)
	ctx := context.Background()
	in := memory.SaveInput{
		Title: "private default", Content: "private provenance body", Type: memory.TypeDecision,
		Project: "proj", AgentID: "bot-a", EventKey: "evt-provenance-1",
	}
	first, err := svc.Save(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if first.Observation.SourceKind != memory.SourceAgentInference || first.Observation.TrustTier != memory.TrustCurated {
		t.Fatalf("unexpected first provenance: %s/%s", first.Observation.SourceKind, first.Observation.TrustTier)
	}
	replay, err := svc.Save(ctx, in)
	if err != nil || !replay.Replayed || replay.Observation.ID != first.Observation.ID {
		t.Fatalf("same key/payload replay failed: %+v err=%v", replay, err)
	}
	if replay.Observation.SourceKind != memory.SourceAgentInference || replay.Observation.TrustTier != memory.TrustCurated {
		t.Fatalf("replay changed provenance: %s/%s", replay.Observation.SourceKind, replay.Observation.TrustTier)
	}
	changed := in
	changed.SourceKind, changed.TrustTier = memory.SourceUser, memory.TrustCurated
	if _, err := svc.Save(ctx, changed); err == nil || !strings.Contains(strings.ToLower(err.Error()), "conflict") {
		t.Fatalf("same key with different payload must conflict, got %v", err)
	}
	stored, err := svc.Get(ctx, first.Observation.ID)
	if err != nil || stored.SourceKind != memory.SourceAgentInference || stored.TrustTier != memory.TrustCurated {
		t.Fatalf("conflicting replay mutated provenance: %+v err=%v", stored, err)
	}
}

func TestProvenancePartialDefaultsAreAuthorReadableButNeverShared(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "provenance-combos.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{Store: db.Observations()})
	ctxA := access.WithFixedScope(ctx, "bot-a", "proj")
	ctxB := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	cases := []struct {
		name             string
		source           memory.SourceKind
		trust            memory.TrustTier
		wantSource       memory.SourceKind
		wantTrust        memory.TrustTier
		wantShared       bool
		wantAuthorSearch bool
	}{
		{"only_source_user", memory.SourceUser, "", memory.SourceUser, memory.TrustSkill, false, true},
		{"only_trust_curated", "", memory.TrustCurated, memory.SourceAgentInference, memory.TrustCurated, false, true},
		{"both_omitted", "", "", memory.SourceAgentInference, memory.TrustCurated, false, true},
		{"explicit_user_curated", memory.SourceUser, memory.TrustCurated, memory.SourceUser, memory.TrustCurated, true, true},
		{"omitted_source_skill", "", memory.TrustSkill, memory.SourceAgentInference, memory.TrustRaw, false, false},
	}
	find := func(ctx context.Context, svc *memory.Service, token string, includeRaw bool) map[string]memory.Observation {
		t.Helper()
		hits, err := svc.Search(ctx, memory.SearchInput{Query: token, Project: "proj", IncludeRaw: includeRaw, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]memory.Observation{}
		for _, h := range hits {
			out[h.Observation.ID] = h.Observation
		}
		return out
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			token := "provcomb" + string(rune('a'+i)) + "token"
			res, err := svc.Save(ctxA, memory.SaveInput{
				AgentID: "bot-a", Project: "proj", Title: "combo " + tc.name,
				Content: token + " provenance combination body", Type: memory.TypeDecision,
				SourceKind: tc.source, TrustTier: tc.trust,
			})
			if err != nil {
				t.Fatal(err)
			}
			got := res.Observation
			if got.SourceKind != tc.wantSource || got.TrustTier != tc.wantTrust {
				t.Fatalf("stored provenance=%s/%s want %s/%s", got.SourceKind, got.TrustTier, tc.wantSource, tc.wantTrust)
			}
			if memory.ShareableObservation(*got) != tc.wantShared {
				t.Fatalf("ShareableObservation=%v want %v (%+v)", memory.ShareableObservation(*got), tc.wantShared, got)
			}
			author := find(ctxA, svc, token, false)
			_, authorFound := author[got.ID]
			if authorFound != tc.wantAuthorSearch {
				t.Fatalf("author default search found=%v want %v", authorFound, tc.wantAuthorSearch)
			}
			if !authorFound {
				authorRaw := find(ctxA, svc, token, true)
				if _, ok := authorRaw[got.ID]; !ok {
					t.Fatalf("author could not read own raw record with include_raw")
				}
			}
			shared := find(ctxB, svc, token, false)
			_, sharedFound := shared[got.ID]
			if sharedFound != tc.wantShared {
				t.Fatalf("cross-bot shared search found=%v want %v", sharedFound, tc.wantShared)
			}
		})
	}
}
