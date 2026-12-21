package memory_test

import (
	"context"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestSaveConflictHintsAreAdvisoryAndSameAuthorFirst(t *testing.T) {
	ctx := context.Background()
	svc, db, _ := readingFixture(t)

	base := memory.SaveInput{
		Project: "proj", TopicKey: "auth-mode", Type: memory.TypeDecision,
		SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	}
	ctxA := access.WithFixedScope(ctx, "bot-a", "proj")
	ctxBShared := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	ctxBPlain := access.WithFixedScope(ctx, "bot-b", "proj")

	first := base
	first.AgentID, first.Title, first.Content = "bot-a", "JWT auth", "启用 JWT 鉴权"
	savedA, err := svc.Save(ctxA, first)
	if err != nil {
		t.Fatal(err)
	}

	second := base
	second.AgentID, second.Title, second.Content = "bot-b", "JWT auth reversal", "禁用 JWT 鉴权"
	savedB, err := svc.Save(ctxBShared, second)
	if err != nil {
		t.Fatal(err)
	}
	if len(savedB.ConflictHints) != 1 {
		t.Fatalf("cross-author hint count=%d want 1: %+v", len(savedB.ConflictHints), savedB.ConflictHints)
	}
	hint := savedB.ConflictHints[0]
	if hint.ID != savedA.Observation.ID || hint.AgentID != "bot-a" || hint.Reason != "cross_author_same_topic_opposite_polarity" {
		t.Fatalf("unexpected cross-author hint: %+v", hint)
	}
	// Hints must never invalidate or replace the earlier record.
	old, err := svc.Get(ctxA, savedA.Observation.ID)
	if err != nil || old.InvalidatedAt != nil || !old.Live(timeNow(old)) {
		t.Fatalf("hint mutated earlier record: %+v err=%v", old, err)
	}

	// Without the shared-read marker, cross-author rows stay invisible as hints.
	plain := base
	plain.AgentID, plain.Title, plain.Content = "bot-b", "private topic note", "保留 JWT 鉴权"
	plainSaved, err := svc.Save(ctxBPlain, plain)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range plainSaved.ConflictHints {
		if h.AgentID == "bot-a" {
			t.Fatalf("non-sharing fixed save leaked cross-author hint: %+v", h)
		}
	}

	// Same-author candidates are prioritized and bounded.
	for i := 0; i < 5; i++ {
		in := base
		in.AgentID = "bot-b"
		in.Title = "same author " + string(rune('a'+i))
		in.Content = "same author body " + string(rune('a'+i))
		if _, err := svc.Save(ctxBShared, in); err != nil {
			t.Fatal(err)
		}
	}
	more := base
	more.AgentID, more.Title, more.Content = "bot-b", "same author newest", "same author newest body"
	got, err := svc.Save(ctxBShared, more)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.ConflictHints) != 5 {
		t.Fatalf("hint limit=%d want 5", len(got.ConflictHints))
	}
	for _, h := range got.ConflictHints {
		if h.AgentID != "bot-b" || h.ID == "" || h.Reason == "" {
			t.Fatalf("same-author priority not preserved: %+v", got.ConflictHints)
		}
	}
	var rows int
	if err := db.SQL().QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&rows); err != nil || rows != 9 {
		t.Fatalf("hint path changed row count=%d err=%v", rows, err)
	}
}

func timeNow(o *memory.Observation) time.Time { return o.CreatedAt.Add(1) }
