package memory_test

import (
	"context"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestReplacementEventKeyReplayIsIdempotentAndKeepsTarget(t *testing.T) {
	svc, db, now := readingFixture(t)
	ctx := context.Background()

	oldIn := evolutionInput("old target")
	oldIn.EventKey = "evt-old-save"
	oldIn.SourceKind, oldIn.TrustTier = memory.SourceUser, memory.TrustCurated
	old, err := svc.Save(ctx, oldIn)
	if err != nil {
		t.Fatal(err)
	}

	nextIn := evolutionInput("new version")
	nextIn.EventKey = "evt-replace-1"
	nextIn.ReplacesID = old.Observation.ID
	nextIn.SourceKind, nextIn.TrustTier = memory.SourceUser, memory.TrustCurated
	next, err := svc.Save(ctx, nextIn)
	if err != nil {
		t.Fatal(err)
	}
	oldAfter, err := svc.Get(ctx, old.Observation.ID)
	if err != nil || oldAfter.InvalidatedAt == nil || !oldAfter.InvalidatedAt.Equal(now) {
		t.Fatalf("old target not invalidated once at now: %+v err=%v", oldAfter, err)
	}
	nextAfter, err := svc.Get(ctx, next.Observation.ID)
	if err != nil || !nextAfter.Live(now) || nextAfter.InvalidatedAt != nil {
		t.Fatalf("new version not live: %+v err=%v", nextAfter, err)
	}
	invalidatedAt := *oldAfter.InvalidatedAt

	// Replaying the replacement key returns the original successor without
	// re-invalidating or switching targets.
	replay, err := svc.Save(ctx, nextIn)
	if err != nil || !replay.Replayed || replay.Observation.ID != next.Observation.ID {
		t.Fatalf("replacement replay failed: %+v err=%v", replay, err)
	}
	// Replaying the original save key after replacement also stays idempotent.
	oldReplay, err := svc.Save(ctx, oldIn)
	if err != nil || !oldReplay.Replayed || oldReplay.Observation.ID != old.Observation.ID {
		t.Fatalf("old event_key replay failed: %+v err=%v", oldReplay, err)
	}
	oldFinal, _ := svc.Get(ctx, old.Observation.ID)
	if oldFinal.InvalidatedAt == nil || !oldFinal.InvalidatedAt.Equal(invalidatedAt) {
		t.Fatalf("replay changed invalidation timestamp: %v -> %v", invalidatedAt, oldFinal.InvalidatedAt)
	}
	nextFinal, _ := svc.Get(ctx, next.Observation.ID)
	if nextFinal.InvalidatedAt != nil {
		t.Fatalf("replay invalidated the successor: %+v", nextFinal)
	}
	var observations, links int
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&observations); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM observation_links WHERE link_type='supersedes'`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if observations != 2 || links != 1 {
		t.Fatalf("replay duplicated state: observations=%d links=%d", observations, links)
	}

	// Same event key with a different payload must conflict and leave state intact.
	changed := nextIn
	changed.Title = "different replacement payload"
	changed.Content = "different replacement body"
	if _, err := svc.Save(ctx, changed); err == nil || !strings.Contains(strings.ToLower(err.Error()), "conflict") {
		t.Fatalf("same replacement key with different payload = %v, want conflict", err)
	}
	oldChanged := oldIn
	oldChanged.Content = "changed old payload"
	if _, err := svc.Save(ctx, oldChanged); err == nil || !strings.Contains(strings.ToLower(err.Error()), "conflict") {
		t.Fatalf("old key with different payload = %v, want conflict", err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&observations); err != nil || observations != 2 {
		t.Fatalf("conflicting replays wrote rows=%d err=%v", observations, err)
	}
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM observation_links WHERE link_type='supersedes'`).Scan(&links); err != nil || links != 1 {
		t.Fatalf("conflicting replays changed links=%d err=%v", links, err)
	}
}
