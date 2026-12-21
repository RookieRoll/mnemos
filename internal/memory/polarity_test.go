package memory_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestPolarityConflictDetection(t *testing.T) {
	conflicts := [][2]string{
		{"启用 WAL", "禁用 WAL"},
		{"保留缓存", "移除缓存"},
		{"Enable WAL", "Disable WAL"},
		{"Keep the cache", "Remove the cache"},
		{"Enable feature flags", "Do not enable feature flags"},
		{"允许访问", "禁止访问"},
		{"not supported", "supported"},
		{"启用缓存 禁用日志", "禁用缓存 启用日志"},
		{"允许读取 拒绝写入", "拒绝读取 允许写入"},
		{"不得禁用缓存", "不得不禁用缓存"},
		{"不允许不使用缓存", "不允许使用缓存"},
	}
	for _, pair := range conflicts {
		if !memory.PolarityConflict(pair[0], pair[1]) {
			t.Errorf("PolarityConflict(%q, %q) = false, want true", pair[0], pair[1])
		}
	}
	harmless := [][2]string{
		{"Enable WAL for concurrent readers", "Enable WAL for concurrent readers!"},
		{"过期，", "过期："},
		{"phase one covers the staging cluster", "phase one shipped to staging on friday"},
		{"Use WAL mode", "use   wal   mode"},
	}
	for _, pair := range harmless {
		if memory.PolarityConflict(pair[0], pair[1]) {
			t.Errorf("PolarityConflict(%q, %q) = true, want false", pair[0], pair[1])
		}
	}
}

func TestNearDupRejectsNegationAndConclusionReversal(t *testing.T) {
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "polarity.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	svc := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	ctx := context.Background()
	if _, err := db.SQL().Exec("INSERT INTO sessions(id, agent_id, project, goal) VALUES('polarity-session','bot-a','proj','polarity')"); err != nil {
		t.Fatal(err)
	}
	save := func(title, content string) *memory.SaveResult {
		t.Helper()
		res, err := svc.Save(ctx, memory.SaveInput{
			SessionID: "polarity-session", AgentID: "bot-a", Project: "proj",
			Title: title, Content: content, Type: memory.TypeDecision,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	for i, pair := range [][2]string{
		{"启用 JWT 鉴权", "禁用 JWT 鉴权"},
		{"Enable feature flags", "Disable feature flags"},
		{"保留缓存", "移除缓存"},
		{"启用缓存 禁用日志", "禁用缓存 启用日志"},
		{"允许读取 拒绝写入", "拒绝读取 允许写入"},
		{"不得禁用缓存", "不得不禁用缓存"},
	} {
		now = now.Add(2 * time.Hour)
		title := "policy " + string(rune('a'+i))
		first := save(title, pair[0])
		now = now.Add(time.Minute)
		second := save(title, pair[1])
		if second.NearDup != nil || second.Observation.ID == first.Observation.ID || second.Deduped {
			t.Fatalf("opposite conclusion %q vs %q folded: second=%+v", pair[0], pair[1], second)
		}
	}
	var rows, nearDups int
	if err := db.SQL().QueryRow("SELECT COUNT(*) FROM observations").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL().QueryRow("SELECT COUNT(*) FROM observation_near_dups").Scan(&nearDups); err != nil {
		t.Fatal(err)
	}
	if rows != 12 || nearDups != 0 {
		t.Fatalf("rows=%d near_dups=%d want 12/0", rows, nearDups)
	}
}
