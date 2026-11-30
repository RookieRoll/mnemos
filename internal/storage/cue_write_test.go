package storage_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestCueWritesAreAtomicAndFollowDedupLifecycle(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "cue-writes.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	base := memory.SaveInput{AgentID: "a", Project: "p", Title: "commit rule", Content: "check status before commit", Type: memory.TypeConvention}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	cueCount := func(id string) int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRow(`SELECT count(*) FROM observation_cues WHERE observation_id=?`, id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	invalid := base
	invalid.Cues = []string{"path:**/migrations/[.sql"}
	if _, err := mem.Save(ctx, invalid); err == nil || count("observations") != 0 || count("observation_cues") != 0 {
		t.Fatalf("invalid cue wrote a partial memory: %v", err)
	}
	if _, err := db.SQL().Exec(`CREATE TRIGGER reject_cue BEFORE INSERT ON observation_cues WHEN NEW.cue='cmd:blocked' BEGIN SELECT RAISE(ABORT,'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	blocked := base
	blocked.Cues = []string{"cmd:blocked"}
	if _, err := mem.Save(ctx, blocked); err == nil || count("observations") != 0 || count("observation_cues") != 0 {
		t.Fatalf("cue write failure did not roll back memory: %v", err)
	}
	if _, err := db.SQL().Exec(`DROP TRIGGER reject_cue`); err != nil {
		t.Fatal(err)
	}
	base.Cues = []string{"cmd:git commit"}
	first, err := mem.Save(ctx, base)
	if err != nil || first.Deduped || cueCount(first.Observation.ID) != 1 {
		t.Fatalf("retry after cue failure: %+v %v", first, err)
	}

	// Exact dedup merges cues into the survivor in the same transaction.
	repeat := base
	repeat.Cues = []string{"path:**/migrations/*.sql"}
	second, err := mem.Save(ctx, repeat)
	if err != nil || !second.Deduped || second.Observation.ID != first.Observation.ID || cueCount(first.Observation.ID) != 2 {
		t.Fatalf("exact dedup cue association: %+v %v", second, err)
	}

	// A failed association on dedup must not bump access or leave a cue.
	var before int
	if err := db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, first.Observation.ID).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL().Exec(`CREATE TRIGGER reject_cue BEFORE INSERT ON observation_cues WHEN NEW.cue='cmd:blocked' BEGIN SELECT RAISE(ABORT,'blocked'); END`); err != nil {
		t.Fatal(err)
	}
	blocked = base
	blocked.Cues = []string{"cmd:blocked"}
	if _, err := mem.Save(ctx, blocked); err == nil {
		t.Fatal("dedup cue write unexpectedly succeeded")
	}
	var after int
	if err := db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, first.Observation.ID).Scan(&after); err != nil || before != after || cueCount(first.Observation.ID) != 2 {
		t.Fatalf("dedup failure changed survivor: before=%d after=%d err=%v", before, after, err)
	}
	if _, err := db.SQL().Exec(`DROP TRIGGER reject_cue`); err != nil {
		t.Fatal(err)
	}

	// Normalized near-duplicate folding also attaches cues to the survivor.
	near := base
	near.Content = "Check status before commit!"
	near.Cues = []string{"cmd:git status"}
	merged, err := mem.Save(ctx, near)
	if err != nil || merged.NearDup == nil || merged.Observation.ID != first.Observation.ID || cueCount(first.Observation.ID) != 3 {
		t.Fatalf("near duplicate cue association: %+v %v", merged, err)
	}

	// Supersession leaves historical cues on the old row, but only a cue
	// explicitly written on the successor can fire in the live matcher.
	replacement := memory.SaveInput{AgentID: "a", Project: "p", Title: "new rule", Content: "use a reviewed commit", Type: memory.TypeConvention, ReplacesID: first.Observation.ID, Cues: []string{"cmd:gh pr create"}}
	next, err := mem.Save(ctx, replacement)
	if err != nil || next.Observation.ID == first.Observation.ID || cueCount(first.Observation.ID) != 3 || cueCount(next.Observation.ID) != 1 {
		t.Fatalf("retirement cue state: %+v %v", next, err)
	}
	matcher := memory.NewCueService(memory.CueConfig{Store: db.Cues()})
	for _, tc := range []struct {
		command string
		want    int
	}{
		{"git commit -m x", 0},
		{"gh pr create", 1},
	} {
		got, err := matcher.Match(ctx, memory.CueMatchInput{AgentID: "a", Project: "p", Command: tc.command})
		if err != nil || len(got) != tc.want {
			t.Fatalf("after retirement %q matches=%d want=%d err=%v", tc.command, len(got), tc.want, err)
		}
	}
}
