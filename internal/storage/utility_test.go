package storage

import (
	"context"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestUtilityEvidenceAggregatesExistingRowsAcrossBackends(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	insert := func(id string) {
		t.Helper()
		o := &memory.Observation{
			ID: id, AgentID: "bot-a", Project: "proj", Title: "utility " + id, Content: "utility body " + id,
			Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	insert("util-old")
	insert("util-new")
	events := make([]injection.Event, 0, 3)
	for i := 0; i < 3; i++ {
		events = append(events, injection.Event{
			ID: "util-inj-" + string(rune('a'+i)), Kind: injection.KindObservation, RefID: "util-old",
			Channel: injection.ChannelContext, AgentID: "bot-a", Project: "proj", CreatedAt: now,
		})
	}
	if err := db.Injections().Record(ctx, events); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Deliveries().RecordDecision(ctx, delivery.Decision{
			ID: "util-dec-" + string(rune('a'+i)), CreatedAt: now, Channel: "prompt_hook",
			AgentID: "bot-a", Project: "proj", Arm: "push", PolicyVersion: "v1",
			CandidateIDs: []string{"util-old"}, SelectedIDs: []string{"util-old"}, Chars: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if err := db.Observations().BumpAccess(ctx, "util-old"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Observations().Link(ctx, "util-new", "util-old", memory.LinkSupersedes); err != nil {
		t.Fatal(err)
	}
	reader, ok := db.Observations().(memory.UtilityReader)
	if !ok {
		t.Fatal("observations store does not implement memory.UtilityReader")
	}
	got, err := reader.UtilityEvidence(ctx, []string{"util-old", "util-new"})
	if err != nil {
		t.Fatal(err)
	}
	old := got["util-old"]
	if old.Exposures != 3 || old.Selections != 2 || old.DetailReads != 2 || !old.Superseded {
		t.Fatalf("old evidence=%+v want exposures=3 selections=2 detail=2 superseded=true", old)
	}
	if memory.UtilityMultiplier(old) != 1.0 {
		t.Fatalf("superseded old version must be neutral, got %v", memory.UtilityMultiplier(old))
	}
	newEv := got["util-new"]
	if newEv != (memory.UtilityEvidence{}) {
		t.Fatalf("new evidence=%+v want zero", newEv)
	}
	var access int
	if err := db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, "util-old").Scan(&access); err != nil {
		t.Fatal(err)
	}
	if access != 5 {
		t.Fatalf("UtilityEvidence mutated access_count=%d", access)
	}
}
