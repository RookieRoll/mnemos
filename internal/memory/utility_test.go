package memory_test

import (
	"context"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestUtilityMultiplierBoundsNeutralityAndNoDoubleReward(t *testing.T) {
	cases := []struct {
		name string
		in   memory.UtilityEvidence
		want float64
	}{
		{"low exposure stays neutral even selected", memory.UtilityEvidence{Exposures: 2, Selections: 2}, 1.0},
		{"superseded replacement neutral", memory.UtilityEvidence{Exposures: 9, Selections: 0, Superseded: true}, 1.0},
		{"selected bonus bounded", memory.UtilityEvidence{Exposures: 3, Selections: 3}, 1.05},
		{"partial selection bonus", memory.UtilityEvidence{Exposures: 4, Selections: 2}, 1.025},
		{"detail read keeps neutral not double bonus", memory.UtilityEvidence{Exposures: 4, DetailReads: 2}, 1.0},
		{"unused repeated exposure slight penalty", memory.UtilityEvidence{Exposures: 4}, 0.975},
		{"many unused exposure approaches floor", memory.UtilityEvidence{Exposures: 100}, 0.951},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := memory.UtilityMultiplier(tc.in)
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("factor=%v want %v", got, tc.want)
			}
			if got < memory.UtilityMinMultiplier || got > memory.UtilityMaxMultiplier {
				t.Fatalf("factor %v outside [0.95,1.05]", got)
			}
		})
	}
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 0.2, 9.9} {
		got := memory.ClampUtilityMultiplier(bad)
		if got < memory.UtilityMinMultiplier || got > memory.UtilityMaxMultiplier {
			t.Fatalf("clamp(%v)=%v outside bounds", bad, got)
		}
	}
}

func seedUtilityEvidence(t *testing.T, db *storage.DB, id string, exposures, selections int, at time.Time) {
	t.Helper()
	ctx := context.Background()
	var events []injection.Event
	for i := 0; i < exposures; i++ {
		events = append(events, injection.Event{
			ID: id + "-inj-" + string(rune('a'+i)), Kind: injection.KindObservation, RefID: id,
			Channel: injection.ChannelContext, AgentID: "bot-a", Project: "proj", CreatedAt: at,
		})
	}
	if len(events) > 0 {
		if err := db.Injections().Record(ctx, events); err != nil {
			t.Fatalf("record injections for %s: %v", id, err)
		}
	}
	for i := 0; i < selections; i++ {
		if err := db.Deliveries().RecordDecision(ctx, delivery.Decision{
			ID: id + "-dec-" + string(rune('a'+i)), CreatedAt: at, Channel: "prompt_hook",
			AgentID: "bot-a", Project: "proj", Arm: "push", PolicyVersion: "v1",
			CandidateIDs: []string{id}, SelectedIDs: []string{id}, Chars: 1,
		}); err != nil {
			t.Fatalf("record delivery for %s: %v", id, err)
		}
	}
}

func insertUtilityObs(t *testing.T, db *storage.DB, id, title, content string, at time.Time, importance int) {
	t.Helper()
	o := &memory.Observation{
		ID: id, AgentID: "bot-a", Project: "proj", Title: title, Content: content,
		Type: memory.TypeSemantic, Importance: importance, CreatedAt: at, ValidFrom: at,
		SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustCurated,
	}
	if err := db.Observations().Insert(context.Background(), o); err != nil {
		t.Fatalf("insert %s: %v", id, err)
	}
}

func TestUtilityEnabledBoundedMultiplierAndObservation(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "utility.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	clock := func() time.Time { return now }
	// Insert noise first so equal-score ties put it first at baseline.
	insertUtilityObs(t, db, "util-a-noise", "utilityprobe", "utilityprobe shared body", now, 5)
	insertUtilityObs(t, db, "util-b-prefer", "utilityprobe", "utilityprobe shared body", now, 5)
	insertUtilityObs(t, db, "util-c-access", "utilityprobe", "utilityprobe shared body", now, 5)
	insertUtilityObs(t, db, "util-d-low", "utilityprobe", "utilityprobe shared body", now, 5)
	insertUtilityObs(t, db, "util-e-detail", "utilityprobe", "utilityprobe shared body", now, 5)

	seedUtilityEvidence(t, db, "util-a-noise", 4, 0, now)
	seedUtilityEvidence(t, db, "util-b-prefer", 4, 3, now)
	seedUtilityEvidence(t, db, "util-d-low", 2, 2, now)
	seedUtilityEvidence(t, db, "util-e-detail", 4, 0, now)
	for i := 0; i < 5; i++ {
		if err := db.Observations().BumpAccess(ctx, "util-c-access"); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 6; i++ {
		if err := db.Observations().BumpAccess(ctx, "util-e-detail"); err != nil {
			t.Fatal(err)
		}
	}

	off := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock})
	if off.UtilityEnabled() {
		t.Fatal("utility must default off")
	}
	offRes, err := off.Search(ctx, memory.SearchInput{Query: "utilityprobe", Project: "proj", AgentID: "bot-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(offRes) != 5 {
		t.Fatalf("off results=%d want 5", len(offRes))
	}
	for _, hit := range offRes {
		if hit.UtilityFactor != 0 {
			t.Fatalf("off hit has utility factor: %+v", hit)
		}
	}
	offScores := map[string]float64{}
	for _, hit := range offRes {
		offScores[hit.Observation.ID] = hit.Score
	}
	if offScores["util-a-noise"] != offScores["util-b-prefer"] {
		t.Fatalf("fixture expects equal base scores: noise=%v prefer=%v", offScores["util-a-noise"], offScores["util-b-prefer"])
	}

	on := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock, UtilityEnabled: true})
	if !on.UtilityEnabled() {
		t.Fatal("utility_enabled not wired")
	}
	onRes, err := on.Search(ctx, memory.SearchInput{Query: "utilityprobe", Project: "proj", AgentID: "bot-a", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	onByID := map[string]memory.SearchResult{}
	for _, hit := range onRes {
		onByID[hit.Observation.ID] = hit
	}
	wantFactors := map[string]float64{
		"util-a-noise":  0.975,
		"util-b-prefer": 1.0375,
		"util-c-access": 1.0, // access_count alone is low-exposure neutral, no double reward
		"util-d-low":    1.0,
		"util-e-detail": 1.0, // get_many detail read neutral, no second access bonus
	}
	for id, want := range wantFactors {
		hit, ok := onByID[id]
		if !ok {
			t.Fatalf("on results missing %s: %+v", id, onRes)
		}
		if math.Abs(hit.UtilityFactor-want) > 1e-9 {
			t.Fatalf("%s utility factor=%v want %v", id, hit.UtilityFactor, want)
		}
		if hit.UtilityFactor < memory.UtilityMinMultiplier || hit.UtilityFactor > memory.UtilityMaxMultiplier {
			t.Fatalf("%s factor outside bounds: %v", id, hit.UtilityFactor)
		}
		wantScore := math.Min(memory.ScoreCeiling, offScores[id]*want)
		if math.Abs(hit.Score-wantScore) > 1e-9 {
			t.Fatalf("%s score=%v want %v", id, hit.Score, wantScore)
		}
	}
	rank := func(id string) int {
		for i, hit := range onRes {
			if hit.Observation.ID == id {
				return i
			}
		}
		return -1
	}
	if rank("util-b-prefer") >= rank("util-a-noise") {
		t.Fatalf("prefer should outrank noise under utility: %+v", onRes)
	}
}

func TestUtilityNeverPromotesBelowLowConfidenceThreshold(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "utility-threshold.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	clock := func() time.Time { return now }
	insertUtilityObs(t, db, "threshold-hit", "thresholdprobe", "thresholdprobe body", now, 5)
	seedUtilityEvidence(t, db, "threshold-hit", 3, 3, now) // max 1.05 if applied

	baseSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock})
	base, err := baseSvc.Search(ctx, memory.SearchInput{Query: "thresholdprobe", Project: "proj", AgentID: "bot-a", Limit: 5})
	if err != nil || len(base) != 1 || base[0].Score <= 0 {
		t.Fatalf("base search=%+v err=%v", base, err)
	}
	baseScore := base[0].Score

	// Base is below the floor by 2%; a 1.05 multiplier would cross it if the
	// gate ran after the multiplier. The gate must still abstain.
	gated := memory.NewService(memory.Config{
		Store: db.Observations(), Clock: clock, UtilityEnabled: true,
		LowConfidenceThreshold: baseScore * 1.02,
	})
	out, err := gated.SearchOutcome(ctx, memory.SearchInput{Query: "thresholdprobe", Project: "proj", AgentID: "bot-a", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !out.LowConfidence || len(out.Results) != 0 || out.LowConfidenceReason != "below_threshold" {
		t.Fatalf("below-threshold record was promoted: %+v base=%v threshold=%v", out, baseScore, baseScore*1.02)
	}

	// A record that passes the gate may receive the bounded multiplier.
	passing := memory.NewService(memory.Config{
		Store: db.Observations(), Clock: clock, UtilityEnabled: true,
		LowConfidenceThreshold: baseScore * 0.99,
	})
	out, err = passing.SearchOutcome(ctx, memory.SearchInput{Query: "thresholdprobe", Project: "proj", AgentID: "bot-a", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 || math.Abs(out.Results[0].UtilityFactor-1.05) > 1e-9 {
		t.Fatalf("passing record should get bounded factor: %+v", out)
	}
}

func TestSharedReadWithUtilityEnabledDoesNotWriteAuthorStats(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "utility-shared.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	authorSvc := memory.NewService(memory.Config{Store: db.Observations()})
	saved, err := authorSvc.Save(ctx, memory.SaveInput{
		AgentID: "bot-a", Project: "proj", Title: "shared utility rule",
		Content: "sharedutilityrule formal knowledge", Type: memory.TypePattern,
		SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	id := saved.Observation.ID
	before := map[string]int{}
	for _, table := range []string{"injections", "delivery_events", "observation_links", "observation_cues"} {
		var n int
		if err := db.SQL().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		before[table] = n
	}
	shared := memory.NewService(memory.Config{Store: db.Observations(), UtilityEnabled: true})
	sharedCtx := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	hits, err := shared.Search(sharedCtx, memory.SearchInput{Query: "sharedutilityrule", Project: "proj", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Observation.ID != id {
		t.Fatalf("shared utility search=%+v", hits)
	}
	batch, err := shared.GetMany(sharedCtx, memory.GetManyInput{IDs: []string{id}, Project: "proj"})
	if err != nil || len(batch.Items) != 1 || batch.Items[0].Status != memory.ReadOK {
		t.Fatalf("shared get_many=%+v err=%v", batch, err)
	}
	var accessCount int
	if err := db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, id).Scan(&accessCount); err != nil {
		t.Fatal(err)
	}
	if accessCount != 0 {
		t.Fatalf("shared utility reads mutated author access_count=%d", accessCount)
	}
	for _, table := range []string{"injections", "delivery_events", "observation_links", "observation_cues"} {
		var n int
		if err := db.SQL().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != before[table] {
			t.Fatalf("shared utility reads wrote %s: before=%d after=%d", table, before[table], n)
		}
	}
}
