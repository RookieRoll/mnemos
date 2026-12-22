package storage

import (
	"context"
	"encoding/json"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

const (
	rerank2CEvalAgentID               = "rerank-eval"
	rerank2CEvalProject               = "rerank-eval"
	rerank2CEvalEmbeddingModel        = "rerank-2c-synthetic-v1"
	rerank2CEvalWarmupPairsPerWorker  = 5
	rerank2CEvalMeasuredPairs         = 120
	rerank2CEvalWarmupDescription     = "alternating off/on pairs per worker"
	rerank2CEvalSyntheticVectorNotice = "synthetic_fixed_4d=[1,0,0,0]"
)

type rerank2CCorpus struct {
	Version     string `json:"version"`
	Description string `json:"description"`
	Documents   []struct {
		ID         string `json:"id"`
		Title      string `json:"title"`
		Content    string `json:"content"`
		Type       string `json:"type"`
		Importance int    `json:"importance"`
	} `json:"documents"`
	Queries []struct {
		ID       string   `json:"id"`
		Query    string   `json:"query"`
		Relevant []string `json:"relevant"`
		NoAnswer bool     `json:"no_answer"`
	} `json:"queries"`
}

func loadRerank2CCorpus(t *testing.T) rerank2CCorpus {
	t.Helper()
	data, err := os.ReadFile("testdata/rerank_2c_corpus.json")
	if err != nil {
		t.Fatalf("read labelled corpus: %v", err)
	}
	var corpus rerank2CCorpus
	if err := json.Unmarshal(data, &corpus); err != nil {
		t.Fatalf("decode labelled corpus: %v", err)
	}
	return corpus
}

// rerank2CSyntheticVector returns a fresh deterministic vector. It is a test
// fixture only and must never be treated as a production relevance embedding.
func rerank2CSyntheticVector() []float32 { return []float32{1, 0, 0, 0} }

type rerank2CSyntheticEmbedder struct{ vec []float32 }

func (e rerank2CSyntheticEmbedder) Embed(context.Context, string) ([]float32, error) {
	return e.vec, nil
}
func (e rerank2CSyntheticEmbedder) Dimension() int { return len(e.vec) }
func (e rerank2CSyntheticEmbedder) Model() string  { return rerank2CEvalEmbeddingModel }

func seedRerank2CCorpus(t *testing.T, db *DB, corpus rerank2CCorpus, withSyntheticVectors bool) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, doc := range corpus.Documents {
		o := &memory.Observation{
			ID: doc.ID, AgentID: rerank2CEvalAgentID, Project: rerank2CEvalProject, Title: doc.Title, Content: doc.Content,
			Type: memory.ObsType(doc.Type), Importance: doc.Importance, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		}
		if withSyntheticVectors {
			o.Embedding = rerank2CSyntheticVector()
			o.EmbeddingModel = rerank2CEvalEmbeddingModel
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", doc.ID, err)
		}
	}
}

func rerank2CEvalPercentile(sorted []int64, p float64) int64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted))*p+0.999999) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func rerank2CEvalSorted(values []int64) []int64 {
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted
}

func rerank2CEvalMs(ns int64) float64 { return float64(ns) / 1e6 }

// TestRerank2CDualBackendSwitchEvaluation is the reproducible SQLite/PostgreSQL
// switch comparison prepared for later dedicated acceptance. It is opt-in so
// ordinary pure-Go unit runs do not open a database:
//
//	MNEMOS_RERANK_EVAL=1 go test ./internal/storage -run TestRerank2CDualBackendSwitchEvaluation -v
//	MNEMOS_RERANK_EVAL=1 MNEMOS_PG_TEST_DSN=postgres://... go test ./internal/storage -run TestRerank2CDualBackendSwitchEvaluation -v
func TestRerank2CDualBackendSwitchEvaluation(t *testing.T) {
	if os.Getenv("MNEMOS_RERANK_EVAL") != "1" {
		t.Skip("set MNEMOS_RERANK_EVAL=1 (and MNEMOS_PG_TEST_DSN for PostgreSQL) to run the dual-backend rerank evaluation")
	}
	corpus := loadRerank2CCorpus(t)
	backend := newDualBackend(t)
	db := backend.open()
	seedRerank2CCorpus(t, db, corpus, false)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	offSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	onSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }, RerankEnabled: true})

	type metrics struct {
		hit1, hit5, mrr5 float64
		positive         int
		noAnswerFP       int
	}
	evaluate := func(svc *memory.Service) metrics {
		var m metrics
		for _, q := range corpus.Queries {
			out, err := svc.SearchOutcome(ctx, memory.SearchInput{
				Query: q.Query, AgentID: rerank2CEvalAgentID, Project: rerank2CEvalProject, Limit: 5,
			})
			if err != nil {
				t.Fatalf("query %s: %v", q.ID, err)
			}
			if q.NoAnswer {
				if len(out.Results) != 0 {
					m.noAnswerFP++
				}
				continue
			}
			m.positive++
			rank := 0
			for i, r := range out.Results {
				relevant := false
				for _, id := range q.Relevant {
					if r.Observation.ID == id {
						relevant = true
						break
					}
				}
				if relevant {
					rank = i + 1
					break
				}
			}
			if rank == 1 {
				m.hit1++
			}
			if rank >= 1 && rank <= 5 {
				m.hit5++
				m.mrr5 += 1.0 / float64(rank)
			}
		}
		if m.positive > 0 {
			m.hit1 /= float64(m.positive)
			m.hit5 /= float64(m.positive)
			m.mrr5 /= float64(m.positive)
		}
		return m
	}
	off := evaluate(offSvc)
	on := evaluate(onSvc)
	t.Logf("RERANK_EVAL backend=%s version=%s positive=%d no_answer_queries=1 off_hit1=%.4f on_hit1=%.4f off_hit5=%.4f on_hit5=%.4f off_mrr5=%.4f on_mrr5=%.4f no_answer_off=%d no_answer_on=%d",
		backend.name(), corpus.Version, off.positive, off.hit1, on.hit1, off.hit5, on.hit5, off.mrr5, on.mrr5, off.noAnswerFP, on.noAnswerFP)
	if on.hit1 <= off.hit1 {
		t.Fatalf("target Hit@1 did not improve on %s: off=%.4f on=%.4f", backend.name(), off.hit1, on.hit1)
	}
	if on.hit5 < off.hit5 {
		t.Fatalf("Hit@5 dropped on %s: off=%.4f on=%.4f", backend.name(), off.hit5, on.hit5)
	}
	if on.noAnswerFP > off.noAnswerFP {
		t.Fatalf("no-answer false positives increased on %s: off=%d on=%d", backend.name(), off.noAnswerFP, on.noAnswerFP)
	}
}

type rerank2CEvalCall struct {
	durationNs int64
	errText    string
	mode       memory.RetrievalMode
	empty      bool
}

type rerank2CEvalWorkerResult struct {
	errors           int
	firstError       string
	modeMismatches   int
	ftsResults       int
	hybridResults    int
	emptyResults     int
	warmupErrors     int
	warmupFirstError string
}

// TestRerank2CDualBackendSwitchLatency is the opt-in end-to-end SQLite/PostgreSQL
// paired switch-latency evaluation for later dedicated acceptance. It uses the
// same labelled corpus and workload for off/on services, alternates order per
// pair, warms both services at each concurrency (1/4/16), and records every
// error, mode verification and P95 delta with a test-only QPC clock.
//
// Hybrid mode stores the explicitly synthetic fixed 4D vector [1,0,0,0] and a
// synthetic embedder model; it is deterministic test data, not production
// relevance data. Run SQLite, then PostgreSQL with a test DSN:
//
//	MNEMOS_RERANK_EVAL=1 go test ./internal/storage -run TestRerank2CDualBackendSwitchLatency -v
//	MNEMOS_RERANK_EVAL=1 MNEMOS_PG_TEST_DSN=postgres://... go test ./internal/storage -run TestRerank2CDualBackendSwitchLatency -v
func TestRerank2CDualBackendSwitchLatency(t *testing.T) {
	if os.Getenv("MNEMOS_RERANK_EVAL") != "1" {
		t.Skip("set MNEMOS_RERANK_EVAL=1 (and MNEMOS_PG_TEST_DSN for PostgreSQL) to run the dual-backend rerank latency evaluation")
	}
	corpus := loadRerank2CCorpus(t)
	backend := newDualBackend(t)
	db := backend.openOptions(Options{MaxOpenConns: 32, MaxIdleConns: 16})
	seedRerank2CCorpus(t, db, corpus, true)
	clock := newRerankTestClock(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	var positiveQueries []string
	for _, q := range corpus.Queries {
		if !q.NoAnswer && len(q.Relevant) > 0 {
			positiveQueries = append(positiveQueries, q.Query)
		}
	}
	if len(positiveQueries) == 0 {
		t.Fatal("corpus has no positive queries")
	}

	tickNs := 1e9 / float64(clock.frequency)
	t.Logf("RERANK_E2E_CONFIG backend=%s corpus_version=%s synthetic_vectors=true vector_model=%s vector_dim=%d vector=%v notice=%s timer=%s freq=%d tick_ns=%.4f warmup=%s warmup_pairs_per_worker=%d warmup_mode=%s measured_pairs=%d concurrencies=1,4,16 modes=keyword_fts,hybrid_synthetic",
		backend.name(), corpus.Version, rerank2CEvalEmbeddingModel, len(rerank2CSyntheticVector()), rerank2CSyntheticVector(), rerank2CEvalSyntheticVectorNotice,
		clock.name, clock.frequency, tickNs, rerank2CEvalWarmupDescription, rerank2CEvalWarmupPairsPerWorker, "per-scenario-before-measurement", rerank2CEvalMeasuredPairs)

	type evalMode struct {
		name     string
		hybrid   bool
		expected memory.RetrievalMode
	}
	modes := []evalMode{
		{name: "keyword_fts", expected: memory.RetrievalFTS},
		{name: "hybrid_synthetic", hybrid: true, expected: memory.RetrievalHybrid},
	}

	buildService := func(mode evalMode, rerank bool) *memory.Service {
		cfg := memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }, DefaultLimit: 5, RerankEnabled: rerank}
		if mode.hybrid {
			cfg.Embedder = rerank2CSyntheticEmbedder{vec: rerank2CSyntheticVector()}
			cfg.Hybrid = memory.DefaultHybridParams()
		}
		return memory.NewService(cfg)
	}

	call := func(svc *memory.Service, query string) rerank2CEvalCall {
		start := clock.nowFn()
		out, err := svc.SearchOutcome(ctx, memory.SearchInput{
			Query: query, AgentID: rerank2CEvalAgentID, Project: rerank2CEvalProject, Limit: 5,
		})
		end := clock.nowFn()
		result := rerank2CEvalCall{durationNs: clock.durationNs(end - start)}
		if err != nil {
			result.errText = err.Error()
			return result
		}
		result.mode = out.Mode
		result.empty = len(out.Results) == 0
		return result
	}

	for _, mode := range modes {
		offSvc := buildService(mode, false)
		onSvc := buildService(mode, true)
		for _, concurrency := range []int{1, 4, 16} {
			warmupRes := make([]rerank2CEvalWorkerResult, concurrency)
			var warmupWG sync.WaitGroup
			for worker := 0; worker < concurrency; worker++ {
				warmupWG.Add(1)
				go func(worker int) {
					defer warmupWG.Done()
					res := &warmupRes[worker]
					observeWarmup := func(callResult rerank2CEvalCall) {
						if callResult.errText != "" {
							res.warmupErrors++
							if res.warmupFirstError == "" {
								res.warmupFirstError = callResult.errText
							}
						}
					}
					for p := 0; p < rerank2CEvalWarmupPairsPerWorker; p++ {
						query := positiveQueries[(worker*rerank2CEvalWarmupPairsPerWorker+p)%len(positiveQueries)]
						if (worker+p)%2 == 0 {
							observeWarmup(call(offSvc, query))
							observeWarmup(call(onSvc, query))
						} else {
							observeWarmup(call(onSvc, query))
							observeWarmup(call(offSvc, query))
						}
					}
				}(worker)
			}
			warmupWG.Wait()
			warmupErrors := 0
			warmupFirstError := ""
			for _, res := range warmupRes {
				warmupErrors += res.warmupErrors
				if warmupFirstError == "" {
					warmupFirstError = res.warmupFirstError
				}
			}

			offDur := make([]int64, rerank2CEvalMeasuredPairs)
			onDur := make([]int64, rerank2CEvalMeasuredPairs)
			measuredRes := make([]rerank2CEvalWorkerResult, concurrency)
			var measuredWG sync.WaitGroup
			for worker := 0; worker < concurrency; worker++ {
				measuredWG.Add(1)
				go func(worker int) {
					defer measuredWG.Done()
					res := &measuredRes[worker]
					observe := func(callResult rerank2CEvalCall) {
						if callResult.errText != "" {
							res.errors++
							if res.firstError == "" {
								res.firstError = callResult.errText
							}
							return
						}
						if callResult.mode == memory.RetrievalFTS {
							res.ftsResults++
						} else if callResult.mode == memory.RetrievalHybrid {
							res.hybridResults++
						}
						if callResult.mode != mode.expected {
							res.modeMismatches++
						}
						if callResult.empty {
							res.emptyResults++
						}
					}
					for p := worker; p < rerank2CEvalMeasuredPairs; p += concurrency {
						query := positiveQueries[p%len(positiveQueries)]
						var offCall, onCall rerank2CEvalCall
						if p%2 == 0 {
							offCall = call(offSvc, query)
							onCall = call(onSvc, query)
						} else {
							onCall = call(onSvc, query)
							offCall = call(offSvc, query)
						}
						offDur[p] = offCall.durationNs
						onDur[p] = onCall.durationNs
						observe(offCall)
						observe(onCall)
					}
				}(worker)
			}
			measuredWG.Wait()

			errorsCount, modeMismatches, ftsResults, hybridResults, emptyResults := 0, 0, 0, 0, 0
			firstError := ""
			for _, res := range measuredRes {
				errorsCount += res.errors
				modeMismatches += res.modeMismatches
				ftsResults += res.ftsResults
				hybridResults += res.hybridResults
				emptyResults += res.emptyResults
				if firstError == "" {
					firstError = res.firstError
				}
			}

			offSorted := rerank2CEvalSorted(offDur)
			onSorted := rerank2CEvalSorted(onDur)
			pairedDelta := make([]int64, rerank2CEvalMeasuredPairs)
			for i := range pairedDelta {
				pairedDelta[i] = onDur[i] - offDur[i]
			}
			pairedSorted := rerank2CEvalSorted(pairedDelta)
			offP50 := rerank2CEvalPercentile(offSorted, 0.50)
			offP95 := rerank2CEvalPercentile(offSorted, 0.95)
			offP99 := rerank2CEvalPercentile(offSorted, 0.99)
			onP50 := rerank2CEvalPercentile(onSorted, 0.50)
			onP95 := rerank2CEvalPercentile(onSorted, 0.95)
			onP99 := rerank2CEvalPercentile(onSorted, 0.99)
			deltaP95 := onP95 - offP95
			pairedP50 := rerank2CEvalPercentile(pairedSorted, 0.50)
			pairedP95 := rerank2CEvalPercentile(pairedSorted, 0.95)
			pairedP99 := rerank2CEvalPercentile(pairedSorted, 0.99)
			t.Logf("RERANK_E2E backend=%s corpus_version=%s mode=%s expected_mode=%s concurrency=%d warmup_pairs_per_worker=%d warmup_errors=%d measured_pairs=%d total_timed_calls=%d off_p50_ms=%.4f off_p95_ms=%.4f off_p99_ms=%.4f off_max_ms=%.4f on_p50_ms=%.4f on_p95_ms=%.4f on_p99_ms=%.4f on_max_ms=%.4f delta_p95_ms=%.4f paired_delta_p50_ms=%.4f paired_delta_p95_ms=%.4f paired_delta_p99_ms=%.4f errors=%d mode_mismatches=%d fts_results=%d hybrid_results=%d empty_results=%d warmup_first_error=%q first_error=%q",
				backend.name(), corpus.Version, mode.name, mode.expected, concurrency, rerank2CEvalWarmupPairsPerWorker, warmupErrors, rerank2CEvalMeasuredPairs, rerank2CEvalMeasuredPairs*2,
				rerank2CEvalMs(offP50), rerank2CEvalMs(offP95), rerank2CEvalMs(offP99), rerank2CEvalMs(offSorted[len(offSorted)-1]),
				rerank2CEvalMs(onP50), rerank2CEvalMs(onP95), rerank2CEvalMs(onP99), rerank2CEvalMs(onSorted[len(onSorted)-1]),
				rerank2CEvalMs(deltaP95), rerank2CEvalMs(pairedP50), rerank2CEvalMs(pairedP95), rerank2CEvalMs(pairedP99),
				errorsCount, modeMismatches, ftsResults, hybridResults, emptyResults, warmupFirstError, firstError)

			if warmupErrors > 0 {
				t.Errorf("backend=%s mode=%s concurrency=%d warmup errors=%d first=%q", backend.name(), mode.name, concurrency, warmupErrors, warmupFirstError)
			}
			if errorsCount > 0 {
				t.Errorf("backend=%s mode=%s concurrency=%d errors=%d first=%q", backend.name(), mode.name, concurrency, errorsCount, firstError)
			}
			if modeMismatches > 0 {
				t.Errorf("backend=%s mode=%s concurrency=%d mode mismatches=%d expected=%s", backend.name(), mode.name, concurrency, modeMismatches, mode.expected)
			}
			if emptyResults > 0 {
				t.Errorf("backend=%s mode=%s concurrency=%d empty results=%d", backend.name(), mode.name, concurrency, emptyResults)
			}
			if deltaP95 > int64(5*time.Millisecond) {
				t.Errorf("backend=%s mode=%s concurrency=%d P95 increment %.4fms exceeds 5ms", backend.name(), mode.name, concurrency, rerank2CEvalMs(deltaP95))
			}
		}
	}
}
