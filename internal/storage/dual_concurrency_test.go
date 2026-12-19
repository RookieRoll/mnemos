package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestDualScopedEvent32ConcurrentAndRollback(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := db.sql.ExecContext(ctx, `CREATE TABLE fixture_mutations(value TEXT NOT NULL)`); err != nil {
		t.Fatalf("fixture table: %v", err)
	}
	event := ScopedEvent{Domain: "observation.save", SubjectID: "agent-a", ProjectID: "project-a", Key: "event-32", PayloadHash: "hash-32"}
	var calls atomic.Int32
	var firstCount, replayCount atomic.Int32
	var wg sync.WaitGroup
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result, replayed, err := db.ApplyScopedEvent(ctx, event, func(tx *sql.Tx) (string, error) {
				calls.Add(1)
				if _, err := tx.ExecContext(ctx, `INSERT INTO fixture_mutations(value) VALUES (?)`, "saved"); err != nil {
					return "", err
				}
				return `{"id":"fixture-1"}`, nil
			})
			if err != nil {
				errs <- err
				return
			}
			if result != `{"id":"fixture-1"}` {
				errs <- errors.New("unexpected result " + result)
				return
			}
			if replayed {
				replayCount.Add(1)
			} else {
				firstCount.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent apply error: %v", err)
	}
	if calls.Load() != 1 || firstCount.Load() != 1 || replayCount.Load() != 31 {
		t.Fatalf("calls=%d first=%d replay=%d", calls.Load(), firstCount.Load(), replayCount.Load())
	}
	t.Logf("backend=%s concurrent=32 apply_calls=%d first=%d replayed=%d", b.kind, calls.Load(), firstCount.Load(), replayCount.Load())
	var rows, receipts int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_mutations`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("mutation rows=%d err=%v", rows, err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("receipt rows=%d err=%v", receipts, err)
	}
	// Same key with different payload conflicts.
	conflict := event
	conflict.PayloadHash = "hash-other"
	if _, _, err := db.ApplyScopedEvent(ctx, conflict, func(tx *sql.Tx) (string, error) {
		t.Fatal("conflict must not invoke apply")
		return "", nil
	}); !errors.Is(err, ErrScopedEventConflict) {
		t.Fatalf("conflict err=%v", err)
	}
	// Rollback leaves neither mutation nor receipt.
	rollback := event
	rollback.Key = "event-rollback"
	rollback.PayloadHash = "hash-rollback"
	if _, _, err := db.ApplyScopedEvent(ctx, rollback, func(tx *sql.Tx) (string, error) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO fixture_mutations(value) VALUES (?)`, "rolled"); err != nil {
			return "", err
		}
		return "", errors.New("injected failure")
	}); err == nil {
		t.Fatal("expected rollback error")
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_mutations WHERE value='rolled'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rolled rows=%d err=%v", rows, err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts WHERE event_key='event-rollback'`).Scan(&receipts); err != nil || receipts != 0 {
		t.Fatalf("rollback receipts=%d err=%v", receipts, err)
	}
	t.Logf("backend=%s same_key_other_payload=conflict rollback_rows=0 rollback_receipts=0", b.kind)
}

func TestDualObservationSaveEvent32Concurrent(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clock := time.Date(2026, 12, 19, 12, 0, 0, 987654321, time.UTC)
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return clock }})
	var wg sync.WaitGroup
	var first, replay atomic.Int32
	ids := make(chan string, 32)
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := svc.Save(ctx, memory.SaveInput{
				AgentID: "agent-a", Project: "proj", Title: "concurrent event",
				Content: "same payload body", Type: memory.TypeDecision, EventKey: "save-event-32",
			})
			if err != nil {
				errs <- err
				return
			}
			ids <- res.Observation.ID
			if res.Replayed {
				replay.Add(1)
			} else {
				first.Add(1)
			}
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("save error: %v", err)
	}
	var firstID string
	countIDs := 0
	for id := range ids {
		if firstID == "" {
			firstID = id
		} else if id != firstID {
			t.Fatalf("different observation ids: %s vs %s", firstID, id)
		}
		countIDs++
	}
	if countIDs != 32 || first.Load() != 1 || replay.Load() != 31 {
		t.Fatalf("ids=%d first=%d replay=%d", countIDs, first.Load(), replay.Load())
	}
	var obsCount, receipts int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&obsCount); err != nil || obsCount != 1 {
		t.Fatalf("observations=%d err=%v", obsCount, err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil || receipts != 1 {
		t.Fatalf("receipts=%d err=%v", receipts, err)
	}
	t.Logf("backend=%s save_event_concurrent=32 ids=32 first=%d replayed=%d observations=1 receipts=1", b.kind, first.Load(), replay.Load())
}

func TestDualObservationSaveDedupScopeRaceDifferentAndNoKeys(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clock := time.Date(2026, 12, 19, 12, 0, 0, 123456000, time.UTC)
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return clock }})
	const total = 32
	var wg sync.WaitGroup
	var first, deduped atomic.Int32
	ids := make(chan string, total)
	errs := make(chan error, total)
	for i := 0; i < total; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			key := ""
			if i%2 == 0 {
				key = fmt.Sprintf("dedup-race-evt-%d", i)
			}
			res, err := svc.Save(ctx, memory.SaveInput{
				AgentID: "agent-a", Project: "proj", Title: "dedup scope race",
				Content: "same fact body with no key and different event keys", Type: memory.TypeDecision, EventKey: key,
			})
			if err != nil {
				errs <- err
				return
			}
			ids <- res.Observation.ID
			if res.Deduped {
				deduped.Add(1)
			} else {
				first.Add(1)
			}
		}(i)
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatalf("dedup race save error: %v", err)
	}
	var firstID string
	count := 0
	for id := range ids {
		if firstID == "" {
			firstID = id
		} else if id != firstID {
			t.Fatalf("dedup race split observation ids: %s vs %s", firstID, id)
		}
		count++
	}
	if count != total || first.Load() != 1 || deduped.Load() != total-1 {
		t.Fatalf("dedup race ids=%d first=%d deduped=%d", count, first.Load(), deduped.Load())
	}
	var obsCount, receipts int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&obsCount); err != nil || obsCount != 1 {
		t.Fatalf("dedup race observations=%d err=%v", obsCount, err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil || receipts != total/2 {
		t.Fatalf("dedup race receipts=%d want=%d err=%v", receipts, total/2, err)
	}
	t.Logf("backend=%s dedup_scope_race concurrent=%d different_event_keys=%d no_key=%d ids=1 observations=1 receipts=%d first=%d deduped=%d", b.kind, total, total/2, total/2, receipts, first.Load(), deduped.Load())
}

func TestDualContinuityConcurrentOpenAndCheckpoint(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	clock := time.Date(2026, 12, 19, 12, 34, 56, 987654321, time.UTC)
	now := func() time.Time { return clock }
	svc := continuity.New(continuity.Config{Store: db.Continuity(), Now: now})
	root := t.TempDir()
	expectedTime := clock
	if b.kind == driverPostgres {
		expectedTime = clock.Truncate(time.Microsecond)
	}

	// Concurrent first open of the same start key: one applied, rest replay.
	var wg sync.WaitGroup
	results := make(chan *continuity.OpenResult, 8)
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := svc.Open(ctx, continuity.OpenInput{
				ProtocolVersion: 1, WorkspaceRoot: root, CWD: root,
				AgentID: "alice", HarnessKind: "pi", StartKey: "concurrent-start", Project: "proj",
			})
			if err != nil {
				errs <- err
				return
			}
			results <- res
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		t.Fatalf("continuity open error: %v", err)
	}
	var sessionID string
	applied, replayed := 0, 0
	for res := range results {
		if res.Status == "applied" {
			applied++
		} else if res.Status == "replayed" {
			replayed++
		}
		if sessionID == "" {
			sessionID = res.SessionID
		} else if res.SessionID != sessionID {
			t.Fatalf("open split session ids: %s vs %s", sessionID, res.SessionID)
		}
		if !res.StartedAt.UTC().Equal(expectedTime) {
			t.Fatalf("started_at precision mismatch: %v", res.StartedAt.UTC())
		}
	}
	if applied != 1 || replayed != 7 {
		t.Fatalf("open applied=%d replayed=%d", applied, replayed)
	}
	t.Logf("backend=%s concurrent_open=8 applied=%d replayed=%d bindings=1", b.kind, applied, replayed)
	var bindings int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_continuity_bindings`).Scan(&bindings); err != nil || bindings != 1 {
		t.Fatalf("bindings=%d err=%v", bindings, err)
	}

	// Concurrent first checkpoint at expected_revision=0: one wins, others conflict.
	zero := int64(0)
	type outcome struct {
		res *continuity.CheckpointResult
		err error
	}
	outcomes := make(chan outcome, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			reqID := "ckpt-req-" + string(rune('a'+i))
			res, err := svc.Checkpoint(ctx, continuity.CheckpointInput{
				ProtocolVersion: 1, WorkspaceRoot: root, CWD: root, AgentID: "alice", SessionID: sessionID,
				Action: "save", ExpectedRevision: &zero, RequestID: reqID,
				Visibility: "owner", Payload: &continuity.Payload{Task: "t", State: "active", Summary: "summary-" + reqID},
			})
			outcomes <- outcome{res, err}
		}(i)
	}
	wg.Wait()
	close(outcomes)
	wins := 0
	var winnerReq string
	var winnerRes *continuity.CheckpointResult
	for out := range outcomes {
		if out.err == nil {
			wins++
			winnerRes = out.res
			if out.res.Revision != 1 || out.res.Status != "applied" {
				t.Fatalf("winner result=%+v", out.res)
			}
		} else if !errors.Is(out.err, continuity.ErrConflict) {
			t.Fatalf("loser err=%v, want conflict", out.err)
		}
	}
	if wins != 1 {
		t.Fatalf("checkpoint wins=%d, want 1", wins)
	}
	t.Logf("backend=%s concurrent_checkpoint=8 expected_revision=0 wins=%d conflicts=%d", b.kind, wins, 8-wins)
	// Replay the winning request: identify by trying each request ID; exactly the winner replays.
	for i := 0; i < 8; i++ {
		reqID := "ckpt-req-" + string(rune('a'+i))
		replayRes, err := svc.Checkpoint(ctx, continuity.CheckpointInput{
			ProtocolVersion: 1, WorkspaceRoot: root, CWD: root, AgentID: "alice", SessionID: sessionID,
			Action: "save", ExpectedRevision: &zero, RequestID: reqID,
			Visibility: "owner", Payload: &continuity.Payload{Task: "t", State: "active", Summary: "summary-" + reqID},
		})
		if err == nil {
			winnerReq = reqID
			if replayRes.Status != "replayed" || replayRes.Revision != 1 || !replayRes.UpdatedAt.Equal(winnerRes.UpdatedAt) {
				t.Fatalf("replay result=%+v vs winner %+v", replayRes, winnerRes)
			}
			break
		}
	}
	if winnerReq == "" {
		t.Fatal("winning checkpoint request did not replay")
	}
	// Stale expected_revision conflict.
	staleRes, err := svc.Checkpoint(ctx, continuity.CheckpointInput{
		ProtocolVersion: 1, WorkspaceRoot: root, CWD: root, AgentID: "alice", SessionID: sessionID,
		Action: "save", ExpectedRevision: &zero, RequestID: "stale-new",
		Payload: &continuity.Payload{Task: "t", State: "active", Summary: "stale"},
	})
	if err == nil || !errors.Is(err, continuity.ErrConflict) {
		t.Fatalf("stale checkpoint res=%+v err=%v", staleRes, err)
	}
	// Next revision succeeds and uses microsecond-aligned timestamp.
	one := int64(1)
	next, err := svc.Checkpoint(ctx, continuity.CheckpointInput{
		ProtocolVersion: 1, WorkspaceRoot: root, CWD: root, AgentID: "alice", SessionID: sessionID,
		Action: "save", ExpectedRevision: &one, RequestID: "next-1", Visibility: "workspace",
		Payload: &continuity.Payload{Task: "t", State: "active", Summary: "v2"},
	})
	if err != nil || next.Revision != 2 || !next.UpdatedAt.Equal(expectedTime) {
		t.Fatalf("next checkpoint=%+v err=%v", next, err)
	}
	t.Logf("backend=%s winner_replay=replayed/rev1 stale_expected_revision=conflict next_revision=%d time_precision_ok=true", b.kind, next.Revision)
}
