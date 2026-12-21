package storage

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// TestDualConcurrentReplacementOnlyOneWins exercises explicit replaces_id on
// the active backend (SQLite in the normal suite, PostgreSQL when
// MNEMOS_PG_TEST_DSN is set). One writer omits topic_key while the other names
// the target topic explicitly, so only a target-scoped advisory lock can
// serialize them on PostgreSQL.
func TestDualConcurrentReplacementOnlyOneWins(t *testing.T) {
	b := newDualBackend(t)
	ctx := context.Background()
	dbA := b.open()
	dbB := b.open()
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	one := memory.NewService(memory.Config{Store: dbA.Observations(), Clock: clock})
	two := memory.NewService(memory.Config{Store: dbB.Observations(), Clock: clock})
	base := memory.SaveInput{
		AgentID: "bot-a", Project: "proj", Type: memory.TypeDecision,
		SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	}
	oldIn := base
	oldIn.Title, oldIn.Content, oldIn.TopicKey = "replacement target", "old rule", "rules"
	old, err := one.Save(ctx, oldIn)
	if err != nil {
		t.Fatal(err)
	}

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i, svc := range []*memory.Service{one, two} {
		wg.Add(1)
		go func(i int, svc *memory.Service) {
			defer wg.Done()
			<-start
			in := base
			in.Title = []string{"writer one", "writer two"}[i]
			in.Content = []string{"replacement body one", "replacement body two"}[i]
			in.ReplacesID = old.Observation.ID
			if i == 0 {
				in.TopicKey = "rules"
			}
			_, err := svc.Save(ctx, in)
			errs <- err
		}(i, svc)
	}
	close(start)
	wg.Wait()
	close(errs)
	success, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			success++
		} else if errors.Is(err, memory.ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected concurrent replacement error: %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("success=%d conflicts=%d want 1/1", success, conflicts)
	}
	var observations, links int
	if err := dbA.SQL().QueryRow(`SELECT COUNT(*) FROM observations`).Scan(&observations); err != nil {
		t.Fatal(err)
	}
	if err := dbA.SQL().QueryRow(`SELECT COUNT(*) FROM observation_links WHERE link_type='supersedes'`).Scan(&links); err != nil {
		t.Fatal(err)
	}
	if observations != 2 || links != 1 {
		t.Fatalf("losing writer left partial state: observations=%d links=%d", observations, links)
	}
	target, err := one.Get(ctx, old.Observation.ID)
	if err != nil || target.InvalidatedAt == nil {
		t.Fatalf("target not invalidated exactly once: %+v err=%v", target, err)
	}
}
