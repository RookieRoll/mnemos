package storage

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/session"
)

type raceClock struct {
	mu        sync.Mutex
	t         time.Time
	first     chan struct{}
	firstOnce sync.Once
}

func (c *raceClock) Now() time.Time {
	c.mu.Lock()
	t := c.t
	c.mu.Unlock()
	if c.first != nil {
		c.firstOnce.Do(func() { close(c.first) })
	}
	return t
}

func (c *raceClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// gatedObservationStore pauses one SaveEvolution call after memory.Service has
// captured its entry time but before the storage transaction starts.
type gatedObservationStore struct {
	memory.Store
	memory.EvolutionStore
	before func()
}

func (g *gatedObservationStore) SaveEvolution(ctx context.Context, in memory.EvolutionSave) (*memory.SaveResult, error) {
	if g.before != nil {
		g.before()
	}
	return g.EvolutionStore.SaveEvolution(ctx, in)
}

type interleavedOutcome struct {
	kind       driverKind
	db         *DB
	clock      *raceClock
	aRes, bRes *memory.SaveResult
	t0, t1, t2 time.Time
}

// runInterleavedSave deterministically orders A's clock read, the gate pause,
// B's later save, a clock advance, and finally A entering storage.
func runInterleavedSave(t *testing.T, window *time.Duration, t0, t1, t2 time.Time, seed func(*DB), aIn memory.SaveInput, bIn *memory.SaveInput) interleavedOutcome {
	t.Helper()
	b := newDualBackend(t)
	db := b.open()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if seed != nil {
		seed(db)
	}
	clock := &raceClock{}
	clock.Set(t0)
	base := db.Observations()
	evo, ok := base.(memory.EvolutionStore)
	if !ok {
		t.Fatal("observation store does not implement EvolutionStore")
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseGate := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseGate)
	gated := &gatedObservationStore{
		Store:          base,
		EvolutionStore: evo,
		before: func() {
			entered <- struct{}{}
			<-release
		},
	}
	aSvc := memory.NewService(memory.Config{Store: gated, Clock: clock.Now, NearDupWindow: window})
	aCh := make(chan struct {
		res *memory.SaveResult
		err error
	}, 1)
	go func() {
		res, err := aSvc.Save(ctx, aIn)
		aCh <- struct {
			res *memory.SaveResult
			err error
		}{res, err}
	}()
	select {
	case <-entered:
	case out := <-aCh:
		if out.err != nil {
			t.Fatalf("backend=%s A returned before gate: %v", b.kind, out.err)
		}
		t.Fatalf("backend=%s A returned before gate: %+v", b.kind, out.res)
	case <-time.After(10 * time.Second):
		t.Fatalf("backend=%s timed out waiting for A entry", b.kind)
	}
	clock.Set(t1)
	var bRes *memory.SaveResult
	if bIn != nil {
		bSvc := memory.NewService(memory.Config{Store: base, Clock: clock.Now, NearDupWindow: window})
		var err error
		bRes, err = bSvc.Save(ctx, *bIn)
		if err != nil {
			t.Fatalf("backend=%s B save: %v", b.kind, err)
		}
	}
	clock.Set(t2)
	releaseGate()
	var aOut struct {
		res *memory.SaveResult
		err error
	}
	select {
	case aOut = <-aCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("backend=%s timed out waiting for A completion", b.kind)
	}
	if aOut.err != nil {
		t.Fatalf("backend=%s A save: %v", b.kind, aOut.err)
	}
	return interleavedOutcome{kind: b.kind, db: db, clock: clock, aRes: aOut.res, bRes: bRes, t0: t0, t1: t1, t2: t2}
}

func observationSnapshot(t *testing.T, db *DB) map[string]memory.Observation {
	t.Helper()
	rows, err := db.Observations().Export(context.Background())
	if err != nil {
		t.Fatalf("export observations: %v", err)
	}
	out := make(map[string]memory.Observation, len(rows))
	for _, o := range rows {
		out[o.ID] = o
	}
	return out
}

func rowCount(t *testing.T, db *DB, table string) int {
	t.Helper()
	var n int
	if err := db.sql.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestDualSaveDedupUsesPostLockClock(t *testing.T) {
	base := time.Date(2026, 12, 19, 20, 0, 0, 0, time.UTC)
	day24 := 24 * time.Hour

	t.Run("exact_go_future_visibility_and_forward_touch", func(t *testing.T) {
		t0 := base
		t1 := t0.Add(time.Minute)
		t2 := t0.Add(2 * time.Minute)
		in := memory.SaveInput{Title: "exact future visibility", Content: "same exact body", Type: memory.TypePattern, Project: "proj"}
		out := runInterleavedSave(t, nil, t0, t1, t2, nil, in, &in)
		if out.bRes.Deduped {
			t.Fatalf("backend=%s B should insert first: %+v", out.kind, out.bRes)
		}
		if !out.aRes.Deduped || out.aRes.NearDup != nil || out.aRes.Observation.ID != out.bRes.Observation.ID {
			t.Fatalf("backend=%s A did not dedup into B after refresh: a=%+v bID=%s", out.kind, out.aRes, out.bRes.Observation.ID)
		}
		rows := observationSnapshot(t, out.db)
		if len(rows) != 1 || rowCount(t, out.db, "observations") != 1 {
			t.Fatalf("backend=%s rows=%d want=1", out.kind, len(rows))
		}
		got := rows[out.bRes.Observation.ID]
		if got.LastAccessedAt == nil || !got.LastAccessedAt.Equal(t2) || got.LastAccessedAt.Before(got.CreatedAt) {
			t.Fatalf("backend=%s last_accessed=%v want=%v created=%v", out.kind, got.LastAccessedAt, t2, got.CreatedAt)
		}
		t.Logf("backend=%s scenario=exact_go_future rows=1 deduped=true last_accessed=%s created=%s forward=true", out.kind, got.LastAccessedAt.Format(time.RFC3339), got.CreatedAt.Format(time.RFC3339))
	})

	t.Run("exact_explicit_future_becomes_effective", func(t *testing.T) {
		t0 := base.Add(10 * time.Second)
		t1 := t0.Add(time.Minute)
		future := t0.Add(time.Hour)
		t2 := t0.Add(2 * time.Hour)
		inA := memory.SaveInput{Title: "explicit future effective", Content: "same future body", Type: memory.TypePattern, Project: "proj"}
		inB := inA
		inB.ValidFrom = &future
		out := runInterleavedSave(t, nil, t0, t1, t2, nil, inA, &inB)
		if !out.aRes.Deduped || out.aRes.Observation.ID != out.bRes.Observation.ID || out.aRes.NearDup != nil {
			t.Fatalf("backend=%s future-effective row not deduped after refresh: a=%+v b=%s", out.kind, out.aRes, out.bRes.Observation.ID)
		}
		rows := observationSnapshot(t, out.db)
		if len(rows) != 1 {
			t.Fatalf("backend=%s rows=%d want=1", out.kind, len(rows))
		}
		got := rows[out.bRes.Observation.ID]
		if !got.ValidFrom.Equal(future) || got.LastAccessedAt == nil || !got.LastAccessedAt.Equal(t2) || !got.LastAccessedAt.After(got.CreatedAt) {
			t.Fatalf("backend=%s valid_from=%v last_accessed=%v created=%v", out.kind, got.ValidFrom, got.LastAccessedAt, got.CreatedAt)
		}
		t.Logf("backend=%s scenario=exact_explicit_future rows=1 deduped=true valid_from_preserved=%s last_accessed=%s", out.kind, got.ValidFrom.Format(time.RFC3339), got.LastAccessedAt.Format(time.RFC3339))
	})

	t.Run("exact_sql_expiry", func(t *testing.T) {
		t0 := base.Add(20 * time.Second)
		t1 := t0.Add(time.Minute)
		t2 := t1.Add(25 * time.Hour)
		inA := memory.SaveInput{Title: "exact expiry", Content: "same expiry body", Type: memory.TypePattern, Project: "proj", TTLDays: 30}
		inB := memory.SaveInput{Title: "exact expiry", Content: "same expiry body", Type: memory.TypePattern, Project: "proj", TTLDays: 1, ValidFrom: &t0}
		out := runInterleavedSave(t, &day24, t0, t1, t2, nil, inA, &inB)
		if out.aRes.Deduped || out.aRes.Observation.ID == out.bRes.Observation.ID || out.aRes.NearDup != nil || out.aRes.NearDupHint != "" {
			t.Fatalf("backend=%s A merged with expired B: %+v bID=%s", out.kind, out.aRes, out.bRes.Observation.ID)
		}
		rows := observationSnapshot(t, out.db)
		if len(rows) != 2 || rowCount(t, out.db, "observations") != 2 {
			t.Fatalf("backend=%s rows=%d want=2", out.kind, len(rows))
		}
		oldRow := rows[out.bRes.Observation.ID]
		newRow := rows[out.aRes.Observation.ID]
		wantOldExpiry := t1.Add(24 * time.Hour)
		wantNewExpiry := t0.Add(30 * 24 * time.Hour)
		if oldRow.ExpiresAt == nil || !oldRow.ExpiresAt.Equal(wantOldExpiry) || oldRow.AccessCount != 0 || oldRow.LastAccessedAt != nil {
			t.Fatalf("backend=%s expired B modified: count=%d access=%v expires=%v", out.kind, oldRow.AccessCount, oldRow.LastAccessedAt, oldRow.ExpiresAt)
		}
		if !newRow.ValidFrom.Equal(t0) || newRow.ExpiresAt == nil || !newRow.ExpiresAt.Equal(wantNewExpiry) {
			t.Fatalf("backend=%s new row validity=%v expires=%v want from=%v expires=%v", out.kind, newRow.ValidFrom, newRow.ExpiresAt, t0, wantNewExpiry)
		}
		if newRow.CreatedAt.Before(t0) || newRow.LastAccessedAt != nil {
			t.Fatalf("backend=%s new row timestamps created=%v access=%v", out.kind, newRow.CreatedAt, newRow.LastAccessedAt)
		}
		t.Logf("backend=%s scenario=exact_sql_expiry rows=2 deduped=false expired_B_untouched=true new_expires_preserved=true", out.kind)
	})

	t.Run("exact_access_timestamp_does_not_move_backward", func(t *testing.T) {
		seedTime := base.Add(30 * time.Second)
		seedClock := &raceClock{}
		seedClock.Set(seedTime)
		in := memory.SaveInput{Title: "access monotonic", Content: "same access body", Type: memory.TypePattern, Project: "proj"}
		var seedID string
		seed := func(db *DB) {
			svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: seedClock.Now})
			res, err := svc.Save(context.Background(), in)
			if err != nil || res.Deduped {
				t.Fatalf("seed save: %+v %v", res, err)
			}
			seedID = res.Observation.ID
		}
		t0 := seedTime.Add(time.Hour)
		t1 := t0.Add(time.Hour)
		t2 := t1.Add(time.Hour)
		out := runInterleavedSave(t, nil, t0, t1, t2, seed, in, &in)
		if !out.bRes.Deduped || !out.aRes.Deduped || out.aRes.Observation.ID != seedID || out.bRes.Observation.ID != seedID {
			t.Fatalf("backend=%s dedup ids mismatch: seed=%s a=%+v b=%+v", out.kind, seedID, out.aRes, out.bRes)
		}
		rows := observationSnapshot(t, out.db)
		if len(rows) != 1 {
			t.Fatalf("backend=%s rows=%d want=1", out.kind, len(rows))
		}
		got := rows[seedID]
		if got.LastAccessedAt == nil || !got.LastAccessedAt.Equal(t2) || got.LastAccessedAt.Equal(out.t0) || got.LastAccessedAt.Before(out.t1) {
			t.Fatalf("backend=%s last_accessed=%v want=%v (B touched at %v, A stale time=%v)", out.kind, got.LastAccessedAt, t2, t1, t0)
		}
		t.Logf("backend=%s scenario=access_monotonic rows=1 B_touch=%s A_touch=%s backward=false", out.kind, t1.Format(time.RFC3339), got.LastAccessedAt.Format(time.RFC3339))
	})

	t.Run("near_normalized_window_crossed_while_waiting", func(t *testing.T) {
		t0 := base.Add(40 * time.Second)
		t1 := t0.Add(time.Hour)
		t2 := t0.Add(26 * time.Hour)
		inB := memory.SaveInput{Title: "near cross B", Content: "deploy service alpha", Type: memory.TypePattern, Project: "proj", ValidFrom: &t0}
		inA := memory.SaveInput{Title: "near cross A", Content: "deploy service alpha!", Type: memory.TypePattern, Project: "proj"}
		out := runInterleavedSave(t, &day24, t0, t1, t2, nil, inA, &inB)
		if out.aRes.Deduped || out.aRes.NearDup != nil || out.aRes.NearDupHint != out.bRes.Observation.ID || out.aRes.Observation.ID == out.bRes.Observation.ID {
			t.Fatalf("backend=%s near window crossed but A merged: %+v bID=%s", out.kind, out.aRes, out.bRes.Observation.ID)
		}
		if rows := observationSnapshot(t, out.db); len(rows) != 2 || rowCount(t, out.db, "observations") != 2 || rowCount(t, out.db, "observation_near_dups") != 0 {
			t.Fatalf("backend=%s rows=%d near_dups=%d want=2/0", out.kind, len(rows), rowCount(t, out.db, "observation_near_dups"))
		}
		rows := observationSnapshot(t, out.db)
		if rows[out.bRes.Observation.ID].LastAccessedAt != nil {
			t.Fatalf("backend=%s B was mutated by stale merge: access=%v", out.kind, rows[out.bRes.Observation.ID].LastAccessedAt)
		}
		t.Logf("backend=%s scenario=near_window_cross rows=2 near_dups=0 hint_matches_B=true merged=false", out.kind)
	})

	t.Run("near_session_title_window_crossed_while_waiting", func(t *testing.T) {
		t0 := base.Add(50 * time.Second)
		t1 := t0.Add(time.Hour)
		t2 := t0.Add(26 * time.Hour)
		sid := "clock-race-session"
		seed := func(db *DB) {
			if err := db.Sessions().Insert(context.Background(), &session.Session{
				ID: sid, AgentID: "agent-a", Project: "proj", Status: session.StatusOK, StartedAt: t0,
			}); err != nil {
				t.Fatalf("insert session: %v", err)
			}
		}
		inB := memory.SaveInput{AgentID: "agent-a", Project: "proj", SessionID: sid, Title: "session window title", Content: "bravo staging state", Type: memory.TypeContext, ValidFrom: &t0}
		inA := memory.SaveInput{AgentID: "agent-a", Project: "proj", SessionID: sid, Title: "session window title", Content: "alpha staging state", Type: memory.TypeContext}
		out := runInterleavedSave(t, &day24, t0, t1, t2, seed, inA, &inB)
		if out.aRes.Deduped || out.aRes.NearDup != nil || out.aRes.NearDupHint != "" || out.aRes.Observation.ID == out.bRes.Observation.ID {
			t.Fatalf("backend=%s session/title window crossed but A merged: %+v bID=%s", out.kind, out.aRes, out.bRes.Observation.ID)
		}
		rows := observationSnapshot(t, out.db)
		if len(rows) != 2 || rowCount(t, out.db, "observation_near_dups") != 0 {
			t.Fatalf("backend=%s rows=%d near_dups=%d want=2/0", out.kind, len(rows), rowCount(t, out.db, "observation_near_dups"))
		}
		if rows[out.bRes.Observation.ID].LastAccessedAt != nil {
			t.Fatalf("backend=%s B was mutated by stale merge: access=%v", out.kind, rows[out.bRes.Observation.ID].LastAccessedAt)
		}
		t.Logf("backend=%s scenario=near_session_title_window_cross rows=2 near_dups=0 merged=false", out.kind)
	})

	t.Run("explicit_future_validity_preserved", func(t *testing.T) {
		t0 := base.Add(60 * time.Second)
		future := t0.Add(2 * time.Hour)
		until := t0.Add(10 * time.Hour)
		t2 := t0.Add(5 * time.Hour)
		in := memory.SaveInput{Title: "explicit future preserved", Content: "explicit future body", Type: memory.TypePattern, Project: "proj", ValidFrom: &future, ValidUntil: &until}
		out := runInterleavedSave(t, nil, t0, t0.Add(time.Minute), t2, nil, in, nil)
		if out.aRes.Deduped {
			t.Fatalf("backend=%s fresh explicit-future save unexpectedly deduped: %+v", out.kind, out.aRes)
		}
		rows := observationSnapshot(t, out.db)
		if len(rows) != 1 {
			t.Fatalf("backend=%s rows=%d want=1", out.kind, len(rows))
		}
		got := rows[out.aRes.Observation.ID]
		if !got.CreatedAt.Equal(t0) || !got.ValidFrom.Equal(future) || got.ValidUntil == nil || !got.ValidUntil.Equal(until) {
			t.Fatalf("backend=%s created=%v valid_from=%v valid_until=%v", out.kind, got.CreatedAt, got.ValidFrom, got.ValidUntil)
		}
		retrySvc := memory.NewService(memory.Config{Store: out.db.Observations(), Clock: out.clock.Now})
		retry, err := retrySvc.Save(context.Background(), in)
		if err != nil || !retry.Deduped || retry.Observation.ID != out.aRes.Observation.ID {
			t.Fatalf("backend=%s explicit validity retry failed: %+v %v", out.kind, retry, err)
		}
		got = observationSnapshot(t, out.db)[out.aRes.Observation.ID]
		if !got.ValidFrom.Equal(future) || got.ValidUntil == nil || !got.ValidUntil.Equal(until) || got.LastAccessedAt == nil || !got.LastAccessedAt.Equal(t2) {
			t.Fatalf("backend=%s preserved validity changed after retry: from=%v until=%v access=%v", out.kind, got.ValidFrom, got.ValidUntil, got.LastAccessedAt)
		}
		t.Logf("backend=%s scenario=explicit_future_preserved rows=1 created_original=%s valid_from=%s valid_until=%s retry_deduped=true", out.kind, got.CreatedAt.Format(time.RFC3339), got.ValidFrom.Format(time.RFC3339), got.ValidUntil.Format(time.RFC3339))
	})
}

func TestDualSaveReplayPreservesOriginalTime(t *testing.T) {
	base := time.Date(2026, 12, 19, 20, 30, 0, 0, time.UTC)
	b := newDualBackend(t)
	db := b.open()
	clock := &raceClock{}
	clock.Set(base)
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock.Now})
	in := memory.SaveInput{AgentID: "agent-a", Project: "proj", Title: "replay keeps time", Content: "replay original clock body", Type: memory.TypePattern, EventKey: "replay-clock-event"}
	first, err := svc.Save(context.Background(), in)
	if err != nil || first.Replayed || first.Deduped {
		t.Fatalf("backend=%s first save: %+v %v", b.kind, first, err)
	}
	if !first.Observation.CreatedAt.Equal(base) || !first.Observation.ValidFrom.Equal(base) {
		t.Fatalf("backend=%s first createdAt=%v validFrom=%v", b.kind, first.Observation.CreatedAt, first.Observation.ValidFrom)
	}
	later := base.Add(48 * time.Hour)
	clock.Set(later)
	replay, err := svc.Save(context.Background(), in)
	if err != nil || !replay.Replayed || replay.Observation.ID != first.Observation.ID {
		t.Fatalf("backend=%s replay: %+v %v", b.kind, replay, err)
	}
	if !reflect.DeepEqual(replay.Observation, first.Observation) {
		t.Fatalf("backend=%s replay observation changed: first=%+v replay=%+v", b.kind, first.Observation, replay.Observation)
	}
	if rowCount(t, db, "observations") != 1 || rowCount(t, db, "scoped_event_receipts") != 1 {
		t.Fatalf("backend=%s replay duplicated rows", b.kind)
	}
	got := observationSnapshot(t, db)[first.Observation.ID]
	if got.AccessCount != 0 || got.LastAccessedAt != nil || !got.CreatedAt.Equal(base) || !got.ValidFrom.Equal(base) {
		t.Fatalf("backend=%s replay mutated stored row: count=%d access=%v created=%v", b.kind, got.AccessCount, got.LastAccessedAt, got.CreatedAt)
	}
	t.Logf("backend=%s scenario=replay_preserved rows=1 receipts=1 replayed=true created_at=%s access_unchanged=true", b.kind, got.CreatedAt.Format(time.RFC3339))
}

func TestDualSaveClockResampledAfterLockWait(t *testing.T) {
	base := time.Date(2026, 12, 19, 20, 45, 0, 0, time.UTC)
	t0 := base
	t1 := t0.Add(time.Minute)
	t2 := t0.Add(2 * time.Minute)
	inA := memory.SaveInput{AgentID: "agent-a", Project: "proj", Title: "lock wait clock", Content: "same body behind lock wait", Type: memory.TypePattern, EventKey: "lock-wait-clock-event"}
	inB := inA
	inB.EventKey = ""

	for {
		b := newDualBackend(t)
		if b.kind == driverSQLite {
			out := runInterleavedSave(t, nil, t0, t1, t2, nil, inA, &inB)
			if !out.aRes.Deduped || out.aRes.Observation.ID != out.bRes.Observation.ID || out.aRes.NearDup != nil {
				t.Fatalf("backend=sqlite A did not dedup after simulated wait: %+v b=%s", out.aRes, out.bRes.Observation.ID)
			}
			rows := observationSnapshot(t, out.db)
			if len(rows) != 1 || rowCount(t, out.db, "scoped_event_receipts") != 1 {
				t.Fatalf("backend=sqlite rows=%d receipts=%d", len(rows), rowCount(t, out.db, "scoped_event_receipts"))
			}
			got := rows[out.bRes.Observation.ID]
			if got.LastAccessedAt == nil || !got.LastAccessedAt.Equal(t2) {
				t.Fatalf("backend=sqlite last_accessed=%v want=%v", got.LastAccessedAt, t2)
			}
			var receiptAt time.Time
			if err := out.db.sql.QueryRowContext(context.Background(), `SELECT created_at FROM scoped_event_receipts WHERE event_key=?`, inA.EventKey).Scan(&receiptAt); err != nil || !receiptAt.Equal(t2) {
				t.Fatalf("backend=sqlite receipt_created_at=%v err=%v want=%v", receiptAt, err, t2)
			}
			t.Logf("backend=sqlite scenario=lock_wait rows=1 deduped=true last_accessed=%s receipt_created_at=%s", got.LastAccessedAt.Format(time.RFC3339), receiptAt.Format(time.RFC3339))
			return
		}

		// PostgreSQL: hold the exact scoped receipt advisory lock so A blocks
		// inside SaveEvolution after capturing t0. B (no event key) commits at
		// t1 while A waits; advance to t2, release the lock, and verify A uses t2.
		db := b.open()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		holder, err := db.sql.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("backend=postgres begin holder: %v", err)
		}
		defer holder.Rollback()
		lockKey := "observation.save\x1fagent-a\x1fproj\x1f" + inA.EventKey
		if _, err := holder.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
			t.Fatalf("backend=postgres hold receipt lock: %v", err)
		}
		clock := &raceClock{first: make(chan struct{})}
		clock.Set(t0)
		aSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock.Now})
		aCh := make(chan struct {
			res *memory.SaveResult
			err error
		}, 1)
		go func() {
			res, err := aSvc.Save(ctx, inA)
			aCh <- struct {
				res *memory.SaveResult
				err error
			}{res, err}
		}()
		select {
		case <-clock.first:
		case <-time.After(10 * time.Second):
			t.Fatal("backend=postgres timed out waiting for A entry clock")
		}
		clock.Set(t1)
		bSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock.Now})
		bRes, err := bSvc.Save(ctx, inB)
		if err != nil {
			t.Fatalf("backend=postgres B save: %v", err)
		}
		clock.Set(t2)
		if err := holder.Rollback(); err != nil {
			t.Fatalf("backend=postgres release receipt lock: %v", err)
		}
		select {
		case out := <-aCh:
			if out.err != nil || !out.res.Deduped || out.res.Observation.ID != bRes.Observation.ID || out.res.NearDup != nil {
				t.Fatalf("backend=postgres A did not dedup after lock wait: %+v err=%v b=%s", out.res, out.err, bRes.Observation.ID)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("backend=postgres timed out waiting for A completion")
		}
		rows := observationSnapshot(t, db)
		if len(rows) != 1 || rowCount(t, db, "scoped_event_receipts") != 1 {
			t.Fatalf("backend=postgres rows=%d receipts=%d", len(rows), rowCount(t, db, "scoped_event_receipts"))
		}
		got := rows[bRes.Observation.ID]
		if got.LastAccessedAt == nil || !got.LastAccessedAt.Equal(t2) {
			t.Fatalf("backend=postgres last_accessed=%v want=%v", got.LastAccessedAt, t2)
		}
		var receiptAt time.Time
		if err := db.sql.QueryRowContext(ctx, `SELECT created_at FROM scoped_event_receipts WHERE event_key=?`, inA.EventKey).Scan(&receiptAt); err != nil || !receiptAt.Equal(t2) {
			t.Fatalf("backend=postgres receipt_created_at=%v err=%v want=%v", receiptAt, err, t2)
		}
		t.Logf("backend=postgres scenario=lock_wait rows=1 deduped=true last_accessed=%s receipt_created_at=%s advisory_wait_released=true", got.LastAccessedAt.Format(time.RFC3339), receiptAt.Format(time.RFC3339))
		return
	}
}
