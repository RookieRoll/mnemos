package memory_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func lowConfFixture(t *testing.T) (*storage.DB, *memory.Service) {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "low-confidence.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Now().UTC()
	rows := []struct {
		id, title, content string
		importance         int
	}{
		{"lc-parent", "数据库迁移规范", "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", 10},
		{"lc-neighbour", "发布回滚流程", "发布失败时停止新增流量并回滚", 5},
	}
	for i := 0; i < 20; i++ {
		rows = append(rows, struct {
			id, title, content string
			importance         int
		}{id: "lc-noise-" + string(rune('a'+i)), title: "background filler", content: "unrelated background document " + string(rune('a'+i)), importance: 3})
	}
	for _, r := range rows {
		o := &memory.Observation{
			ID: r.id, AgentID: "bot-a", Project: "proj", Title: r.title, Content: r.content,
			Type: memory.TypeConvention, Importance: r.importance,
			CreatedAt: now, ValidFrom: now, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		}
		if err := db.Observations().Insert(context.Background(), o); err != nil {
			t.Fatal(err)
		}
	}
	svc := memory.NewService(memory.Config{Store: db.Observations()})
	if err := svc.Link(context.Background(), "lc-parent", "lc-neighbour", memory.LinkRefines); err != nil {
		t.Fatal(err)
	}
	return db, svc
}

func serviceWithThreshold(db *storage.DB, threshold float64) *memory.Service {
	return memory.NewService(memory.Config{Store: db.Observations(), LowConfidenceThreshold: threshold})
}

func TestLowConfidenceThresholdDefaultOffAndAbstains(t *testing.T) {
	ctx := context.Background()
	_, off := lowConfFixture(t)
	out, err := off.SearchOutcome(ctx, memory.SearchInput{Query: "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Results) == 0 || out.LowConfidence || out.LowConfidenceReason != "" {
		t.Fatalf("default threshold must preserve legacy results: %+v", out)
	}
	legacy, err := off.Search(ctx, memory.SearchInput{Query: "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", Project: "proj"})
	if err != nil || len(legacy) != len(out.Results) {
		t.Fatalf("Search drifted from SearchOutcome: %d vs %d err=%v", len(legacy), len(out.Results), err)
	}

	high, _ := lowConfFixture(t)
	highSvc := serviceWithThreshold(high, 1.19)
	abstained, err := highSvc.SearchOutcome(ctx, memory.SearchInput{Query: "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if len(abstained.Results) != 0 || !abstained.LowConfidence || abstained.LowConfidenceReason != "below_threshold" {
		t.Fatalf("threshold should abstain: %+v", abstained)
	}
	none, err := highSvc.SearchOutcome(ctx, memory.SearchInput{Query: "完全不匹配的量子香蕉问题", Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if len(none.Results) != 0 || !none.LowConfidence || none.LowConfidenceReason != "no_results" {
		t.Fatalf("empty query should report no_results when gated: %+v", none)
	}
}

func TestLowConfidenceThresholdBlocksLowScoreGraphNeighbours(t *testing.T) {
	ctx := context.Background()
	db, base := lowConfFixture(t)
	probe, err := base.SearchOutcome(ctx, memory.SearchInput{Query: "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", Project: "proj"})
	if err != nil || len(probe.Results) == 0 {
		t.Fatalf("baseline search failed: %+v err=%v", probe, err)
	}
	if len(probe.Results) <= 1 || probe.Results[1].ExpandedFrom != "lc-parent" {
		t.Fatalf("fixture neighbour missing without threshold: %+v", probe.Results)
	}
	parentScore := probe.Results[0].Score
	if parentScore <= 0.45 {
		t.Fatalf("fixture parent score too low for graph fixture: %v", parentScore)
	}

	// Threshold just above the parent score drops the seed and must not mount
	// the neighbour through graph expansion.
	blocked, err := serviceWithThreshold(db, parentScore+0.01).SearchOutcome(ctx, memory.SearchInput{Query: "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if len(blocked.Results) != 0 {
		t.Fatalf("low-score seed leaked graph neighbour: %+v", blocked.Results)
	}
	if !blocked.LowConfidence || blocked.LowConfidenceReason != "below_threshold" {
		t.Fatalf("blocked result missing low-confidence reason: %+v", blocked)
	}

	// A threshold below the parent score still admits the seed and its neighbour.
	passing, err := serviceWithThreshold(db, parentScore-0.01).SearchOutcome(ctx, memory.SearchInput{Query: "qxalpha qxbeta qxgamma qxdelta qxepsilon qxzeta qxeta qxtheta qxiota qxkappa", Project: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	if len(passing.Results) <= 1 || passing.LowConfidence {
		t.Fatalf("passing seed should mount neighbour: %+v", passing)
	}
}
