package memory

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// The distribution benchmark is offline and pure-memory. It reads the
// existing 2c-eval-v2 labelled corpus fixture read-only, keeps the same
// positive-query workload order as the storage latency evaluation (long query
// first, then every other positive query), and builds ten-candidate windows
// from the real corpus document titles/contents (not only max-length filler).
type rerankDistDoc struct {
	ID      string `json:"id"`
	Title   string `json:"title"`
	Content string `json:"content"`
}

type rerankDistQuery struct {
	ID       string   `json:"id"`
	Query    string   `json:"query"`
	Relevant []string `json:"relevant"`
	NoAnswer bool     `json:"no_answer"`
}

type rerankDistCorpus struct {
	Version   string            `json:"version"`
	Documents []rerankDistDoc   `json:"documents"`
	Queries   []rerankDistQuery `json:"queries"`
}

type rerankDistWindow struct {
	query   string
	results []SearchResult
}

func loadRerankDistCorpus(tb testing.TB) rerankDistCorpus {
	tb.Helper()
	path := filepath.Join("..", "storage", "testdata", "rerank_2c_corpus.json")
	data, err := os.ReadFile(path)
	if err != nil {
		tb.Fatalf("read corpus fixture %s: %v", path, err)
	}
	var corpus rerankDistCorpus
	if err := json.Unmarshal(data, &corpus); err != nil {
		tb.Fatalf("decode corpus fixture: %v", err)
	}
	if len(corpus.Documents) < 10 || len(corpus.Queries) == 0 {
		tb.Fatalf("corpus fixture too small: docs=%d queries=%d", len(corpus.Documents), len(corpus.Queries))
	}
	return corpus
}

func buildRerankDistWindows(tb testing.TB, corpus rerankDistCorpus) []rerankDistWindow {
	tb.Helper()
	var workload []rerankDistQuery
	var longQuery *rerankDistQuery
	for i := range corpus.Queries {
		q := &corpus.Queries[i]
		if q.NoAnswer || len(q.Relevant) == 0 {
			continue
		}
		workload = append(workload, *q)
		if q.ID == "q-long" {
			longQuery = &corpus.Queries[i]
		}
	}
	if longQuery == nil {
		tb.Fatal("corpus fixture missing long positive query")
	}
	ordered := []rerankDistQuery{*longQuery}
	for _, q := range workload {
		if q.ID != longQuery.ID {
			ordered = append(ordered, q)
		}
	}
	docs := corpus.Documents
	windows := make([]rerankDistWindow, 0, len(ordered))
	for qi, q := range ordered {
		window := make([]SearchResult, 0, rerankMaxWindow)
		used := map[string]bool{}
		for _, id := range q.Relevant {
			for _, doc := range docs {
				if doc.ID == id && !used[doc.ID] {
					window = append(window, rrResult(doc.ID, doc.Title, doc.Content, float64(100-len(window))))
					used[doc.ID] = true
					break
				}
			}
		}
		// Fill the rest of the ten-candidate window from a rotating contiguous
		// slice of the real corpus documents so long and short documents appear
		// at their corpus proportion across the query workload.
		start := (qi * 2) % len(docs)
		for step := 0; len(window) < rerankMaxWindow && step < len(docs); step++ {
			doc := docs[(start+step)%len(docs)]
			if used[doc.ID] {
				continue
			}
			window = append(window, rrResult(doc.ID, doc.Title, doc.Content, float64(100-len(window))))
			used[doc.ID] = true
		}
		if len(window) != rerankMaxWindow {
			tb.Fatalf("query %s window=%d want=%d", q.ID, len(window), rerankMaxWindow)
		}
		windows = append(windows, rerankDistWindow{query: q.Query, results: window})
	}
	return windows
}

func loadRerankDistWindows(tb testing.TB) []rerankDistWindow {
	tb.Helper()
	return buildRerankDistWindows(tb, loadRerankDistCorpus(tb))
}

// rerankDistWindowForTask selects the sample window solely by logical task
// number. Worker identity and completion order never influence selection.
func rerankDistWindowForTask(taskIndex, windowCount int) int {
	if windowCount <= 0 {
		return 0
	}
	return taskIndex % windowCount
}

// TestRerank2CCorpusDistributionFixtureShape documents and checks the offline
// benchmark input without opening any database or changing the acceptance
// corpus/workload.
func TestRerank2CCorpusDistributionFixtureShape(t *testing.T) {
	corpus := loadRerankDistCorpus(t)
	windows := buildRerankDistWindows(t, corpus)
	if len(windows) != 10 {
		t.Fatalf("distribution windows=%d want 10 positive workload queries", len(windows))
	}
	totalCandidates, totalExact, longCandidates := 0, 0, 0
	minRunes, maxRunes := 0, 0
	for _, w := range windows {
		if len(w.results) != rerankMaxWindow {
			t.Fatalf("window query=%q candidates=%d want=%d", w.query, len(w.results), rerankMaxWindow)
		}
		for _, r := range w.results {
			title, _, ok := normalizeRerankText(r.Observation.Title, rerankMaxTitleRunes, make([]byte, rerankMaxTitleBytes))
			if !ok {
				t.Fatalf("normalize title failed")
			}
			normalizedQuery, ok := prepareRerankQuery(w.query)
			if !ok {
				t.Fatalf("prepare query %q failed", w.query)
			}
			titleRunes := len([]rune(r.Observation.Title))
			contentRunes := len([]rune(r.Observation.Content))
			if titleRunes > maxRunes {
				maxRunes = titleRunes
			}
			if minRunes == 0 || contentRunes < minRunes {
				minRunes = contentRunes
			}
			if contentRunes > rerankMaxContentRunes {
				longCandidates++
			}
			if string(title) == normalizedQuery.normalized {
				totalExact++
			}
			totalCandidates++
		}
	}
	if totalCandidates != 100 {
		t.Fatalf("total candidates=%d want 100", totalCandidates)
	}
	if longCandidates == 0 {
		t.Fatal("distribution fixture must include long-content candidates")
	}
	t.Logf("RERANK_DIST_SHAPE corpus=%s windows=%d candidates=%d exact_title_matches=%d long_content_candidates=%d min_content_runes=%d max_title_runes=%d",
		corpus.Version, len(windows), totalCandidates, totalExact, longCandidates, minRunes, maxRunes)
}

func BenchmarkRerank2CCorpusDistributionSerial(b *testing.B) {
	windows := loadRerankDistWindows(b)
	results := make([]SearchResult, rerankMaxWindow)
	var failures int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := &windows[rerankDistWindowForTask(i, len(windows))]
		copy(results, w.results)
		if !applyRerankWindow(w.query, results, computeRerankPlan, rerankWorkBudget) {
			failures++
		}
	}
	b.StopTimer()
	if failures != 0 {
		b.Fatalf("rerank failures=%d/%d", failures, b.N)
	}
}

func BenchmarkRerank2CCorpusDistributionParallel16(b *testing.B) {
	windows := loadRerankDistWindows(b)
	const workers = 16
	var next atomic.Int64
	var failures atomic.Int64
	var wg sync.WaitGroup
	b.ReportAllocs()
	b.ResetTimer()
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			results := make([]SearchResult, rerankMaxWindow)
			for {
				idx := int(next.Add(1) - 1)
				if idx >= b.N {
					return
				}
				w := &windows[rerankDistWindowForTask(idx, len(windows))]
				copy(results, w.results)
				if !applyRerankWindow(w.query, results, computeRerankPlan, rerankWorkBudget) {
					failures.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	b.StopTimer()
	if failures.Load() != 0 {
		b.Fatalf("rerank failures=%d/%d", failures.Load(), b.N)
	}
}

// TestRerank2CCorpusDistributionSerialVsConc16 records complete per-call
// latency samples (no outlier trimming) for the same offline corpus
// distribution in serial and 16-worker concurrent runs, matching the
// concurrency shape of the storage acceptance latency evaluation without
// touching a database.
func TestRerank2CCorpusDistributionSerialVsConc16(t *testing.T) {
	windows := loadRerankDistWindows(t)
	clock := newRerankTestClock(t)
	const (
		rounds     = 3
		perRound   = 1000
		workers    = 16
		warmupEach = 200
	)
	run := func(concurrency int) (rawRounds [][]int64, p50, p95, p99, maxNs int64, zero, negative, failures int) {
		// Warm up this shape before timing.
		var warmWG sync.WaitGroup
		var warmNext atomic.Int64
		warmWG.Add(concurrency)
		for range concurrency {
			go func() {
				defer warmWG.Done()
				results := make([]SearchResult, rerankMaxWindow)
				for {
					i := int(warmNext.Add(1) - 1)
					if i >= warmupEach {
						return
					}
					win := &windows[rerankDistWindowForTask(i, len(windows))]
					copy(results, win.results)
					applyRerankWindow(win.query, results, computeRerankPlan, rerankWorkBudget)
				}
			}()
		}
		warmWG.Wait()

		rawRounds = make([][]int64, 0, rounds)
		allRaw := make([]int64, 0, rounds*perRound)
		for round := 0; round < rounds; round++ {
			roundRaw := make([]int64, perRound)
			var next atomic.Int64
			var roundFailures atomic.Int64
			startBarrier := make(chan struct{})
			var ready sync.WaitGroup
			var callWG sync.WaitGroup
			ready.Add(concurrency)
			callWG.Add(concurrency)
			for range concurrency {
				go func() {
					defer callWG.Done()
					results := make([]SearchResult, rerankMaxWindow)
					ready.Done()
					<-startBarrier
					for {
						idx := int(next.Add(1) - 1)
						if idx >= perRound {
							return
						}
						win := &windows[rerankDistWindowForTask(idx, len(windows))]
						copy(results, win.results)
						start := clock.nowFn()
						ok := applyRerankWindow(win.query, results, computeRerankPlan, rerankWorkBudget)
						end := clock.nowFn()
						roundRaw[idx] = clock.durationNs(end - start)
						if !ok {
							roundFailures.Add(1)
						}
					}
				}()
			}
			ready.Wait()
			close(startBarrier)
			callWG.Wait()
			failures += int(roundFailures.Load())
			for _, ns := range roundRaw {
				if ns == 0 {
					zero++
				}
				if ns < 0 {
					negative++
				}
			}
			rawRounds = append(rawRounds, roundRaw)
			allRaw = append(allRaw, roundRaw...)
		}
		sorted := rerankSortedInt64(allRaw)
		p50 = rerankPercentileInt64(sorted, 0.50)
		p95 = rerankPercentileInt64(sorted, 0.95)
		p99 = rerankPercentileInt64(sorted, 0.99)
		maxNs = sorted[len(sorted)-1]
		return
	}
	rawToLog := func(values []int64) string {
		var b strings.Builder
		for i, v := range values {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, "%d", v)
		}
		return b.String()
	}
	for _, concurrency := range []int{1, workers} {
		name := fmt.Sprintf("serial_c%d", concurrency)
		if concurrency > 1 {
			name = fmt.Sprintf("conc_c%d", concurrency)
		}
		rawRounds, p50, p95, p99, maxNs, zero, negative, failures := run(concurrency)
		t.Logf("RERANK_DIST_LATENCY kind=%s concurrency=%d timer=%s rounds=%d per_round=%d samples=%d zero=%d negative=%d failures=%d p50_us=%.4f p95_us=%.4f p99_us=%.4f max_us=%.4f",
			name, concurrency, clock.name, rounds, perRound, rounds*perRound, zero, negative, failures,
			float64(p50)/1e3, float64(p95)/1e3, float64(p99)/1e3, float64(maxNs)/1e3)
		for i, raw := range rawRounds {
			t.Logf("RERANK_DIST_RAW kind=%s round=%d samples=%d raw_ns=%s", name, i+1, len(raw), rawToLog(raw))
		}
		if zero != 0 || negative != 0 || failures != 0 {
			t.Fatalf("kind=%s timer/execution invalid: zero=%d negative=%d failures=%d", name, zero, negative, failures)
		}
		if p95 <= 0 {
			t.Fatalf("kind=%s p95=%d invalid", name, p95)
		}
	}
	// Keep sort imported for percentile checks through rerankSortedInt64 if
	// the helper moves; an explicit sort reference keeps this file standalone.
	_ = sort.Ints
	_ = atomic.Int64{}
}

// TestRerank2CDistributionSampleSelectionByTask verifies the pure-memory
// benchmark's concurrent sample selection depends only on logical task number,
// not worker id or completion interleaving.
func TestRerank2CDistributionSampleSelectionByTask(t *testing.T) {
	const sampleCount = 100
	windowCount := 13
	direct := make([]int, sampleCount)
	for task := 0; task < sampleCount; task++ {
		direct[task] = rerankDistWindowForTask(task, windowCount)
		if direct[task] != task%windowCount {
			t.Fatalf("task=%d window=%d want=%d", task, direct[task], task%windowCount)
		}
	}
	for _, concurrency := range []int{1, 4, 16} {
		seen := make([]bool, sampleCount)
		workerMapped := make([]int, sampleCount)
		for worker := 0; worker < concurrency; worker++ {
			for task := worker; task < sampleCount; task += concurrency {
				workerMapped[task] = rerankDistWindowForTask(task, windowCount)
				seen[task] = true
			}
		}
		for task := 0; task < sampleCount; task++ {
			if !seen[task] || workerMapped[task] != direct[task] {
				t.Fatalf("concurrency=%d task=%d mapped=%d direct=%d seen=%v", concurrency, task, workerMapped[task], direct[task], seen[task])
			}
		}
	}
	t.Logf("RERANK_DIST_SELECTION task_number_only=true deterministic=true window_count=%d", windowCount)
}
