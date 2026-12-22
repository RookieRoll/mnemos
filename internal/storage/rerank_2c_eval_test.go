package storage

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

const (
	rerank2CEvalAgentID       = "rerank-eval"
	rerank2CEvalProject       = "rerank-eval"
	rerank2CEvalLatencyModel  = "rerank-2c-synthetic-v1"
	rerank2CEvalDefaultRounds = 3
	rerank2CEvalDefaultPairs  = 1000
	rerank2CEvalDefaultWarmup = 5
)

type rerank2CCorpusDoc struct {
	ID         string    `json:"id"`
	Title      string    `json:"title"`
	Content    string    `json:"content"`
	Type       string    `json:"type"`
	Importance int       `json:"importance"`
	TrustTier  string    `json:"trust_tier"`
	Embedding  []float32 `json:"embedding"`
}

type rerank2CCorpusQuery struct {
	ID        string    `json:"id"`
	Query     string    `json:"query"`
	Relevant  []string  `json:"relevant"`
	NoAnswer  bool      `json:"no_answer"`
	Kind      string    `json:"kind"`
	Embedding []float32 `json:"embedding"`
}

type rerank2CCorpus struct {
	Version        string                `json:"version"`
	Description    string                `json:"description"`
	EmbeddingModel string                `json:"embedding_model"`
	Documents      []rerank2CCorpusDoc   `json:"documents"`
	Queries        []rerank2CCorpusQuery `json:"queries"`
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

// rerank2CLatencySyntheticVector is an explicitly synthetic fixture vector;
// the quality corpus carries its own distinguishable synthetic vectors.
func rerank2CLatencySyntheticVector() []float32 { return []float32{1, 0, 0, 0} }

type rerank2CLatencyEmbedder struct{ vec []float32 }

func (e rerank2CLatencyEmbedder) Embed(context.Context, string) ([]float32, error) {
	return e.vec, nil
}
func (e rerank2CLatencyEmbedder) Dimension() int { return len(e.vec) }
func (e rerank2CLatencyEmbedder) Model() string  { return rerank2CEvalLatencyModel }

type rerank2CQualityEmbedder struct {
	model   string
	vectors map[string][]float32
	dim     int
}

func (e rerank2CQualityEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if vector, ok := e.vectors[text]; ok {
		return append([]float32(nil), vector...), nil
	}
	return make([]float32, e.dim), nil
}
func (e rerank2CQualityEmbedder) Dimension() int { return e.dim }
func (e rerank2CQualityEmbedder) Model() string  { return e.model }

func seedRerank2CCorpus(t *testing.T, db *DB, corpus rerank2CCorpus, latencyOverrides bool) {
	t.Helper()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	for _, doc := range corpus.Documents {
		trust := memory.TrustCurated
		if doc.TrustTier == "raw" {
			trust = memory.TrustRaw
		}
		o := &memory.Observation{
			ID: doc.ID, AgentID: rerank2CEvalAgentID, Project: rerank2CEvalProject, Title: doc.Title, Content: doc.Content,
			Type: memory.ObsType(doc.Type), Importance: doc.Importance, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: trust,
		}
		switch {
		case latencyOverrides:
			o.Embedding = rerank2CLatencySyntheticVector()
			o.EmbeddingModel = rerank2CEvalLatencyModel
		case len(doc.Embedding) > 0:
			o.Embedding = append([]float32(nil), doc.Embedding...)
			o.EmbeddingModel = corpus.EmbeddingModel
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", doc.ID, err)
		}
	}
}

type rerank2CMetrics struct {
	hit1, hit5, mrr5 float64
	positive         int
	noAnswer         int
	noAnswerFP       int
	ftsResults       int
	hybridResults    int
	modeMismatches   int
}

func evaluateRerank2CQueries(t *testing.T, svc *memory.Service, ctx context.Context, queries []rerank2CCorpusQuery, limit int, expectedMode memory.RetrievalMode) rerank2CMetrics {
	t.Helper()
	var m rerank2CMetrics
	for _, q := range queries {
		out, err := svc.SearchOutcome(ctx, memory.SearchInput{
			Query: q.Query, AgentID: rerank2CEvalAgentID, Project: rerank2CEvalProject, Limit: limit,
		})
		if err != nil {
			t.Fatalf("query %s: %v", q.ID, err)
		}
		if out.Mode == memory.RetrievalFTS {
			m.ftsResults++
		} else if out.Mode == memory.RetrievalHybrid {
			m.hybridResults++
		}
		if out.Mode != expectedMode {
			m.modeMismatches++
		}
		if q.NoAnswer {
			m.noAnswer++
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

func rerank2CQueriesOfKind(corpus rerank2CCorpus, kinds ...string) []rerank2CCorpusQuery {
	allowed := map[string]bool{}
	for _, kind := range kinds {
		allowed[kind] = true
	}
	out := make([]rerank2CCorpusQuery, 0)
	for _, q := range corpus.Queries {
		if allowed[q.Kind] {
			out = append(out, q)
		}
	}
	return out
}

// TestRerank2CDualBackendSwitchEvaluation is the reproducible SQLite/PostgreSQL
// quality switch comparison prepared for later dedicated acceptance. It is
// opt-in so ordinary pure-Go unit runs do not open a database; a skip is not a
// pass. The expanded fixture covers exact, non-exact, coverage, distance,
// long-content, negative/raw-quarantine, and distinguishable synthetic-vector
// hybrid samples. All labels/vectors are synthetic test fixtures, not
// production relevance data.
//
//	MNEMOS_RERANK_EVAL=1 go test ./internal/storage -run TestRerank2CDualBackendSwitchEvaluation -v
//	MNEMOS_RERANK_EVAL=1 MNEMOS_PG_TEST_DSN=postgres://... go test ./internal/storage -run TestRerank2CDualBackendSwitchEvaluation -v
func TestRerank2CDualBackendSwitchEvaluation(t *testing.T) {
	if os.Getenv("MNEMOS_RERANK_EVAL") != "1" {
		t.Skip("set MNEMOS_RERANK_EVAL=1 (and MNEMOS_PG_TEST_DSN for PostgreSQL) to run the dual-backend rerank evaluation; skip is not a pass")
	}
	corpus := loadRerank2CCorpus(t)
	backend := newDualBackend(t)
	db := backend.open()
	seedRerank2CCorpus(t, db, corpus, false)
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

	offSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	onSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }, RerankEnabled: true})
	off := evaluateRerank2CQueries(t, offSvc, ctx, corpus.Queries, 5, memory.RetrievalFTS)
	on := evaluateRerank2CQueries(t, onSvc, ctx, corpus.Queries, 5, memory.RetrievalFTS)
	t.Logf("RERANK_EVAL backend=%s version=%s mode=keyword_fts embedding_model=none synthetic_labels=true fixture_only=true positive=%d no_answer_queries=%d off_hit1=%.4f on_hit1=%.4f off_hit5=%.4f on_hit5=%.4f off_mrr5=%.4f on_mrr5=%.4f no_answer_off=%d no_answer_on=%d fts_results=%d/%d hybrid_results=%d/%d mode_mismatches=%d/%d",
		backend.name(), corpus.Version, off.positive, off.noAnswer,
		off.hit1, on.hit1, off.hit5, on.hit5, off.mrr5, on.mrr5, off.noAnswerFP, on.noAnswerFP,
		off.ftsResults, on.ftsResults, off.hybridResults, on.hybridResults, off.modeMismatches, on.modeMismatches)
	for _, kind := range []string{"exact", "nonexact", "coverage", "distance", "long", "hybrid"} {
		subset := rerank2CQueriesOfKind(corpus, kind)
		kOff := evaluateRerank2CQueries(t, offSvc, ctx, subset, 5, memory.RetrievalFTS)
		kOn := evaluateRerank2CQueries(t, onSvc, ctx, subset, 5, memory.RetrievalFTS)
		t.Logf("RERANK_EVAL backend=%s mode=keyword_fts kind=%s positive=%d off_hit1=%.4f on_hit1=%.4f off_hit5=%.4f on_hit5=%.4f off_mrr5=%.4f on_mrr5=%.4f",
			backend.name(), kind, kOff.positive, kOff.hit1, kOn.hit1, kOff.hit5, kOn.hit5, kOff.mrr5, kOn.mrr5)
	}
	if off.modeMismatches > 0 || on.modeMismatches > 0 {
		t.Fatalf("keyword mode mismatch on %s: off=%d on=%d", backend.name(), off.modeMismatches, on.modeMismatches)
	}
	if on.hit1 <= off.hit1 {
		t.Fatalf("target Hit@1 did not improve on %s keyword: off=%.4f on=%.4f", backend.name(), off.hit1, on.hit1)
	}
	if on.hit5 < off.hit5 {
		t.Fatalf("Hit@5 dropped on %s keyword: off=%.4f on=%.4f", backend.name(), off.hit5, on.hit5)
	}
	if on.mrr5 < off.mrr5 {
		t.Fatalf("MRR@5 dropped on %s keyword: off=%.4f on=%.4f", backend.name(), off.mrr5, on.mrr5)
	}
	if on.noAnswerFP > off.noAnswerFP {
		t.Fatalf("no-answer false positives increased on %s keyword: off=%d on=%d", backend.name(), off.noAnswerFP, on.noAnswerFP)
	}

	hybridQueries := rerank2CQueriesOfKind(corpus, "hybrid")
	queryVectors := map[string][]float32{}
	dim := 0
	for _, q := range hybridQueries {
		if len(q.Embedding) == 0 {
			t.Fatalf("hybrid query %s missing synthetic embedding", q.ID)
		}
		if dim == 0 {
			dim = len(q.Embedding)
		} else if len(q.Embedding) != dim {
			t.Fatalf("hybrid query %s embedding dim=%d want %d", q.ID, len(q.Embedding), dim)
		}
		queryVectors[q.Query] = append([]float32(nil), q.Embedding...)
	}
	if len(hybridQueries) == 0 || dim == 0 {
		t.Fatal("corpus has no hybrid synthetic vector queries")
	}
	qualityEmbedder := rerank2CQualityEmbedder{model: corpus.EmbeddingModel, vectors: queryVectors, dim: dim}
	offHybrid := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }, Embedder: qualityEmbedder, Hybrid: memory.DefaultHybridParams()})
	onHybrid := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }, Embedder: qualityEmbedder, Hybrid: memory.DefaultHybridParams(), RerankEnabled: true})
	hOff := evaluateRerank2CQueries(t, offHybrid, ctx, hybridQueries, 5, memory.RetrievalHybrid)
	hOn := evaluateRerank2CQueries(t, onHybrid, ctx, hybridQueries, 5, memory.RetrievalHybrid)
	t.Logf("RERANK_EVAL backend=%s version=%s mode=hybrid_synthetic embedding_model=%s vector_dim=%d synthetic_vectors=true distinguishable=true fixture_only=true limitation=not_production_relevance positive=%d off_hit1=%.4f on_hit1=%.4f off_hit5=%.4f on_hit5=%.4f off_mrr5=%.4f on_mrr5=%.4f fts_results=%d/%d hybrid_results=%d/%d mode_mismatches=%d/%d",
		backend.name(), corpus.Version, corpus.EmbeddingModel, dim, hOff.positive,
		hOff.hit1, hOn.hit1, hOff.hit5, hOn.hit5, hOff.mrr5, hOn.mrr5,
		hOff.ftsResults, hOn.ftsResults, hOff.hybridResults, hOn.hybridResults, hOff.modeMismatches, hOn.modeMismatches)
	for _, q := range hybridQueries {
		t.Logf("RERANK_EVAL backend=%s hybrid_vector query=%s query_vector=%v relevant=%v relevant_doc_vector=%v",
			backend.name(), q.Query, q.Embedding, q.Relevant, func() []float32 {
				for _, d := range corpus.Documents {
					if len(q.Relevant) > 0 && d.ID == q.Relevant[0] {
						return d.Embedding
					}
				}
				return nil
			}())
	}
	if hOff.modeMismatches > 0 || hOn.modeMismatches > 0 {
		t.Fatalf("hybrid mode mismatch on %s: off=%d on=%d", backend.name(), hOff.modeMismatches, hOn.modeMismatches)
	}
	if hOn.hit1 <= hOff.hit1 {
		t.Fatalf("target Hit@1 did not improve on %s hybrid synthetic: off=%.4f on=%.4f", backend.name(), hOff.hit1, hOn.hit1)
	}
	if hOn.hit5 < hOff.hit5 {
		t.Fatalf("Hit@5 dropped on %s hybrid synthetic: off=%.4f on=%.4f", backend.name(), hOff.hit5, hOn.hit5)
	}
	if hOn.mrr5 < hOff.mrr5 {
		t.Fatalf("MRR@5 dropped on %s hybrid synthetic: off=%.4f on=%.4f", backend.name(), hOff.mrr5, hOn.mrr5)
	}
}

type rerank2CStoreCounts struct {
	Search            int64
	ListEmbeddings    int64
	Neighbors         int64
	Contradictors     int64
	UtilityEvidence   int64
	VisibilityRecheck int64
}

func (c rerank2CStoreCounts) total() int64 {
	return c.Search + c.ListEmbeddings + c.Neighbors + c.Contradictors + c.UtilityEvidence + c.VisibilityRecheck
}

func (c rerank2CStoreCounts) String() string {
	return fmt.Sprintf("search=%d,list_embeddings=%d,neighbors=%d,contradictors=%d,utility=%d,visibility_recheck=%d,total=%d",
		c.Search, c.ListEmbeddings, c.Neighbors, c.Contradictors, c.UtilityEvidence, c.VisibilityRecheck, c.total())
}

type rerank2CStoreCounters struct {
	search            atomic.Int64
	listEmbeddings    atomic.Int64
	neighbors         atomic.Int64
	contradictors     atomic.Int64
	utilityEvidence   atomic.Int64
	visibilityRecheck atomic.Int64
}

func (c *rerank2CStoreCounters) snapshot() rerank2CStoreCounts {
	return rerank2CStoreCounts{
		Search:            c.search.Load(),
		ListEmbeddings:    c.listEmbeddings.Load(),
		Neighbors:         c.neighbors.Load(),
		Contradictors:     c.contradictors.Load(),
		UtilityEvidence:   c.utilityEvidence.Load(),
		VisibilityRecheck: c.visibilityRecheck.Load(),
	}
}

func (c *rerank2CStoreCounters) reset() {
	c.search.Store(0)
	c.listEmbeddings.Store(0)
	c.neighbors.Store(0)
	c.contradictors.Store(0)
	c.utilityEvidence.Store(0)
	c.visibilityRecheck.Store(0)
}

// No raw SQL statement counter exists in storage.DB (it exposes *sql.DB but
// no query hooks or statement metrics). Counting here is therefore at the
// memory.Store interface boundary: one Search call may execute multiple SQL
// statements. The wrapper preserves the real store's optional interfaces so
// Service takes the same GraphSearchReader/UtilityReader/visibility paths it
// takes with the unwrapped obsStore.
var (
	_ memory.GraphSearchReader         = (*rerank2CCountingStore)(nil)
	_ memory.UtilityReader             = (*rerank2CCountingStore)(nil)
	_ memory.ReadVisibilityRechecker   = (*rerank2CCountingStore)(nil)
	_ memory.ReadVisibilityRecheckerAt = (*rerank2CCountingStore)(nil)
	_ memory.GraphSearchReader         = (*obsStore)(nil)
	_ memory.UtilityReader             = (*obsStore)(nil)
	_ memory.ReadVisibilityRechecker   = (*obsStore)(nil)
	_ memory.ReadVisibilityRecheckerAt = (*obsStore)(nil)
)

type rerank2CCountingStore struct {
	memory.Store
	counters *rerank2CStoreCounters
}

func newRerank2CCountingStore(inner memory.Store) (*rerank2CCountingStore, *rerank2CStoreCounters) {
	counters := &rerank2CStoreCounters{}
	return &rerank2CCountingStore{Store: inner, counters: counters}, counters
}

func (s *rerank2CCountingStore) Search(ctx context.Context, in memory.SearchInput) ([]memory.SearchResult, error) {
	s.counters.search.Add(1)
	return s.Store.Search(ctx, in)
}

func (s *rerank2CCountingStore) ListEmbeddings(ctx context.Context, in memory.SearchInput) ([]memory.Observation, error) {
	s.counters.listEmbeddings.Add(1)
	return s.Store.ListEmbeddings(ctx, in)
}

func (s *rerank2CCountingStore) ListNeighborsFor(ctx context.Context, ids []string, perParent int) ([]memory.Neighbour, error) {
	s.counters.neighbors.Add(1)
	return s.Store.ListNeighborsFor(ctx, ids, perParent)
}

func (s *rerank2CCountingStore) ListNeighborsForSearch(ctx context.Context, ids []string, in memory.SearchInput, perParent int) ([]memory.Neighbour, error) {
	s.counters.neighbors.Add(1)
	if graphStore, ok := s.Store.(memory.GraphSearchReader); ok {
		return graphStore.ListNeighborsForSearch(ctx, ids, in, perParent)
	}
	return s.Store.ListNeighborsFor(ctx, ids, perParent)
}

func (s *rerank2CCountingStore) ListContradictors(ctx context.Context, ids []string) ([]memory.Contradictor, error) {
	s.counters.contradictors.Add(1)
	return s.Store.ListContradictors(ctx, ids)
}

func (s *rerank2CCountingStore) ListContradictorsForSearch(ctx context.Context, ids []string, in memory.SearchInput) ([]memory.Contradictor, error) {
	s.counters.contradictors.Add(1)
	if graphStore, ok := s.Store.(memory.GraphSearchReader); ok {
		return graphStore.ListContradictorsForSearch(ctx, ids, in)
	}
	return s.Store.ListContradictors(ctx, ids)
}

func (s *rerank2CCountingStore) UtilityEvidence(ctx context.Context, agentID, project string, ids []string) (map[string]memory.UtilityEvidence, error) {
	s.counters.utilityEvidence.Add(1)
	if reader, ok := s.Store.(memory.UtilityReader); ok {
		return reader.UtilityEvidence(ctx, agentID, project, ids)
	}
	return map[string]memory.UtilityEvidence{}, nil
}

func (s *rerank2CCountingStore) RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error) {
	s.counters.visibilityRecheck.Add(1)
	if checker, ok := s.Store.(memory.ReadVisibilityRechecker); ok {
		return checker.RecheckReadVisible(ctx, id, scope, agentID, project, includeRaw, includeStale, at)
	}
	return false, fmt.Errorf("rerank eval counting store: visibility recheck unavailable")
}

func (s *rerank2CCountingStore) RecheckReadVisibleAt(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, asOf, now time.Time) (bool, error) {
	s.counters.visibilityRecheck.Add(1)
	if checker, ok := s.Store.(memory.ReadVisibilityRecheckerAt); ok {
		return checker.RecheckReadVisibleAt(ctx, id, scope, agentID, project, includeRaw, includeStale, asOf, now)
	}
	if checker, ok := s.Store.(memory.ReadVisibilityRechecker); ok {
		at := asOf
		if at.IsZero() {
			at = now
		}
		return checker.RecheckReadVisible(ctx, id, scope, agentID, project, includeRaw, includeStale, at)
	}
	return false, fmt.Errorf("rerank eval counting store: visibility recheck unavailable")
}

type rerank2CEvalMode struct {
	name     string
	hybrid   bool
	expected memory.RetrievalMode
}

type rerank2CEvalScenario struct {
	name        string
	mode        rerank2CEvalMode
	concurrency int
	utilityOn   bool
	limit       int
}

func rerank2CEvalEnvInt(t *testing.T, name string, fallback, minimum int) int {
	t.Helper()
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < minimum {
		t.Fatalf("invalid %s=%q: want integer >= %d", name, raw, minimum)
	}
	return value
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

func rerank2CEvalJoinInt64(values []int64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = strconv.FormatInt(value, 10)
	}
	return strings.Join(parts, ",")
}

type rerank2CEvalCall struct {
	durationNs int64
	errText    string
	mode       memory.RetrievalMode
	empty      bool
	longText   bool
}

type rerank2CEvalWorkerResult struct {
	errors           int
	firstError       string
	modeMismatches   int
	ftsResults       int
	hybridResults    int
	emptyResults     int
	longCalls        int
	warmupErrors     int
	warmupFirstError string
}

type rerank2CResourceResult struct {
	requests       int64
	cpuUserNs      int64
	cpuKernelNs    int64
	cpuOK          bool
	allocBytes     uint64
	allocObjects   uint64
	gcPauseNs      uint64
	gcCount        uint32
	wallNs         int64
	errors         int
	firstError     string
	modeMismatches int
	emptyResults   int
	longCalls      int
}

func (a rerank2CResourceResult) merge(b rerank2CResourceResult) rerank2CResourceResult {
	if a.requests == 0 {
		return b
	}
	a.requests += b.requests
	a.cpuUserNs += b.cpuUserNs
	a.cpuKernelNs += b.cpuKernelNs
	a.cpuOK = a.cpuOK && b.cpuOK
	a.allocBytes += b.allocBytes
	a.allocObjects += b.allocObjects
	a.gcPauseNs += b.gcPauseNs
	a.gcCount += b.gcCount
	a.wallNs += b.wallNs
	a.errors += b.errors
	a.modeMismatches += b.modeMismatches
	a.emptyResults += b.emptyResults
	a.longCalls += b.longCalls
	if a.firstError == "" {
		a.firstError = b.firstError
	}
	return a
}

func rerank2CResourceFields(r rerank2CResourceResult) string {
	requests := float64(r.requests)
	if requests == 0 {
		requests = 1
	}
	cpuUserMs := float64(r.cpuUserNs) / 1e6
	cpuKernelMs := float64(r.cpuKernelNs) / 1e6
	cpuTotalMs := cpuUserMs + cpuKernelMs
	allocBytesPerRequest := float64(r.allocBytes) / requests
	allocObjectsPerRequest := float64(r.allocObjects) / requests
	gcPauseMs := float64(r.gcPauseNs) / 1e6
	return fmt.Sprintf("requests=%d cpu_available=%t cpu_user_ms=%.4f cpu_kernel_ms=%.4f cpu_total_ms=%.4f cpu_ms_per_request=%.6f alloc_bytes=%d alloc_objects=%d alloc_bytes_per_request=%.3f alloc_objects_per_request=%.3f gc_pause_ms=%.4f gc_pause_ms_per_request=%.6f gc_count=%d wall_ms=%.4f errors=%d mode_mismatches=%d empty_results=%d long_text_calls=%d first_error=%q",
		r.requests, r.cpuOK, cpuUserMs, cpuKernelMs, cpuTotalMs, cpuTotalMs/requests,
		r.allocBytes, r.allocObjects, allocBytesPerRequest, allocObjectsPerRequest,
		gcPauseMs, gcPauseMs/requests, r.gcCount, rerank2CEvalMs(r.wallNs),
		r.errors, r.modeMismatches, r.emptyResults, r.longCalls, r.firstError)
}

func rerank2CEvalWorkloadQueries(corpus rerank2CCorpus) ([]string, string) {
	var positiveQueries []string
	longQuery := ""
	for _, q := range corpus.Queries {
		if !q.NoAnswer && len(q.Relevant) > 0 {
			positiveQueries = append(positiveQueries, q.Query)
			if q.Kind == "long" {
				longQuery = q.Query
			}
		}
	}
	if len(positiveQueries) == 0 || longQuery == "" {
		return nil, ""
	}
	workloadQueries := []string{longQuery}
	for _, q := range positiveQueries {
		if q != longQuery {
			workloadQueries = append(workloadQueries, q)
		}
	}
	return workloadQueries, longQuery
}

func rerank2CEvalBuildService(sc rerank2CEvalScenario, store memory.Store, now time.Time, rerank bool) *memory.Service {
	cfg := memory.Config{
		Store: store, Clock: func() time.Time { return now }, DefaultLimit: 5,
		UtilityEnabled: sc.utilityOn, RerankEnabled: rerank,
	}
	if sc.mode.hybrid {
		cfg.Embedder = rerank2CLatencyEmbedder{vec: rerank2CLatencySyntheticVector()}
		cfg.Hybrid = memory.DefaultHybridParams()
	}
	return memory.NewService(cfg)
}

func rerank2CEvalMakeCall(ctx context.Context, sc rerank2CEvalScenario, longQuery string, clock rerankTestClock) func(*memory.Service, string) rerank2CEvalCall {
	return func(svc *memory.Service, query string) rerank2CEvalCall {
		start := clock.nowFn()
		out, err := svc.SearchOutcome(ctx, memory.SearchInput{
			Query: query, AgentID: rerank2CEvalAgentID, Project: rerank2CEvalProject, Limit: sc.limit,
		})
		end := clock.nowFn()
		result := rerank2CEvalCall{durationNs: clock.durationNs(end - start), longText: query == longQuery}
		if err != nil {
			result.errText = err.Error()
			return result
		}
		result.mode = out.Mode
		result.empty = len(out.Results) == 0
		return result
	}
}

func rerank2CEvalWarmup(sc rerank2CEvalScenario, workloadQueries []string, warmupPairs int, firstSvc, secondSvc *memory.Service, call func(*memory.Service, string) rerank2CEvalCall) (int, string) {
	if warmupPairs <= 0 {
		return 0, ""
	}
	warmupRes := make([]rerank2CEvalWorkerResult, sc.concurrency)
	var warmupWG sync.WaitGroup
	for worker := 0; worker < sc.concurrency; worker++ {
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
			for p := 0; p < warmupPairs; p++ {
				query := workloadQueries[(worker*warmupPairs+p)%len(workloadQueries)]
				if (worker+p)%2 == 0 {
					observeWarmup(call(firstSvc, query))
					observeWarmup(call(secondSvc, query))
				} else {
					observeWarmup(call(secondSvc, query))
					observeWarmup(call(firstSvc, query))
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
	return warmupErrors, warmupFirstError
}

type rerank2CEvalPairRoundResult struct {
	firstTimes     []int64
	secondTimes    []int64
	firstCounts    []int
	secondCounts   []int
	errors         int
	firstError     string
	modeMismatches int
	ftsResults     int
	hybridResults  int
	emptyResults   int
	longCalls      int
}

// rerank2CEvalRunPairedRound executes one timed round using the shared pair
// measurement path. Task q/p selection and arm order come solely from the
// logical task number (round*pairs+p) via rerank2CEvalPairTaskAt; workers only
// choose which unclaimed task number to execute next.
func rerank2CEvalRunPairedRound(sc rerank2CEvalScenario, workloadQueries []string, round, pairs int, longQuery string, firstSvc, secondSvc *memory.Service, call func(*memory.Service, string) rerank2CEvalCall) rerank2CEvalPairRoundResult {
	out := rerank2CEvalPairRoundResult{
		firstTimes:  make([]int64, pairs),
		secondTimes: make([]int64, pairs),
	}
	out.firstCounts, out.secondCounts = rerank2CEvalPairOrderCounts(round*pairs, pairs, len(workloadQueries))
	measuredRes := make([]rerank2CEvalWorkerResult, sc.concurrency)
	var measuredWG sync.WaitGroup
	for worker := 0; worker < sc.concurrency; worker++ {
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
				if callResult.mode != sc.mode.expected {
					res.modeMismatches++
				}
				if callResult.empty {
					res.emptyResults++
				}
				if callResult.longText {
					res.longCalls++
				}
			}
			for p := worker; p < pairs; p += sc.concurrency {
				task := rerank2CEvalPairTaskAt(round*pairs+p, len(workloadQueries))
				query := workloadQueries[task.QueryIndex]
				var firstCall, secondCall rerank2CEvalCall
				if task.FirstBeforeSecond {
					firstCall = call(firstSvc, query)
					secondCall = call(secondSvc, query)
				} else {
					secondCall = call(secondSvc, query)
					firstCall = call(firstSvc, query)
				}
				out.firstTimes[p] = firstCall.durationNs
				out.secondTimes[p] = secondCall.durationNs
				observe(firstCall)
				observe(secondCall)
			}
		}(worker)
	}
	measuredWG.Wait()
	for _, res := range measuredRes {
		out.errors += res.errors
		out.modeMismatches += res.modeMismatches
		out.ftsResults += res.ftsResults
		out.hybridResults += res.hybridResults
		out.emptyResults += res.emptyResults
		out.longCalls += res.longCalls
		if out.firstError == "" {
			out.firstError = res.firstError
		}
	}
	return out
}

// TestRerank2CDualBackendSwitchLatency is the opt-in end-to-end SQLite/PostgreSQL
// paired switch-latency load evaluation for later dedicated acceptance. It
// uses the same labelled corpus and workload for off/on services, alternates
// order per query occurrence using the fixed logical task number
// (per_query_occurrence_parity_v1), warms both services at each concurrency
// (1/4/16), and records
// every error, mode verification, store call count, raw latency, process CPU,
// allocations, and P95 delta with a test-only QPC clock. A skip is not a pass.
//
// Tunables: MNEMOS_RERANK_EVAL=1, optional MNEMOS_PG_TEST_DSN,
// MNEMOS_RERANK_EVAL_WARMUP (default 5 pairs/worker; 0 allowed),
// MNEMOS_RERANK_EVAL_ROUNDS (default 3), MNEMOS_RERANK_EVAL_PAIRS (default 1000
// pairs per round). Representative scenarios cover utility on/off, limit
// 1/5/10/20, concurrency 1/4/16, keyword/hybrid modes, and long-content workload
// without running the full Cartesian product. Hybrid latency vectors are an
// explicitly synthetic fixed 4D vector [1,0,0,0], not production relevance data.
func TestRerank2CDualBackendSwitchLatency(t *testing.T) {
	if os.Getenv("MNEMOS_RERANK_EVAL") != "1" {
		t.Skip("set MNEMOS_RERANK_EVAL=1 (and MNEMOS_PG_TEST_DSN for PostgreSQL) to run the dual-backend rerank latency evaluation; skip is not a pass")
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

	// Keep the long-content query first and include every positive query once;
	// the cyclic workload then exercises it at every concurrency and limit.
	workloadQueries, longQuery := rerank2CEvalWorkloadQueries(corpus)
	if len(workloadQueries) == 0 || longQuery == "" {
		t.Fatal("corpus needs positive queries including a long-content query")
	}

	keywordMode := rerank2CEvalMode{name: "keyword_fts", expected: memory.RetrievalFTS}
	hybridMode := rerank2CEvalMode{name: "hybrid_synthetic", hybrid: true, expected: memory.RetrievalHybrid}
	scenarios := []rerank2CEvalScenario{
		{name: "keyword_c1_limit1", mode: keywordMode, concurrency: 1, utilityOn: false, limit: 1},
		{name: "keyword_c4_limit5_utility_on", mode: keywordMode, concurrency: 4, utilityOn: true, limit: 5},
		{name: "keyword_c16_limit10", mode: keywordMode, concurrency: 16, utilityOn: false, limit: 10},
		{name: "hybrid_c1_limit20", mode: hybridMode, concurrency: 1, utilityOn: false, limit: 20},
		{name: "hybrid_c4_limit5_utility_on", mode: hybridMode, concurrency: 4, utilityOn: true, limit: 5},
		{name: "hybrid_c16_limit5", mode: hybridMode, concurrency: 16, utilityOn: false, limit: 5},
	}
	// Verify the representative scenario matrix covers the requested dimensions
	// without requiring the full Cartesian product.
	seenLimits := map[int]bool{}
	seenConcurrency := map[int]bool{}
	seenUtility := map[bool]bool{}
	seenMode := map[string]bool{}
	for _, sc := range scenarios {
		seenLimits[sc.limit] = true
		seenConcurrency[sc.concurrency] = true
		seenUtility[sc.utilityOn] = true
		seenMode[sc.mode.name] = true
	}
	for _, limit := range []int{1, 5, 10, 20} {
		if !seenLimits[limit] {
			t.Fatalf("scenario matrix missing limit %d", limit)
		}
	}
	for _, concurrency := range []int{1, 4, 16} {
		if !seenConcurrency[concurrency] {
			t.Fatalf("scenario matrix missing concurrency %d", concurrency)
		}
	}
	if !seenUtility[true] || !seenUtility[false] || !seenMode["keyword_fts"] || !seenMode["hybrid_synthetic"] {
		t.Fatal("scenario matrix missing utility or mode coverage")
	}

	tickNs := 1e9 / float64(clock.frequency)
	t.Logf("RERANK_E2E_CONFIG backend=%s corpus_version=%s synthetic_vectors=true vector_model=%s vector_dim=%d vector=%v notice=synthetic_fixed_4d=[1,0,0,0] fixture_only=true timer=%s freq=%d tick_ns=%.4f rounds=%d pairs_per_round=%d warmup_pairs_per_worker=%d concurrency=1,4,16 limits=1,5,10,20 utility=off,on long_query=%q workload_queries=%d scenarios=%d pair_order_method=%s store_call_counting=memory.Store_interface_methods_not_raw_SQL",
		backend.name(), corpus.Version, rerank2CEvalLatencyModel, len(rerank2CLatencySyntheticVector()), rerank2CLatencySyntheticVector(),
		clock.name, clock.frequency, tickNs, rounds, pairs, warmupPairs, longQuery, len(workloadQueries), len(scenarios), rerank2CEvalPairOrderMethod)

	for _, sc := range scenarios {
		offStore, offCounters := newRerank2CCountingStore(db.Observations())
		onStore, onCounters := newRerank2CCountingStore(db.Observations())
		offSvc := rerank2CEvalBuildService(sc, offStore, now, false)
		onSvc := rerank2CEvalBuildService(sc, onStore, now, true)
		call := rerank2CEvalMakeCall(ctx, sc, longQuery, clock)

		if warmupPairs > 0 {
			warmupErrors, warmupFirstError := rerank2CEvalWarmup(sc, workloadQueries, warmupPairs, offSvc, onSvc, call)
			if warmupErrors > 0 {
				t.Errorf("backend=%s scenario=%s warmup errors=%d first=%q", backend.name(), sc.name, warmupErrors, warmupFirstError)
			}
		}
		offCounters.reset()
		onCounters.reset()

		offAll := make([]int64, 0, rounds*pairs)
		onAll := make([]int64, 0, rounds*pairs)
		measuredErrors, measuredFirstError, modeMismatches, ftsResults, hybridResults, emptyResults, longCalls := 0, "", 0, 0, 0, 0, 0
		wallStart := clock.nowFn()

		for round := 0; round < rounds; round++ {
			roundRes := rerank2CEvalRunPairedRound(sc, workloadQueries, round, pairs, longQuery, offSvc, onSvc, call)
			offRound := roundRes.firstTimes
			onRound := roundRes.secondTimes
			measuredErrors += roundRes.errors
			modeMismatches += roundRes.modeMismatches
			ftsResults += roundRes.ftsResults
			hybridResults += roundRes.hybridResults
			emptyResults += roundRes.emptyResults
			longCalls += roundRes.longCalls
			if measuredFirstError == "" {
				measuredFirstError = roundRes.firstError
			}
			for q := range roundRes.firstCounts {
				diff := roundRes.firstCounts[q] - roundRes.secondCounts[q]
				if diff < 0 {
					diff = -diff
				}
				if diff > 1 {
					t.Errorf("backend=%s scenario=%s round=%d query=%d order counts unbalanced first=%d second=%d method=%s",
						backend.name(), sc.name, round+1, q, roundRes.firstCounts[q], roundRes.secondCounts[q], rerank2CEvalPairOrderMethod)
				}
			}
			offAll = append(offAll, offRound...)
			onAll = append(onAll, onRound...)
			t.Logf("RERANK_PAIR_ORDER backend=%s mode=%s scenario=%s concurrency=%d utility=%t limit=%d round=%d method=%s off_then_on_counts=%v on_then_off_counts=%v",
				backend.name(), sc.mode.name, sc.name, sc.concurrency, sc.utilityOn, sc.limit, round+1, rerank2CEvalPairOrderMethod,
				roundRes.firstCounts, roundRes.secondCounts)
			t.Logf("RERANK_E2E_RAW backend=%s mode=%s scenario=%s concurrency=%d utility=%t limit=%d round=%d arm=off samples=%d raw_ns=%s",
				backend.name(), sc.mode.name, sc.name, sc.concurrency, sc.utilityOn, sc.limit, round+1, len(offRound), rerank2CEvalJoinInt64(offRound))
			t.Logf("RERANK_E2E_RAW backend=%s mode=%s scenario=%s concurrency=%d utility=%t limit=%d round=%d arm=on samples=%d raw_ns=%s",
				backend.name(), sc.mode.name, sc.name, sc.concurrency, sc.utilityOn, sc.limit, round+1, len(onRound), rerank2CEvalJoinInt64(onRound))
		}
		wallNs := clock.durationNs(clock.nowFn() - wallStart)
		totalTimedCalls := rounds * pairs * 2

		offCounts := offCounters.snapshot()
		onCounts := onCounters.snapshot()
		offSorted := rerank2CEvalSorted(offAll)
		onSorted := rerank2CEvalSorted(onAll)
		pairedDelta := make([]int64, len(offAll))
		zeroSamples, negativeSamples := 0, 0
		for i := range offAll {
			if offAll[i] == 0 || onAll[i] == 0 {
				zeroSamples++
			}
			if offAll[i] < 0 || onAll[i] < 0 {
				negativeSamples++
			}
			pairedDelta[i] = onAll[i] - offAll[i]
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

		t.Logf("RERANK_E2E backend=%s corpus_version=%s mode=%s expected_mode=%s scenario=%s concurrency=%d utility=%t limit=%d rounds=%d pairs_per_round=%d warmup_pairs_per_worker=%d timer=%s freq=%d tick_ns=%.4f total_timed_calls=%d total_pairs=%d off_n=%d on_n=%d off_p50_ms=%.4f off_p95_ms=%.4f off_p99_ms=%.4f off_max_ms=%.4f on_p50_ms=%.4f on_p95_ms=%.4f on_p99_ms=%.4f on_max_ms=%.4f delta_p95_ms=%.4f paired_delta_p50_ms=%.4f paired_delta_p95_ms=%.4f paired_delta_p99_ms=%.4f zero_samples=%d negative_samples=%d errors=%d mode_mismatches=%d fts_results=%d hybrid_results=%d empty_results=%d long_text_calls=%d long_query=%q first_error=%q store_calls_off={%s} store_calls_on={%s} wall_ms=%.4f pair_order_method=%s",
			backend.name(), corpus.Version, sc.mode.name, sc.mode.expected, sc.name, sc.concurrency, sc.utilityOn, sc.limit, rounds, pairs, warmupPairs,
			clock.name, clock.frequency, tickNs, totalTimedCalls, rounds*pairs,
			len(offAll), len(onAll),
			rerank2CEvalMs(offP50), rerank2CEvalMs(offP95), rerank2CEvalMs(offP99), rerank2CEvalMs(offSorted[len(offSorted)-1]),
			rerank2CEvalMs(onP50), rerank2CEvalMs(onP95), rerank2CEvalMs(onP99), rerank2CEvalMs(onSorted[len(onSorted)-1]),
			rerank2CEvalMs(deltaP95), rerank2CEvalMs(pairedP50), rerank2CEvalMs(pairedP95), rerank2CEvalMs(pairedP99),
			zeroSamples, negativeSamples, measuredErrors, modeMismatches, ftsResults, hybridResults, emptyResults, longCalls,
			longQuery, measuredFirstError, offCounts.String(), onCounts.String(), rerank2CEvalMs(wallNs), rerank2CEvalPairOrderMethod)

		if measuredErrors > 0 {
			t.Errorf("backend=%s scenario=%s errors=%d first=%q", backend.name(), sc.name, measuredErrors, measuredFirstError)
		}
		if modeMismatches > 0 {
			t.Errorf("backend=%s scenario=%s mode mismatches=%d expected=%s", backend.name(), sc.name, modeMismatches, sc.mode.expected)
		}
		expectedResults := totalTimedCalls
		if sc.mode.hybrid {
			if hybridResults != expectedResults || ftsResults != 0 {
				t.Errorf("backend=%s scenario=%s hybrid mode counts fts=%d hybrid=%d want hybrid=%d", backend.name(), sc.name, ftsResults, hybridResults, expectedResults)
			}
		} else if ftsResults != expectedResults || hybridResults != 0 {
			t.Errorf("backend=%s scenario=%s keyword mode counts fts=%d hybrid=%d want fts=%d", backend.name(), sc.name, ftsResults, hybridResults, expectedResults)
		}
		if zeroSamples > 0 || negativeSamples > 0 {
			t.Errorf("backend=%s scenario=%s unreliable timing zero=%d negative=%d", backend.name(), sc.name, zeroSamples, negativeSamples)
		}
		if emptyResults > 0 {
			t.Errorf("backend=%s scenario=%s empty results=%d", backend.name(), sc.name, emptyResults)
		}
		if longCalls == 0 {
			t.Errorf("backend=%s scenario=%s did not execute long-content query %q", backend.name(), sc.name, longQuery)
		}
		if offCounts != onCounts {
			t.Errorf("backend=%s scenario=%s store calls differ: off={%s} on={%s}", backend.name(), sc.name, offCounts, onCounts)
		}
		if offCounts.Search != int64(rounds*pairs) || onCounts.Search != int64(rounds*pairs) {
			t.Errorf("backend=%s scenario=%s search calls off=%d on=%d want=%d", backend.name(), sc.name, offCounts.Search, onCounts.Search, rounds*pairs)
		}
		if sc.utilityOn {
			if offCounts.UtilityEvidence == 0 || onCounts.UtilityEvidence == 0 {
				t.Errorf("backend=%s scenario=%s utility on but utility evidence calls off=%d on=%d", backend.name(), sc.name, offCounts.UtilityEvidence, onCounts.UtilityEvidence)
			}
		} else if offCounts.UtilityEvidence != 0 || onCounts.UtilityEvidence != 0 {
			t.Errorf("backend=%s scenario=%s utility off but utility evidence calls off=%d on=%d", backend.name(), sc.name, offCounts.UtilityEvidence, onCounts.UtilityEvidence)
		}
		if sc.mode.hybrid && (offCounts.ListEmbeddings == 0 || onCounts.ListEmbeddings == 0) {
			t.Errorf("backend=%s scenario=%s hybrid but ListEmbeddings calls off=%d on=%d", backend.name(), sc.name, offCounts.ListEmbeddings, onCounts.ListEmbeddings)
		}
		if deltaP95 > int64(5*time.Millisecond) {
			t.Errorf("backend=%s scenario=%s P95 increment %.4fms exceeds 5ms", backend.name(), sc.name, rerank2CEvalMs(deltaP95))
		}

		// Resource phase: run the same workload in grouped off/on arms,
		// rotating which arm goes first per round. Paired latency and long-tail
		// samples above are untouched; this phase isolates process CPU,
		// allocations/request and GC pause per arm.
		runGroup := func(svc *memory.Service, round int) rerank2CResourceResult {
			runtime.GC()
			cpuUserBefore, cpuKernelBefore, cpuOKBefore := readRerankProcessCPU()
			var memBefore runtime.MemStats
			runtime.ReadMemStats(&memBefore)
			start := clock.nowFn()
			workerRes := make([]rerank2CEvalWorkerResult, sc.concurrency)
			var groupWG sync.WaitGroup
			for worker := 0; worker < sc.concurrency; worker++ {
				groupWG.Add(1)
				go func(worker int) {
					defer groupWG.Done()
					res := &workerRes[worker]
					for p := worker; p < pairs; p += sc.concurrency {
						query := workloadQueries[(round*pairs+p)%len(workloadQueries)]
						callResult := call(svc, query)
						if callResult.errText != "" {
							res.errors++
							if res.firstError == "" {
								res.firstError = callResult.errText
							}
							continue
						}
						if callResult.mode != sc.mode.expected {
							res.modeMismatches++
						}
						if callResult.empty {
							res.emptyResults++
						}
						if callResult.longText {
							res.longCalls++
						}
					}
				}(worker)
			}
			groupWG.Wait()
			wallNs := clock.durationNs(clock.nowFn() - start)
			var memAfter runtime.MemStats
			runtime.ReadMemStats(&memAfter)
			cpuUserAfter, cpuKernelAfter, cpuOKAfter := readRerankProcessCPU()
			result := rerank2CResourceResult{
				requests: int64(pairs), cpuOK: cpuOKBefore && cpuOKAfter, wallNs: wallNs,
				allocBytes:   memAfter.TotalAlloc - memBefore.TotalAlloc,
				allocObjects: memAfter.Mallocs - memBefore.Mallocs,
				gcPauseNs:    memAfter.PauseTotalNs - memBefore.PauseTotalNs,
				gcCount:      memAfter.NumGC - memBefore.NumGC,
			}
			if result.cpuOK {
				result.cpuUserNs = cpuUserAfter - cpuUserBefore
				result.cpuKernelNs = cpuKernelAfter - cpuKernelBefore
			}
			for _, wr := range workerRes {
				result.errors += wr.errors
				result.modeMismatches += wr.modeMismatches
				result.emptyResults += wr.emptyResults
				result.longCalls += wr.longCalls
				if result.firstError == "" {
					result.firstError = wr.firstError
				}
			}
			return result
		}

		offCounters.reset()
		onCounters.reset()
		var offResource, onResource rerank2CResourceResult
		for round := 0; round < rounds; round++ {
			var offGroup, onGroup rerank2CResourceResult
			order := "off_then_on"
			if round%2 == 0 {
				offGroup = runGroup(offSvc, round)
				onGroup = runGroup(onSvc, round)
			} else {
				order = "on_then_off"
				onGroup = runGroup(onSvc, round)
				offGroup = runGroup(offSvc, round)
			}
			offResource = offResource.merge(offGroup)
			onResource = onResource.merge(onGroup)
			t.Logf("RERANK_E2E_GROUP backend=%s corpus_version=%s mode=%s expected_mode=%s scenario=%s concurrency=%d utility=%t limit=%d round=%d order=%s off={%s} on={%s}",
				backend.name(), corpus.Version, sc.mode.name, sc.mode.expected, sc.name, sc.concurrency, sc.utilityOn, sc.limit, round+1, order,
				rerank2CResourceFields(offGroup), rerank2CResourceFields(onGroup))
		}
		t.Logf("RERANK_E2E_RESOURCE backend=%s corpus_version=%s mode=%s expected_mode=%s scenario=%s concurrency=%d utility=%t limit=%d rounds=%d pairs_per_round=%d warmup_pairs_per_worker=%d arm=off %s",
			backend.name(), corpus.Version, sc.mode.name, sc.mode.expected, sc.name, sc.concurrency, sc.utilityOn, sc.limit, rounds, pairs, warmupPairs,
			rerank2CResourceFields(offResource))
		t.Logf("RERANK_E2E_RESOURCE backend=%s corpus_version=%s mode=%s expected_mode=%s scenario=%s concurrency=%d utility=%t limit=%d rounds=%d pairs_per_round=%d warmup_pairs_per_worker=%d arm=on %s",
			backend.name(), corpus.Version, sc.mode.name, sc.mode.expected, sc.name, sc.concurrency, sc.utilityOn, sc.limit, rounds, pairs, warmupPairs,
			rerank2CResourceFields(onResource))
		groupedOffCounts := offCounters.snapshot()
		groupedOnCounts := onCounters.snapshot()
		t.Logf("RERANK_E2E_RESOURCE_STORE backend=%s scenario=%s concurrency=%d utility=%t limit=%d off={%s} on={%s}",
			backend.name(), sc.name, sc.concurrency, sc.utilityOn, sc.limit, groupedOffCounts.String(), groupedOnCounts.String())
		if groupedOffCounts != groupedOnCounts || groupedOffCounts != offCounts {
			t.Errorf("backend=%s scenario=%s grouped store calls mismatch: paired_off={%s} grouped_off={%s} grouped_on={%s}",
				backend.name(), sc.name, offCounts, groupedOffCounts, groupedOnCounts)
		}
		if groupedOffCounts.Search != int64(rounds*pairs) {
			t.Errorf("backend=%s scenario=%s grouped search calls=%d want=%d", backend.name(), sc.name, groupedOffCounts.Search, rounds*pairs)
		}
		for arm, result := range map[string]rerank2CResourceResult{"off": offResource, "on": onResource} {
			if !result.cpuOK {
				t.Errorf("RERANK_E2E_RESOURCE CPU_UNAVAILABLE backend=%s scenario=%s arm=%s: process CPU times unavailable", backend.name(), sc.name, arm)
			}
			if result.errors > 0 {
				t.Errorf("RERANK_E2E_RESOURCE errors backend=%s scenario=%s arm=%s errors=%d first=%q", backend.name(), sc.name, arm, result.errors, result.firstError)
			}
			if result.modeMismatches > 0 {
				t.Errorf("RERANK_E2E_RESOURCE mode mismatches backend=%s scenario=%s arm=%s mismatches=%d", backend.name(), sc.name, arm, result.modeMismatches)
			}
			if result.emptyResults > 0 {
				t.Errorf("RERANK_E2E_RESOURCE empty results backend=%s scenario=%s arm=%s count=%d", backend.name(), sc.name, arm, result.emptyResults)
			}
			if result.longCalls == 0 {
				t.Errorf("RERANK_E2E_RESOURCE long query missing backend=%s scenario=%s arm=%s", backend.name(), sc.name, arm)
			}
			if result.requests != int64(rounds*pairs) {
				t.Errorf("RERANK_E2E_RESOURCE request count backend=%s scenario=%s arm=%s requests=%d want=%d", backend.name(), sc.name, arm, result.requests, rounds*pairs)
			}
		}
	}
}

type rerank2CGraphFakeStore struct {
	memory.Store
	searchCalls             int
	neighborSearchCalls     int
	contradictorSearchCalls int
	fallbackNeighborCalls   int
	fallbackContradictCalls int
	utilityCalls            int
	recheckCalls            int
}

func (f *rerank2CGraphFakeStore) Search(context.Context, memory.SearchInput) ([]memory.SearchResult, error) {
	f.searchCalls++
	return []memory.SearchResult{{
		Observation: memory.Observation{
			ID: "obs-1", AgentID: "bot-a", Project: "proj", Title: "graph fake", Content: "graph fake body",
			Type: memory.TypePattern, Importance: 5, CreatedAt: rerank2CEvalNow(), ValidFrom: rerank2CEvalNow(),
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		},
		BM25: 100,
	}}, nil
}
func (f *rerank2CGraphFakeStore) ListNeighborsForSearch(context.Context, []string, memory.SearchInput, int) ([]memory.Neighbour, error) {
	f.neighborSearchCalls++
	return nil, nil
}
func (f *rerank2CGraphFakeStore) ListContradictorsForSearch(context.Context, []string, memory.SearchInput) ([]memory.Contradictor, error) {
	f.contradictorSearchCalls++
	return nil, nil
}
func (f *rerank2CGraphFakeStore) ListNeighborsFor(context.Context, []string, int) ([]memory.Neighbour, error) {
	f.fallbackNeighborCalls++
	return nil, fmt.Errorf("unexpected fallback ListNeighborsFor")
}
func (f *rerank2CGraphFakeStore) ListContradictors(context.Context, []string) ([]memory.Contradictor, error) {
	f.fallbackContradictCalls++
	return nil, fmt.Errorf("unexpected fallback ListContradictors")
}
func (f *rerank2CGraphFakeStore) ListEmbeddings(context.Context, memory.SearchInput) ([]memory.Observation, error) {
	return nil, nil
}
func (f *rerank2CGraphFakeStore) UtilityEvidence(context.Context, string, string, []string) (map[string]memory.UtilityEvidence, error) {
	f.utilityCalls++
	return map[string]memory.UtilityEvidence{"obs-1": {Exposures: 3, Selections: 1}}, nil
}
func (f *rerank2CGraphFakeStore) RecheckReadVisible(context.Context, string, memory.Scope, string, string, bool, bool, time.Time) (bool, error) {
	f.recheckCalls++
	return true, nil
}
func (f *rerank2CGraphFakeStore) RecheckReadVisibleAt(context.Context, string, memory.Scope, string, string, bool, bool, time.Time, time.Time) (bool, error) {
	f.recheckCalls++
	return true, nil
}

func rerank2CEvalNow() time.Time {
	return time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
}

type rerank2CPlainFakeStore struct {
	memory.Store
	neighborCalls     int
	contradictorCalls int
}

func (f *rerank2CPlainFakeStore) ListNeighborsFor(context.Context, []string, int) ([]memory.Neighbour, error) {
	f.neighborCalls++
	return nil, nil
}
func (f *rerank2CPlainFakeStore) ListContradictors(context.Context, []string) ([]memory.Contradictor, error) {
	f.contradictorCalls++
	return nil, nil
}

// TestRerank2CCountingStoreForwardsOptionalInterfaces is a pure fake test (no
// database opened): it proves the counting wrapper preserves the actual
// optional interfaces and takes the same GraphSearchReader path as obsStore.
func TestRerank2CCountingStoreForwardsOptionalInterfaces(t *testing.T) {
	ctx := context.Background()
	inner := &rerank2CGraphFakeStore{}
	wrapped, counters := newRerank2CCountingStore(inner)
	if _, ok := any(wrapped).(memory.GraphSearchReader); !ok {
		t.Fatal("counting store does not satisfy GraphSearchReader")
	}
	if _, ok := any(wrapped).(memory.UtilityReader); !ok {
		t.Fatal("counting store does not satisfy UtilityReader")
	}
	if _, ok := any(wrapped).(memory.ReadVisibilityRechecker); !ok {
		t.Fatal("counting store does not satisfy ReadVisibilityRechecker")
	}
	if _, ok := any(wrapped).(memory.ReadVisibilityRecheckerAt); !ok {
		t.Fatal("counting store does not satisfy ReadVisibilityRecheckerAt")
	}

	if _, err := wrapped.ListNeighborsForSearch(ctx, []string{"obs-1"}, memory.SearchInput{AgentID: "bot-a", Project: "proj"}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.ListContradictorsForSearch(ctx, []string{"obs-1"}, memory.SearchInput{AgentID: "bot-a", Project: "proj"}); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.UtilityEvidence(ctx, "bot-a", "proj", []string{"obs-1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.RecheckReadVisible(ctx, "obs-1", "", "bot-a", "proj", false, false, rerank2CEvalNow()); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.RecheckReadVisibleAt(ctx, "obs-1", "", "bot-a", "proj", false, false, rerank2CEvalNow(), rerank2CEvalNow()); err != nil {
		t.Fatal(err)
	}

	svc := memory.NewService(memory.Config{Store: wrapped, Clock: rerank2CEvalNow})
	if _, err := svc.SearchOutcome(ctx, memory.SearchInput{Query: "graph fake", AgentID: "bot-a", Project: "proj", Limit: 3}); err != nil {
		t.Fatal(err)
	}
	snapshot := counters.snapshot()
	if snapshot.Search != 1 || snapshot.Neighbors != 2 || snapshot.Contradictors != 2 || snapshot.UtilityEvidence != 1 || snapshot.VisibilityRecheck != 2 {
		t.Fatalf("wrapper counters=%+v want search=1 neighbors=2 contradictors=2 utility=1 visibility=2", snapshot)
	}
	if inner.searchCalls != 1 || inner.neighborSearchCalls != 2 || inner.contradictorSearchCalls != 2 || inner.utilityCalls != 1 || inner.recheckCalls != 2 {
		t.Fatalf("inner forwarded calls search=%d neighborSearch=%d contradictorSearch=%d utility=%d recheck=%d",
			inner.searchCalls, inner.neighborSearchCalls, inner.contradictorSearchCalls, inner.utilityCalls, inner.recheckCalls)
	}
	if inner.fallbackNeighborCalls != 0 || inner.fallbackContradictCalls != 0 {
		t.Fatalf("wrapper fell back instead of forwarding GraphSearchReader: neighbor=%d contradictor=%d", inner.fallbackNeighborCalls, inner.fallbackContradictCalls)
	}

	plain := &rerank2CPlainFakeStore{}
	plainWrapped, plainCounters := newRerank2CCountingStore(plain)
	if _, err := plainWrapped.ListNeighborsForSearch(ctx, []string{"x"}, memory.SearchInput{}, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := plainWrapped.ListContradictorsForSearch(ctx, []string{"x"}, memory.SearchInput{}); err != nil {
		t.Fatal(err)
	}
	if got, err := plainWrapped.UtilityEvidence(ctx, "bot-a", "proj", []string{"x"}); err != nil || len(got) != 0 {
		t.Fatalf("plain utility fallback got=%v err=%v", got, err)
	}
	if _, err := plainWrapped.RecheckReadVisible(ctx, "x", "", "bot-a", "proj", false, false, rerank2CEvalNow()); err == nil {
		t.Fatal("plain visibility fallback must fail closed without underlying checker")
	}
	plainSnapshot := plainCounters.snapshot()
	if plain.neighborCalls != 1 || plain.contradictorCalls != 1 || plainSnapshot.Neighbors != 1 || plainSnapshot.Contradictors != 1 || plainSnapshot.UtilityEvidence != 1 || plainSnapshot.VisibilityRecheck != 1 {
		t.Fatalf("plain fallback calls neighbor=%d contradictor=%d snapshot=%+v", plain.neighborCalls, plain.contradictorCalls, plainSnapshot)
	}
	t.Logf("RERANK_COUNTING_FAKE forwarded=true graph_neighbors=%d graph_contradictors=%d utility=%d visibility=%d fallback_neighbors=%d fallback_contradictors=%d sql_counting=store_interface_calls_not_raw_sql",
		inner.neighborSearchCalls, inner.contradictorSearchCalls, inner.utilityCalls, inner.recheckCalls, plain.neighborCalls, plain.contradictorCalls)
}
