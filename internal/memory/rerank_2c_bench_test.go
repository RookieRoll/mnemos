package memory

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"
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

func rerankLatencyPercentile(sorted []time.Duration, p float64) time.Duration {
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

func TestRerank2CLatencyDistribution(t *testing.T) {
	query := "数据库 索引 api_key 迁移 回滚 postgres wal checkpoint"
	terms := []string{"数据库", "索引", "api_key", "迁移", "回滚", "postgres", "wal", "checkpoint"}
	query, baseline := rerankBenchFixture(query, terms)
	results := make([]SearchResult, len(baseline))
	const samples = 300
	durations := make([]time.Duration, samples)
	fallbacks := 0
	for i := 0; i < samples; i++ {
		copy(results, baseline)
		start := time.Now()
		ok := applyRerankWindow(query, results, computeRerankPlan, rerankWorkBudget)
		durations[i] = time.Since(start)
		if !ok {
			fallbacks++
		}
	}
	sorted := append([]time.Duration(nil), durations...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	p95 := rerankLatencyPercentile(sorted, 0.95)
	p99 := rerankLatencyPercentile(sorted, 0.99)
	raw := make([]string, len(durations))
	for i, d := range durations {
		raw[i] = fmt.Sprintf("%d", d.Nanoseconds())
	}
	t.Logf("RERANK_LATENCY samples=%d raw_ns=%s", samples, strings.Join(raw, ","))
	t.Logf("RERANK_LATENCY samples=%d p95_ms=%.4f p99_ms=%.4f max_ms=%.4f fallback=%d fallback_rate=%.4f",
		samples, float64(p95)/float64(time.Millisecond), float64(p99)/float64(time.Millisecond),
		float64(sorted[len(sorted)-1])/float64(time.Millisecond), fallbacks, float64(fallbacks)/float64(samples))
	if p95 > 2*time.Millisecond {
		t.Fatalf("rerank P95=%v exceeds 2ms budget", p95)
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
