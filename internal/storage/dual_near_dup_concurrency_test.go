package storage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/session"
)

type nearDupStats struct {
	Observations  int
	NearDups      int
	Receipts      int
	First         int
	Deduped       int
	NearContent   int
	NearSession   int
	Hints         int
	NormUniqueIDs int
	SessUniqueIDs int
}

type nearDupOutcome struct {
	scenario string
	res      *memory.SaveResult
	err      error
}

type nearDupInput struct {
	scenario string
	key      string
	in       memory.SaveInput
}

var nearDupNormalizedVariants = []string{
	"Deploy service alpha",
	"deploy service alpha.",
	"DEPLOY   SERVICE alpha",
	"deploy\tservice\talpha!",
	"  deploy service alpha  ",
	"Deploy service alpha,",
	"deploy service alpha?",
	"Deploy   service   alpha",
}

var nearDupWindowVariants = []string{
	"Enable WAL for concurrent readers",
	"enable WAL for concurrent readers!",
	"ENABLE   wal FOR concurrent readers",
	"Enable\tWAL for concurrent readers.",
	"  Enable WAL for concurrent readers  ",
	"Enable WAL for concurrent readers,",
	"Enable WAL for concurrent readers?",
	"Enable   WAL   for concurrent readers",
}

var nearDupSessionTitleBodies = []string{
	"alpha covers staging cluster",
	"bravo shipped staging friday",
	"charlie verifies staging cluster",
	"delta rolls back production",
	"echo reviews staging notes",
	"foxtrot updates deployment plan",
	"golf confirms staging state",
	"hotel closes rollout loop",
}

func nearDupInputs(agent, project, topic, sessionID string) []nearDupInput {
	inputs := make([]nearDupInput, 0, len(nearDupNormalizedVariants)+len(nearDupSessionTitleBodies))
	for i, content := range nearDupNormalizedVariants {
		key := ""
		if i < 4 {
			key = fmt.Sprintf("norm-%s-%d", topic, i)
		}
		inputs = append(inputs, nearDupInput{
			scenario: "normalized",
			key:      key,
			in: memory.SaveInput{
				AgentID: agent, Project: project, TopicKey: topic, Title: fmt.Sprintf("normalized title %d", i),
				Content: content, Type: memory.TypePattern, Importance: 5, EventKey: key,
			},
		})
	}
	for i, content := range nearDupSessionTitleBodies {
		key := ""
		if i < 4 {
			key = fmt.Sprintf("sess-%s-%d", topic, i)
		}
		inputs = append(inputs, nearDupInput{
			scenario: "session_title",
			key:      key,
			in: memory.SaveInput{
				AgentID: agent, Project: project, TopicKey: topic, SessionID: sessionID, Title: "rollout plan",
				Content: content, Type: memory.TypeContext, Importance: 5, EventKey: key,
			},
		})
	}
	return inputs
}

func runNearDupWorkload(t *testing.T, db *DB, inputs []nearDupInput, now time.Time, concurrent bool) nearDupStats {
	t.Helper()
	ctx := context.Background()
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	outcomes := make([]nearDupOutcome, len(inputs))
	runOne := func(i int) {
		res, err := svc.Save(ctx, inputs[i].in)
		outcomes[i] = nearDupOutcome{scenario: inputs[i].scenario, res: res, err: err}
	}
	if concurrent {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := range inputs {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				runOne(i)
			}(i)
		}
		close(start)
		wg.Wait()
	} else {
		for i := range inputs {
			runOne(i)
		}
	}

	stats := nearDupStats{}
	ids := map[string]map[string]bool{"normalized": {}, "session_title": {}}
	for _, out := range outcomes {
		if out.err != nil {
			t.Fatalf("save error: %v", out.err)
		}
		if out.res == nil || out.res.Observation == nil {
			t.Fatalf("empty save result: %+v", out.res)
		}
		if out.res.Deduped {
			stats.Deduped++
		} else {
			stats.First++
		}
		if out.res.NearDup != nil {
			switch out.res.NearDup.Reason {
			case memory.NearDupReasonContentHash:
				stats.NearContent++
			case memory.NearDupReasonSessionTitle:
				stats.NearSession++
			default:
				t.Fatalf("unexpected near dup reason %q", out.res.NearDup.Reason)
			}
		}
		if out.res.NearDupHint != "" {
			stats.Hints++
		}
		ids[out.scenario][out.res.Observation.ID] = true
	}
	stats.NormUniqueIDs = len(ids["normalized"])
	stats.SessUniqueIDs = len(ids["session_title"])
	if stats.NormUniqueIDs == 1 && stats.SessUniqueIDs == 1 {
		var normID, sessID string
		for id := range ids["normalized"] {
			normID = id
		}
		for id := range ids["session_title"] {
			sessID = id
		}
		if normID == sessID {
			t.Fatalf("normalized and session/title rules merged into the same survivor %s", normID)
		}
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&stats.Observations); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_near_dups`).Scan(&stats.NearDups); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&stats.Receipts); err != nil {
		t.Fatal(err)
	}
	return stats
}

func TestDualNearDupConcurrentNormalizedAndSessionTitleMixedKeys(t *testing.T) {
	now := time.Date(2026, 12, 19, 18, 0, 0, 0, time.UTC)
	for round := 0; round < 3; round++ {
		topic := fmt.Sprintf("near-race-round-%d", round)
		sessionID := fmt.Sprintf("near-race-session-%d", round)
		run := func(concurrent bool) (string, nearDupStats) {
			b := newDualBackend(t)
			db := b.open()
			ctx := context.Background()
			if err := db.Sessions().Insert(ctx, &session.Session{
				ID: sessionID, AgentID: "agent-a", Project: "proj", Status: session.StatusOK, StartedAt: now,
			}); err != nil {
				t.Fatalf("insert session: %v", err)
			}
			stats := runNearDupWorkload(t, db, nearDupInputs("agent-a", "proj", topic, sessionID), now, concurrent)
			return string(b.kind), stats
		}
		kind, serial := run(false)
		_, parallel := run(true)
		want := nearDupStats{Observations: 2, NearDups: 14, Receipts: 8, First: 2, Deduped: 14, NearContent: 7, NearSession: 7, NormUniqueIDs: 1, SessUniqueIDs: 1}
		if serial != want {
			t.Fatalf("backend=%s round=%d serial stats=%+v want=%+v", kind, round, serial, want)
		}
		if parallel != serial {
			t.Fatalf("backend=%s round=%d concurrent stats=%+v serial=%+v", kind, round, parallel, serial)
		}
		t.Logf("backend=%s round=%d concurrent=%d mixed_event_keys=8 no_key=8 stats=%+v serial_equal=true", kind, round, len(nearDupNormalizedVariants)+len(nearDupSessionTitleBodies), parallel)
	}
}

func TestDualNearDupConcurrentScopeBoundaries(t *testing.T) {
	now := time.Date(2026, 12, 19, 18, 30, 0, 0, time.UTC)
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	type scope struct {
		project string
		topic   string
		source  memory.SourceKind
	}
	scopes := []scope{
		{"proj-a", "topic-1", memory.SourceUser},
		{"proj-b", "topic-1", memory.SourceUser},
		{"proj-a", "topic-2", memory.SourceUser},
		{"proj-a", "topic-1", memory.SourceTool},
	}
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	outcomes := make([]nearDupOutcome, 0, len(scopes)*2)
	var mu sync.Mutex
	var wg sync.WaitGroup
	start := make(chan struct{})
	for si, sc := range scopes {
		for vi := 0; vi < 2; vi++ {
			i := si*2 + vi
			key := ""
			if i%2 == 0 {
				key = fmt.Sprintf("scope-evt-%d", i)
			}
			wg.Add(1)
			go func(i int, sc scope, key string) {
				defer wg.Done()
				<-start
				res, err := svc.Save(ctx, memory.SaveInput{
					AgentID: "agent-a", Project: sc.project, TopicKey: sc.topic,
					Title: fmt.Sprintf("scope title %d", i), Content: nearDupNormalizedVariants[i],
					Type: memory.TypePattern, Importance: 5, SourceKind: sc.source, EventKey: key,
				})
				mu.Lock()
				outcomes = append(outcomes, nearDupOutcome{scenario: fmt.Sprintf("%d", si), res: res, err: err})
				mu.Unlock()
			}(i, sc, key)
		}
	}
	close(start)
	wg.Wait()

	scopeIDs := make([]string, len(scopes))
	for _, out := range outcomes {
		if out.err != nil {
			t.Fatalf("scope save error: %v", out.err)
		}
		// Each scope's two variants must collapse to that scope's one survivor.
		if scopeIDs[out.scenario[0]-'0'] == "" {
			scopeIDs[out.scenario[0]-'0'] = out.res.Observation.ID
		} else if scopeIDs[out.scenario[0]-'0'] != out.res.Observation.ID {
			t.Fatalf("backend=%s scope=%s split survivors: %s vs %s", b.kind, out.scenario, scopeIDs[out.scenario[0]-'0'], out.res.Observation.ID)
		}
	}
	distinct := map[string]bool{}
	for _, id := range scopeIDs {
		if id == "" {
			t.Fatal("missing scope survivor")
		}
		if distinct[id] {
			t.Fatalf("backend=%s cross-scope merge detected: survivor %s", b.kind, id)
		}
		distinct[id] = true
	}
	var rows, nearRows, receipts int
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_near_dups`).Scan(&nearRows); err != nil {
		t.Fatal(err)
	}
	if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if rows != 4 || nearRows != 4 || receipts != 4 || len(distinct) != 4 {
		t.Fatalf("backend=%s scope boundary rows=%d near_dups=%d receipts=%d survivors=%d", b.kind, rows, nearRows, receipts, len(distinct))
	}
	t.Logf("backend=%s concurrent_scope_pairs=8 scopes=4 survivors=4 near_dups=4 receipts=4 cross_scope_merge=false", b.kind)
}

func TestDualNearDupConcurrentWaitsSeeCommitAndWindow(t *testing.T) {
	ctx := context.Background()
	window := time.Hour
	base := time.Date(2026, 12, 19, 19, 0, 0, 0, time.UTC)

	// At the inclusive window boundary, all concurrent variants must fold into the existing row.
	for _, concurrent := range []bool{false, true} {
		b := newDualBackend(t)
		db := b.open()
		clock := base
		svc := memory.NewService(memory.Config{Store: db.Observations(), NearDupWindow: &window, Clock: func() time.Time { return clock }})
		first, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "agent-a", Project: "proj", TopicKey: "boundary", Title: "boundary old",
			Content: "Enable WAL for concurrent readers", Type: memory.TypePattern, Importance: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock = base.Add(window)
		results := make([]*memory.SaveResult, len(nearDupWindowVariants))
		errs := make([]error, len(nearDupWindowVariants))
		run := func(i int) {
			key := ""
			if concurrent && i < 4 {
				key = fmt.Sprintf("boundary-evt-%d", i)
			}
			results[i], errs[i] = svc.Save(ctx, memory.SaveInput{
				AgentID: "agent-a", Project: "proj", TopicKey: "boundary", Title: fmt.Sprintf("boundary %d", i),
				Content: nearDupWindowVariants[i], Type: memory.TypePattern, Importance: 5, EventKey: key,
			})
		}
		if concurrent {
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range results {
				wg.Add(1)
				go func(i int) { defer wg.Done(); <-start; run(i) }(i)
			}
			close(start)
			wg.Wait()
		} else {
			for i := range results {
				run(i)
			}
		}
		for i, err := range errs {
			if err != nil {
				t.Fatalf("backend=%s boundary save %d: %v", b.kind, i, err)
			}
			if !results[i].Deduped || results[i].NearDup == nil || results[i].Observation.ID != first.Observation.ID {
				t.Fatalf("backend=%s boundary save %d did not merge old survivor: %+v", b.kind, i, results[i])
			}
		}
		var rows, nearRows int
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&rows); err != nil || rows != 1 {
			t.Fatalf("backend=%s boundary rows=%d err=%v", b.kind, rows, err)
		}
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_near_dups`).Scan(&nearRows); err != nil || nearRows != len(results) {
			t.Fatalf("backend=%s boundary near_dups=%d err=%v", b.kind, nearRows, err)
		}
		t.Logf("backend=%s concurrent=%v window_boundary rows=1 near_dups=%d all_folded=true", b.kind, concurrent, nearRows)
	}

	// Outside the window, the first caller inserts a fresh survivor and waiting callers must see it and merge.
	for _, concurrent := range []bool{false, true} {
		b := newDualBackend(t)
		db := b.open()
		clock := base
		svc := memory.NewService(memory.Config{Store: db.Observations(), NearDupWindow: &window, Clock: func() time.Time { return clock }})
		old, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "agent-a", Project: "proj", TopicKey: "outside", Title: "outside old",
			Content: "Enable WAL for concurrent readers", Type: memory.TypePattern, Importance: 5,
		})
		if err != nil {
			t.Fatal(err)
		}
		clock = base.Add(2 * window)
		results := make([]*memory.SaveResult, len(nearDupWindowVariants))
		errs := make([]error, len(nearDupWindowVariants))
		run := func(i int) {
			key := ""
			if concurrent && i < 4 {
				key = fmt.Sprintf("outside-evt-%d", i)
			}
			results[i], errs[i] = svc.Save(ctx, memory.SaveInput{
				AgentID: "agent-a", Project: "proj", TopicKey: "outside", Title: fmt.Sprintf("outside %d", i),
				Content: nearDupWindowVariants[i], Type: memory.TypePattern, Importance: 5, EventKey: key,
			})
		}
		if concurrent {
			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range results {
				wg.Add(1)
				go func(i int) { defer wg.Done(); <-start; run(i) }(i)
			}
			close(start)
			wg.Wait()
		} else {
			for i := range results {
				run(i)
			}
		}
		newID := ""
		hints, nearMerges, inserts := 0, 0, 0
		for i, err := range errs {
			if err != nil {
				t.Fatalf("backend=%s outside save %d: %v", b.kind, i, err)
			}
			res := results[i]
			if res.Observation.ID == old.Observation.ID {
				t.Fatalf("backend=%s outside save %d merged into out-of-window old row", b.kind, i)
			}
			if newID == "" {
				newID = res.Observation.ID
			} else if res.Observation.ID != newID {
				t.Fatalf("backend=%s outside waiters split survivors: %s vs %s", b.kind, newID, res.Observation.ID)
			}
			if res.Deduped {
				nearMerges++
				if res.NearDup == nil || res.NearDup.Reason != memory.NearDupReasonContentHash {
					t.Fatalf("backend=%s outside merge reason=%+v", b.kind, res.NearDup)
				}
			} else {
				inserts++
			}
			if res.NearDupHint != "" {
				hints++
				if res.NearDupHint != old.Observation.ID {
					t.Fatalf("backend=%s hint=%q want old %q", b.kind, res.NearDupHint, old.Observation.ID)
				}
				if res.Deduped {
					t.Fatalf("backend=%s merged result also carried a hint: %+v", b.kind, res)
				}
			}
		}
		wantHints := 1
		if !concurrent {
			wantHints = 1
		}
		if inserts != 1 || nearMerges != len(results)-1 || hints != wantHints {
			t.Fatalf("backend=%s concurrent=%v outside inserts=%d merges=%d hints=%d", b.kind, concurrent, inserts, nearMerges, hints)
		}
		var rows, nearRows int
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&rows); err != nil || rows != 2 {
			t.Fatalf("backend=%s outside rows=%d err=%v want old+one new survivor", b.kind, rows, err)
		}
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_near_dups`).Scan(&nearRows); err != nil || nearRows != len(results)-1 {
			t.Fatalf("backend=%s outside near_dups=%d err=%v", b.kind, nearRows, err)
		}
		t.Logf("backend=%s concurrent=%v window_outside rows=2 new_survivor=1 near_dups=%d hints=%d waiters_merged=true", b.kind, concurrent, nearRows, hints)
	}
}
