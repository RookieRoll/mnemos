package storage_test

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestCueMatchRespectsActionAndMemoryScope(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "cues.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	mem := memory.NewService(memory.Config{Store: db.Observations(), Clock: func() time.Time { return now }})
	type seed struct {
		name, agent, project, cue string
		raw, retired, expired     bool
		validFrom                 *time.Time
	}
	for _, item := range []seed{
		{name: "current", agent: "a", project: "p", cue: "cmd:git commit"},
		{name: "global", agent: "a", cue: "cmd:git commit"},
		{name: "other project", agent: "a", project: "q", cue: "cmd:git commit"},
		{name: "other agent", agent: "b", project: "p", cue: "cmd:git commit"},
		{name: "retired", agent: "a", project: "p", cue: "cmd:git commit", retired: true},
		{name: "expired", agent: "a", project: "p", cue: "cmd:git commit", expired: true},
		{name: "future", agent: "a", project: "p", cue: "cmd:git commit", validFrom: &future},
		{name: "raw", agent: "a", project: "p", cue: "cmd:git commit", raw: true},
		{name: "path", agent: "a", project: "p", cue: "path:**/migrations/*.sql"},
	} {
		in := memory.SaveInput{AgentID: item.agent, Project: item.project, Title: item.name, Content: "content " + item.name, Type: memory.TypePattern, ValidFrom: item.validFrom}
		if item.raw {
			in.SourceKind, in.TrustTier = memory.SourceTool, memory.TrustRaw
		}
		saved, err := mem.Save(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.SQL().Exec(`INSERT INTO observation_cues(observation_id,cue,created_at) VALUES(?,?,?)`, saved.Observation.ID, item.cue, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if item.retired {
			if _, err := db.SQL().Exec(`UPDATE observations SET invalidated_at=? WHERE id=?`, time.Now().UTC(), saved.Observation.ID); err != nil {
				t.Fatal(err)
			}
		}
		if item.expired {
			if _, err := db.SQL().Exec(`UPDATE observations SET expires_at=? WHERE id=?`, time.Now().Add(-time.Hour).UTC(), saved.Observation.ID); err != nil {
				t.Fatal(err)
			}
		}
	}
	service := memory.NewCueService(memory.CueConfig{Store: db.Cues()})
	for _, tc := range []struct {
		name  string
		input memory.CueMatchInput
		want  []string
	}{
		{"command with options", memory.CueMatchInput{AgentID: "a", Project: "p", Command: "git -C repo commit -m x"}, []string{"current", "global"}},
		{"at effective time", memory.CueMatchInput{AgentID: "a", Project: "p", Command: "git commit", Now: future}, []string{"current", "global", "future"}},
		{"global only", memory.CueMatchInput{AgentID: "a", Command: "git commit -m x"}, []string{"global"}},
		{"other agent", memory.CueMatchInput{AgentID: "b", Project: "p", Command: "git commit -m x"}, []string{"other agent"}},
		{"path glob", memory.CueMatchInput{AgentID: "a", Project: "p", Path: "internal/storage/migrations/0013.sql"}, []string{"path"}},
		{"path miss", memory.CueMatchInput{AgentID: "a", Project: "p", Path: "internal/storage/migrations.go"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.input
			if in.Now.IsZero() {
				in.Now = now
			}
			matches, err := service.Match(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, m := range matches {
				names = append(names, m.Observation.Title)
			}
			if !reflect.DeepEqual(names, tc.want) {
				t.Fatalf("matches=%v, want %v", names, tc.want)
			}
		})
	}
}
