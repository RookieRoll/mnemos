package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
)

func rerankBenchFixture(query string, terms []string) (string, []SearchResult) {
	results := make([]SearchResult, 0, 10)
	for i := 0; i < 10; i++ {
		// Max-cap title (128 runes) and content (1024 runes), with terms at
		// varied distances and a long filler tail so truncation is exercised.
		title := fmt.Sprintf("候选%d ", i) + strings.Join(terms, " ")
		titleRunes := []rune(title)
		for len(titleRunes) < rerankMaxTitleRunes {
			titleRunes = append(titleRunes, []rune("标题说明文档")...)
		}
		if len(titleRunes) > rerankMaxTitleRunes {
			titleRunes = titleRunes[:rerankMaxTitleRunes]
		}
		if i == 0 {
			titleRunes = []rune(query)
		}
		content := strings.Join(terms, strings.Repeat("填", i*7+1))
		contentRunes := []rune(content)
		for len(contentRunes) < rerankMaxContentRunes {
			contentRunes = append(contentRunes, []rune("正文背景补充说明内容")...)
		}
		if len(contentRunes) > rerankMaxContentRunes {
			contentRunes = contentRunes[:rerankMaxContentRunes]
		}
		results = append(results, rrResult(fmt.Sprintf("bench-%02d", i), string(titleRunes), string(contentRunes), float64(100-i)))
	}
	return query, results
}

func rerankPercentileInt64(sorted []int64, p float64) int64 {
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

func rerankSortedInt64(values []int64) []int64 {
	sorted := append([]int64(nil), values...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted
}

func rerankJoinInt64(values []int64) string {
	parts := make([]string, len(values))
	for i, value := range values {
		parts[i] = fmt.Sprintf("%d", value)
	}
	return strings.Join(parts, ",")
}

func TestRerank2CTimerPrecisionAndOverhead(t *testing.T) {
	clock := newRerankTestClock(t)
	const samples = 1000
	tickNs := 1e9 / float64(clock.frequency)

	// Precision: consecutive raw QPC reads must be monotonic and show
	// non-zero resolution; report every delta distribution rather than only
	// an aggregate.
	precision := make([]int64, samples)
	zeroDeltas, negativeDeltas := 0, 0
	minNonZeroTicks := int64(0)
	prev := clock.nowFn()
	for i := 0; i < samples; i++ {
		cur := clock.nowFn()
		delta := cur - prev
		if delta < 0 {
			negativeDeltas++
		}
		if delta == 0 {
			zeroDeltas++
		} else if minNonZeroTicks == 0 || delta < minNonZeroTicks {
			minNonZeroTicks = delta
		}
		precision[i] = clock.durationNs(delta)
		prev = cur
	}

	// Overhead: measure two back-to-back timestamp calls with no work, the
	// same timestamp pattern used around each rerank call.
	overhead := make([]int64, samples)
	for i := 0; i < samples; i++ {
		start := clock.nowFn()
		end := clock.nowFn()
		overhead[i] = clock.durationNs(end - start)
	}
	precisionSorted := rerankSortedInt64(precision)
	overheadSorted := rerankSortedInt64(overhead)
	precisionP50 := rerankPercentileInt64(precisionSorted, 0.50)
	precisionP95 := rerankPercentileInt64(precisionSorted, 0.95)
	precisionMax := precisionSorted[len(precisionSorted)-1]
	overheadP50 := rerankPercentileInt64(overheadSorted, 0.50)
	overheadP95 := rerankPercentileInt64(overheadSorted, 0.95)
	overheadMax := overheadSorted[len(overheadSorted)-1]
	t.Logf("RERANK_TIMER timer=%s freq=%d tick_ns=%.4f precision_samples=%d zero_deltas=%d negative_deltas=%d min_nonzero_ns=%d p50_ns=%d p95_ns=%d max_ns=%d overhead_samples=%d overhead_p50_ns=%d overhead_p95_ns=%d overhead_max_ns=%d",
		clock.name, clock.frequency, tickNs, samples, zeroDeltas, negativeDeltas,
		clock.durationNs(minNonZeroTicks), precisionP50, precisionP95, precisionMax,
		samples, overheadP50, overheadP95, overheadMax)
	t.Logf("RERANK_TIMER precision_raw_ns=%s", rerankJoinInt64(precision))
	t.Logf("RERANK_TIMER overhead_raw_ns=%s", rerankJoinInt64(overhead))

	if clock.frequency <= 0 || tickNs > 1000 {
		t.Fatalf("timer resolution inadequate: frequency=%d tick_ns=%.4f", clock.frequency, tickNs)
	}
	if negativeDeltas > 0 {
		t.Fatalf("timer is not monotonic: negative_deltas=%d", negativeDeltas)
	}
	if minNonZeroTicks == 0 {
		t.Fatal("timer produced only zero deltas")
	}
	if overheadP95 > 10_000 {
		t.Fatalf("timer overhead p95=%dns exceeds 10us", overheadP95)
	}
}

func TestRerank2CLatencyDistribution(t *testing.T) {
	query := "数据库 索引 api_key 迁移 回滚 postgres wal checkpoint"
	terms := []string{"数据库", "索引", "api_key", "迁移", "回滚", "postgres", "wal", "checkpoint"}
	query, baseline := rerankBenchFixture(query, terms)
	clock := newRerankTestClock(t)
	results := make([]SearchResult, len(baseline))

	const (
		warmup   = 200
		rounds   = 3
		perRound = 1000
		samples  = rounds * perRound
	)
	warmupFallbacks := 0
	for i := 0; i < warmup; i++ {
		copy(results, baseline)
		if !applyRerankWindow(query, results, computeRerankPlan, rerankWorkBudget) {
			warmupFallbacks++
		}
	}

	raw := make([]int64, 0, samples)
	roundsRaw := make([][]int64, 0, rounds)
	roundsFallbacks := make([]int, 0, rounds)
	executed, fallbacks, zeroSamples, negativeSamples := 0, 0, 0, 0
	for round := 0; round < rounds; round++ {
		roundRaw := make([]int64, 0, perRound)
		roundFallbacks := 0
		for i := 0; i < perRound; i++ {
			copy(results, baseline)
			start := clock.nowFn()
			ok := applyRerankWindow(query, results, computeRerankPlan, rerankWorkBudget)
			end := clock.nowFn()
			ns := clock.durationNs(end - start)
			// Keep every sample, including zero, negative, or fallback calls.
			raw = append(raw, ns)
			roundRaw = append(roundRaw, ns)
			if ns == 0 {
				zeroSamples++
			}
			if ns < 0 {
				negativeSamples++
			}
			if ok {
				executed++
			} else {
				fallbacks++
				roundFallbacks++
			}
		}
		roundsRaw = append(roundsRaw, roundRaw)
		roundsFallbacks = append(roundsFallbacks, roundFallbacks)
	}

	sorted := rerankSortedInt64(raw)
	p50 := rerankPercentileInt64(sorted, 0.50)
	p95 := rerankPercentileInt64(sorted, 0.95)
	p99 := rerankPercentileInt64(sorted, 0.99)
	maxNs := sorted[len(sorted)-1]
	tickNs := 1e9 / float64(clock.frequency)
	t.Logf("RERANK_LATENCY timer=%s freq=%d tick_ns=%.4f warmup=%d warmup_fallbacks=%d rounds=%d per_round=%d samples=%d zero=%d negative=%d executed=%d fallbacks=%d fallback_rate=%.4f p50_ms=%.4f p95_ms=%.4f p99_ms=%.4f max_ms=%.4f",
		clock.name, clock.frequency, tickNs, warmup, warmupFallbacks, rounds, perRound, samples,
		zeroSamples, negativeSamples, executed, fallbacks, float64(fallbacks)/float64(samples),
		float64(p50)/1e6, float64(p95)/1e6, float64(p99)/1e6, float64(maxNs)/1e6)
	for i, roundRaw := range roundsRaw {
		t.Logf("RERANK_LATENCY round=%d samples=%d fallbacks=%d raw_ns=%s", i+1, len(roundRaw), roundsFallbacks[i], rerankJoinInt64(roundRaw))
	}

	if samples != 3000 || len(raw) != samples {
		t.Fatalf("latency sample count=%d want 3000", len(raw))
	}
	if zeroSamples != 0 || negativeSamples != 0 {
		t.Fatalf("unreliable timing: zero_samples=%d negative_samples=%d", zeroSamples, negativeSamples)
	}
	if fallbacks != 0 {
		t.Fatalf("rerank fell back %d/%d times; distribution does not measure execution", fallbacks, samples)
	}
	if p95 > 2_000_000 {
		t.Fatalf("rerank P95=%.4fms exceeds 2ms budget", float64(p95)/1e6)
	}
}

func BenchmarkRerank2CLongMixed(b *testing.B) {
	query := "数据库 索引 api_key 迁移 回滚 postgres wal checkpoint"
	terms := []string{"数据库", "索引", "api_key", "迁移", "回滚", "postgres", "wal", "checkpoint"}
	query, baseline := rerankBenchFixture(query, terms)
	results := make([]SearchResult, len(baseline))
	var fallbacks int
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		copy(results, baseline)
		if !applyRerankWindow(query, results, computeRerankPlan, rerankWorkBudget) {
			fallbacks++
		}
	}
	b.StopTimer()
	b.ReportMetric(float64(fallbacks)/float64(b.N), "fallback/op")
}

func BenchmarkRerank2CSearchOutcomeOff(b *testing.B) {
	query := "数据库 索引 api_key 迁移 回滚 postgres wal checkpoint"
	terms := []string{"数据库", "索引", "api_key", "迁移", "回滚", "postgres", "wal", "checkpoint"}
	query, fixture := rerankBenchFixture(query, terms)
	svc := rrService(newRerankFakeStore(fixture...), false)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := svc.SearchOutcome(ctx, SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 10}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRerank2CSearchOutcomeOn(b *testing.B) {
	query := "数据库 索引 api_key 迁移 回滚 postgres wal checkpoint"
	terms := []string{"数据库", "索引", "api_key", "迁移", "回滚", "postgres", "wal", "checkpoint"}
	query, fixture := rerankBenchFixture(query, terms)
	svc := rrService(newRerankFakeStore(fixture...), true)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := svc.SearchOutcome(ctx, SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 10}); err != nil {
			b.Fatal(err)
		}
	}
}
