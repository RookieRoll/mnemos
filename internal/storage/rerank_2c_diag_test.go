package storage

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

const rerank2CEvalDiagDoubleOffEnv = "MNEMOS_RERANK_DIAG_C16_DOUBLE_OFF"

type rerank2CDiagSnapshot struct {
	db          sql.DBStats
	mem         runtime.MemStats
	cpuUserNs   int64
	cpuKernelNs int64
	cpuOK       bool
}

func rerank2CDiagTakeSnapshot(db *DB) rerank2CDiagSnapshot {
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	user, kernel, ok := readRerankProcessCPU()
	return rerank2CDiagSnapshot{
		db: db.SQL().Stats(), mem: mem, cpuUserNs: user, cpuKernelNs: kernel, cpuOK: ok,
	}
}

type rerank2CDiagStats struct {
	requests     int64
	waitCount    int64
	waitNs       int64
	dbMaxOpen    int
	gcCount      uint32
	gcPauseNs    uint64
	allocBytes   uint64
	allocObjects uint64
	cpuUserNs    int64
	cpuKernelNs  int64
	cpuOK        bool
	wallNs       int64
}

func rerank2CDiagBetween(before, after rerank2CDiagSnapshot, wallNs, requests int64) rerank2CDiagStats {
	return rerank2CDiagStats{
		requests:     requests,
		waitCount:    after.db.WaitCount - before.db.WaitCount,
		waitNs:       int64(after.db.WaitDuration - before.db.WaitDuration),
		dbMaxOpen:    after.db.MaxOpenConnections,
		gcCount:      after.mem.NumGC - before.mem.NumGC,
		gcPauseNs:    after.mem.PauseTotalNs - before.mem.PauseTotalNs,
		allocBytes:   after.mem.TotalAlloc - before.mem.TotalAlloc,
		allocObjects: after.mem.Mallocs - before.mem.Mallocs,
		cpuUserNs:    after.cpuUserNs - before.cpuUserNs,
		cpuKernelNs:  after.cpuKernelNs - before.cpuKernelNs,
		cpuOK:        before.cpuOK && after.cpuOK,
		wallNs:       wallNs,
	}
}

func (a rerank2CDiagStats) merge(b rerank2CDiagStats) rerank2CDiagStats {
	if a.requests == 0 {
		return b
	}
	a.requests += b.requests
	a.waitCount += b.waitCount
	a.waitNs += b.waitNs
	if b.dbMaxOpen > a.dbMaxOpen {
		a.dbMaxOpen = b.dbMaxOpen
	}
	a.gcCount += b.gcCount
	a.gcPauseNs += b.gcPauseNs
	a.allocBytes += b.allocBytes
	a.allocObjects += b.allocObjects
	a.cpuUserNs += b.cpuUserNs
	a.cpuKernelNs += b.cpuKernelNs
	a.cpuOK = a.cpuOK && b.cpuOK
	a.wallNs += b.wallNs
	return a
}

func rerank2CDiagStatsFields(r rerank2CDiagStats) string {
	requests := float64(r.requests)
	if requests == 0 {
		requests = 1
	}
	cpuUserMs := float64(r.cpuUserNs) / 1e6
	cpuKernelMs := float64(r.cpuKernelNs) / 1e6
	cpuTotalMs := cpuUserMs + cpuKernelMs
	return fmt.Sprintf("requests=%d db_wait_count=%d db_wait_ms=%.4f db_wait_ms_per_request=%.6f db_max_open_connections=%d gc_count=%d gc_pause_ms=%.4f alloc_bytes=%d alloc_objects=%d cpu_available=%t cpu_user_ms=%.4f cpu_kernel_ms=%.4f cpu_total_ms=%.4f cpu_ms_per_request=%.6f wall_ms=%.4f",
		r.requests, r.waitCount, float64(r.waitNs)/1e6, float64(r.waitNs)/1e6/requests, r.dbMaxOpen,
		r.gcCount, float64(r.gcPauseNs)/1e6, r.allocBytes, r.allocObjects, r.cpuOK,
		cpuUserMs, cpuKernelMs, cpuTotalMs, cpuTotalMs/requests, rerank2CEvalMs(r.wallNs))
}

type rerank2CDiagAccum struct {
	firstTimes      []int64
	secondTimes     []int64
	firstCounts     []int
	secondCounts    []int
	stats           rerank2CDiagStats
	errors          int
	firstError      string
	modeMismatches  int
	ftsResults      int
	hybridResults   int
	emptyResults    int
	longCalls       int
	zeroSamples     int
	negativeSamples int
}

func newRerank2CDiagAccum(queryCount int) *rerank2CDiagAccum {
	return &rerank2CDiagAccum{
		firstCounts:  make([]int, queryCount),
		secondCounts: make([]int, queryCount),
	}
}

func (a *rerank2CDiagAccum) record(paired rerank2CEvalPairRoundResult, stats rerank2CDiagStats, zero, negative int) {
	a.firstTimes = append(a.firstTimes, paired.firstTimes...)
	a.secondTimes = append(a.secondTimes, paired.secondTimes...)
	for q := range paired.firstCounts {
		a.firstCounts[q] += paired.firstCounts[q]
		a.secondCounts[q] += paired.secondCounts[q]
	}
	a.stats = a.stats.merge(stats)
	a.errors += paired.errors
	if a.firstError == "" {
		a.firstError = paired.firstError
	}
	a.modeMismatches += paired.modeMismatches
	a.ftsResults += paired.ftsResults
	a.hybridResults += paired.hybridResults
	a.emptyResults += paired.emptyResults
	a.longCalls += paired.longCalls
	a.zeroSamples += zero
	a.negativeSamples += negative
}

// TestRerank2CDualBackendSwitchLatencyDiagnosticC16DoubleOff is an explicit,
// opt-in, diagnostic-only negative control. Both arms are rerank-disabled
// services built with the same scenario/corpus/workload/connection settings as
// the formal evaluation. A normal off/on control and this double-off control
// alternate their round order; both use the same paired measurement path and
// fixed logical task ordering, retain separate raw/summary lines, and report
// database pool wait counters, GC and process CPU. Diagnostic samples are never
// mixed into formal acceptance samples, never subtracted from them, and do not
// replace the formal acceptance test or its 5ms gate.
func TestRerank2CDualBackendSwitchLatencyDiagnosticC16DoubleOff(t *testing.T) {
	if os.Getenv(rerank2CEvalDiagDoubleOffEnv) != "1" {
		t.Skip("set MNEMOS_RERANK_DIAG_C16_DOUBLE_OFF=1 (and MNEMOS_PG_TEST_DSN for PostgreSQL) to run the diagnostic-only C16 double-off negative control; skip is not a pass")
	}
	warmupPairs := rerank2CEvalEnvInt(t, "MNEMOS_RERANK_EVAL_WARMUP", rerank2CEvalDefaultWarmup, 0)
	rounds := rerank2CEvalEnvInt(t, "MNEMOS_RERANK_EVAL_ROUNDS", rerank2CEvalDefaultRounds, 1)
	pairs := rerank2CEvalEnvInt(t, "MNEMOS_RERANK_EVAL_PAIRS", rerank2CEvalDefaultPairs, 1)
	corpus := loadRerank2CCorpus(t)
	backend := newDualBackend(t)
	db := backend.openOptions(Options{MaxOpenConns: 32, MaxIdleConns: 16})
	seedRerank2CCorpus(t, db, corpus, true)
	clock := newRerankTestClock(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	workloadQueries, longQuery := rerank2CEvalWorkloadQueries(corpus)
	if len(workloadQueries) == 0 || longQuery == "" {
		t.Fatal("corpus needs positive queries including a long-content query")
	}
	keywordMode := rerank2CEvalMode{name: "keyword_fts", expected: memory.RetrievalFTS}
	hybridMode := rerank2CEvalMode{name: "hybrid_synthetic", hybrid: true, expected: memory.RetrievalHybrid}
	scenarios := []rerank2CEvalScenario{
		{name: "keyword_c16_limit10", mode: keywordMode, concurrency: 16, utilityOn: false, limit: 10},
		{name: "hybrid_c16_limit5", mode: hybridMode, concurrency: 16, utilityOn: false, limit: 5},
	}
	tickNs := 1e9 / float64(clock.frequency)
	t.Logf("RERANK_DIAG_CONFIG backend=%s corpus_version=%s diagnostic_only=true acceptance_gate=false mixed_with_formal=false subtracted=false env=%s vector_model=%s vector_dim=%d vector=%v notice=synthetic_fixed_4d=[1,0,0,0] fixture_only=true timer=%s freq=%d tick_ns=%.4f rounds=%d pairs_per_round=%d warmup_pairs_per_worker=%d concurrency=16 scenarios=keyword_c16_limit10,hybrid_c16_limit5 pair_order_method=%s interleave=alternating_round_control_order store_call_counting=memory.Store_interface_methods_not_raw_SQL",
		backend.name(), corpus.Version, rerank2CEvalDiagDoubleOffEnv, rerank2CEvalLatencyModel, len(rerank2CLatencySyntheticVector()), rerank2CLatencySyntheticVector(),
		clock.name, clock.frequency, tickNs, rounds, pairs, warmupPairs, rerank2CEvalPairOrderMethod)

	for _, sc := range scenarios {
		call := rerank2CEvalMakeCall(ctx, sc, longQuery, clock)
		offStore, offCounters := newRerank2CCountingStore(db.Observations())
		onStore, onCounters := newRerank2CCountingStore(db.Observations())
		diagAStore, diagACounters := newRerank2CCountingStore(db.Observations())
		diagBStore, diagBCounters := newRerank2CCountingStore(db.Observations())
		offSvc := rerank2CEvalBuildService(sc, offStore, now, false)
		onSvc := rerank2CEvalBuildService(sc, onStore, now, true)
		diagASvc := rerank2CEvalBuildService(sc, diagAStore, now, false)
		diagBSvc := rerank2CEvalBuildService(sc, diagBStore, now, false)

		normalWarmErrors, normalWarmFirst := rerank2CEvalWarmup(sc, workloadQueries, warmupPairs, offSvc, onSvc, call)
		if normalWarmErrors > 0 {
			t.Errorf("backend=%s scenario=%s normal diagnostic warmup errors=%d first=%q", backend.name(), sc.name, normalWarmErrors, normalWarmFirst)
		}
		diagWarmErrors, diagWarmFirst := rerank2CEvalWarmup(sc, workloadQueries, warmupPairs, diagASvc, diagBSvc, call)
		if diagWarmErrors > 0 {
			t.Errorf("backend=%s scenario=%s double-off diagnostic warmup errors=%d first=%q", backend.name(), sc.name, diagWarmErrors, diagWarmFirst)
		}
		offCounters.reset()
		onCounters.reset()
		diagACounters.reset()
		diagBCounters.reset()

		normalAcc := newRerank2CDiagAccum(len(workloadQueries))
		diagAcc := newRerank2CDiagAccum(len(workloadQueries))
		normalFirstRounds, doubleOffFirstRounds := 0, 0

		runRound := func(control, firstArm, secondArm, position, interleaveOrder string, firstSvc, secondSvc *memory.Service, round int) (rerank2CEvalPairRoundResult, rerank2CDiagStats, int, int) {
			before := rerank2CDiagTakeSnapshot(db)
			wallStart := clock.nowFn()
			paired := rerank2CEvalRunPairedRound(sc, workloadQueries, round, pairs, longQuery, firstSvc, secondSvc, call)
			wallNs := clock.durationNs(clock.nowFn() - wallStart)
			after := rerank2CDiagTakeSnapshot(db)
			stats := rerank2CDiagBetween(before, after, wallNs, int64(pairs*2))
			zero, negative := 0, 0
			for _, v := range paired.firstTimes {
				if v == 0 {
					zero++
				}
				if v < 0 {
					negative++
				}
			}
			for _, v := range paired.secondTimes {
				if v == 0 {
					zero++
				}
				if v < 0 {
					negative++
				}
			}
			t.Logf("RERANK_DIAG_ORDER backend=%s scenario=%s control=%s round=%d method=%s first_arm=%s second_arm=%s first_counts=%v second_counts=%v",
				backend.name(), sc.name, control, round+1, rerank2CEvalPairOrderMethod, firstArm, secondArm, paired.firstCounts, paired.secondCounts)
			t.Logf("RERANK_DIAG_RAW backend=%s scenario=%s control=%s round=%d arm=%s samples=%d raw_ns=%s",
				backend.name(), sc.name, control, round+1, firstArm, len(paired.firstTimes), rerank2CEvalJoinInt64(paired.firstTimes))
			t.Logf("RERANK_DIAG_RAW backend=%s scenario=%s control=%s round=%d arm=%s samples=%d raw_ns=%s",
				backend.name(), sc.name, control, round+1, secondArm, len(paired.secondTimes), rerank2CEvalJoinInt64(paired.secondTimes))
			t.Logf("RERANK_DIAG_ROUND backend=%s corpus_version=%s mode=%s scenario=%s concurrency=%d utility=%t limit=%d round=%d control=%s first_arm=%s second_arm=%s control_position=%s interleaved_round_order=%s diagnostic_only=true mixed_with_formal=false subtracted=false errors=%d mode_mismatches=%d empty_results=%d long_text_calls=%d zero_samples=%d negative_samples=%d %s",
				backend.name(), corpus.Version, sc.mode.name, sc.name, sc.concurrency, sc.utilityOn, sc.limit, round+1,
				control, firstArm, secondArm, position, interleaveOrder, paired.errors, paired.modeMismatches, paired.emptyResults, paired.longCalls,
				zero, negative, rerank2CDiagStatsFields(stats))
			return paired, stats, zero, negative
		}

		for round := 0; round < rounds; round++ {
			if round%2 == 0 {
				normalFirstRounds++
				paired, stats, zero, negative := runRound("normal", "off", "on", "first", "normal_then_double_off", offSvc, onSvc, round)
				normalAcc.record(paired, stats, zero, negative)
				paired, stats, zero, negative = runRound("double_off", "double_off_a", "double_off_b", "second", "normal_then_double_off", diagASvc, diagBSvc, round)
				diagAcc.record(paired, stats, zero, negative)
			} else {
				doubleOffFirstRounds++
				paired, stats, zero, negative := runRound("double_off", "double_off_a", "double_off_b", "first", "double_off_then_normal", diagASvc, diagBSvc, round)
				diagAcc.record(paired, stats, zero, negative)
				paired, stats, zero, negative = runRound("normal", "off", "on", "second", "double_off_then_normal", offSvc, onSvc, round)
				normalAcc.record(paired, stats, zero, negative)
			}
		}

		summarize := func(control, firstArm, secondArm string, acc *rerank2CDiagAccum, firstCounters, secondCounters *rerank2CStoreCounters) {
			firstSorted := rerank2CEvalSorted(acc.firstTimes)
			secondSorted := rerank2CEvalSorted(acc.secondTimes)
			firstP50 := rerank2CEvalPercentile(firstSorted, 0.50)
			firstP95 := rerank2CEvalPercentile(firstSorted, 0.95)
			firstP99 := rerank2CEvalPercentile(firstSorted, 0.99)
			secondP50 := rerank2CEvalPercentile(secondSorted, 0.50)
			secondP95 := rerank2CEvalPercentile(secondSorted, 0.95)
			secondP99 := rerank2CEvalPercentile(secondSorted, 0.99)
			deltaP95 := secondP95 - firstP95
			firstSnap := firstCounters.snapshot()
			secondSnap := secondCounters.snapshot()
			t.Logf("RERANK_DIAG_SUMMARY backend=%s corpus_version=%s diagnostic_only=true acceptance_gate=false mixed_with_formal=false subtracted=false pair_order_method=%s scenario=%s concurrency=%d utility=%t limit=%d rounds=%d pairs_per_round=%d warmup_pairs_per_worker=%d total_pairs=%d first_arm=%s second_arm=%s first_n=%d second_n=%d first_p50_ms=%.4f first_p95_ms=%.4f first_p99_ms=%.4f first_max_ms=%.4f second_p50_ms=%.4f second_p95_ms=%.4f second_p99_ms=%.4f second_max_ms=%.4f delta_p95_ms=%.4f delta_exceeds_5ms=%t zero_samples=%d negative_samples=%d errors=%d mode_mismatches=%d fts_results=%d hybrid_results=%d empty_results=%d long_text_calls=%d first_error=%q store_calls_first={%s} store_calls_second={%s} order_first_counts=%v order_second_counts=%v normal_then_double_off_rounds=%d double_off_then_normal_rounds=%d %s",
				backend.name(), corpus.Version, rerank2CEvalPairOrderMethod, sc.name, sc.concurrency, sc.utilityOn, sc.limit, rounds, pairs, warmupPairs, rounds*pairs,
				firstArm, secondArm, len(acc.firstTimes), len(acc.secondTimes),
				rerank2CEvalMs(firstP50), rerank2CEvalMs(firstP95), rerank2CEvalMs(firstP99), rerank2CEvalMs(firstSorted[len(firstSorted)-1]),
				rerank2CEvalMs(secondP50), rerank2CEvalMs(secondP95), rerank2CEvalMs(secondP99), rerank2CEvalMs(secondSorted[len(secondSorted)-1]),
				rerank2CEvalMs(deltaP95), deltaP95 > int64(5*time.Millisecond), acc.zeroSamples, acc.negativeSamples, acc.errors, acc.modeMismatches,
				acc.ftsResults, acc.hybridResults, acc.emptyResults, acc.longCalls, acc.firstError, firstSnap.String(), secondSnap.String(),
				acc.firstCounts, acc.secondCounts, normalFirstRounds, doubleOffFirstRounds, rerank2CDiagStatsFields(acc.stats))
			for q := range acc.firstCounts {
				diff := acc.firstCounts[q] - acc.secondCounts[q]
				if diff < 0 {
					diff = -diff
				}
				if diff > 1 {
					t.Errorf("backend=%s scenario=%s control=%s query=%d order counts unbalanced first=%d second=%d method=%s",
						backend.name(), sc.name, control, q, acc.firstCounts[q], acc.secondCounts[q], rerank2CEvalPairOrderMethod)
				}
			}
			if acc.errors > 0 {
				t.Errorf("RERANK_DIAG errors backend=%s scenario=%s control=%s errors=%d first=%q", backend.name(), sc.name, control, acc.errors, acc.firstError)
			}
			if acc.modeMismatches > 0 {
				t.Errorf("RERANK_DIAG mode mismatches backend=%s scenario=%s control=%s mismatches=%d expected=%s", backend.name(), sc.name, control, acc.modeMismatches, sc.mode.expected)
			}
			expectedResults := rounds * pairs * 2
			if sc.mode.hybrid {
				if acc.hybridResults != expectedResults || acc.ftsResults != 0 {
					t.Errorf("RERANK_DIAG hybrid mode counts backend=%s scenario=%s control=%s fts=%d hybrid=%d want_hybrid=%d", backend.name(), sc.name, control, acc.ftsResults, acc.hybridResults, expectedResults)
				}
			} else if acc.ftsResults != expectedResults || acc.hybridResults != 0 {
				t.Errorf("RERANK_DIAG keyword mode counts backend=%s scenario=%s control=%s fts=%d hybrid=%d want_fts=%d", backend.name(), sc.name, control, acc.ftsResults, acc.hybridResults, expectedResults)
			}
			if acc.zeroSamples > 0 || acc.negativeSamples > 0 {
				t.Errorf("RERANK_DIAG timing invalid backend=%s scenario=%s control=%s zero=%d negative=%d", backend.name(), sc.name, control, acc.zeroSamples, acc.negativeSamples)
			}
			if acc.emptyResults > 0 {
				t.Errorf("RERANK_DIAG empty results backend=%s scenario=%s control=%s empty=%d", backend.name(), sc.name, control, acc.emptyResults)
			}
			if acc.longCalls == 0 {
				t.Errorf("RERANK_DIAG long query missing backend=%s scenario=%s control=%s long_query=%q", backend.name(), sc.name, control, longQuery)
			}
			if !acc.stats.cpuOK {
				t.Errorf("RERANK_DIAG CPU_UNAVAILABLE backend=%s scenario=%s control=%s", backend.name(), sc.name, control)
			}
			if acc.stats.requests != int64(rounds*pairs*2) {
				t.Errorf("RERANK_DIAG request count backend=%s scenario=%s control=%s requests=%d want=%d", backend.name(), sc.name, control, acc.stats.requests, rounds*pairs*2)
			}
			if firstSnap != secondSnap {
				t.Errorf("RERANK_DIAG store calls differ backend=%s scenario=%s control=%s first={%s} second={%s}", backend.name(), sc.name, control, firstSnap, secondSnap)
			}
			if firstSnap.Search != int64(rounds*pairs) {
				t.Errorf("RERANK_DIAG search calls backend=%s scenario=%s control=%s first=%d second=%d want=%d", backend.name(), sc.name, control, firstSnap.Search, secondSnap.Search, rounds*pairs)
			}
			if sc.mode.hybrid && firstSnap.ListEmbeddings == 0 {
				t.Errorf("RERANK_DIAG hybrid missing ListEmbeddings backend=%s scenario=%s control=%s", backend.name(), sc.name, control)
			}
		}

		summarize("normal", "off", "on", normalAcc, offCounters, onCounters)
		summarize("double_off", "double_off_a", "double_off_b", diagAcc, diagACounters, diagBCounters)
	}
}
