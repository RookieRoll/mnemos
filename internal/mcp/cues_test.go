package mcp_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestWriteToolsAttachCues(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "mcp-cues.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := mcp.NewServer(mcp.Config{Profile: "core", Memory: memory.NewService(memory.Config{Store: db.Observations()})})
	left, right := mcpsdk.NewInMemoryTransports()
	ss, err := srv.SDK().Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "cue-test", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	h := &harness{t: t, client: cs, server: ss}
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"mnemos_save", map[string]any{"title": "save cue", "content": "save cue body", "type": "pattern", "cues": []string{"cmd:git commit"}}},
		{"mnemos_correct", map[string]any{"title": "correct cue", "tried": "x", "wrong_because": "wrong", "fix": "y", "cues": []string{"path:**/migrations/*.sql"}}},
		{"mnemos_convention", map[string]any{"title": "convention cue", "rule": "always check", "cues": []string{"cmd:gh pr create"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, body := h.call(tc.name, tc.args)
			if res.IsError {
				t.Fatal(body)
			}
			var saved struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal([]byte(body), &saved); err != nil || saved.ID == "" {
				t.Fatalf("write result %s: %v", body, err)
			}
			var count int
			if err := db.SQL().QueryRow(`SELECT count(*) FROM observation_cues WHERE observation_id=?`, saved.ID).Scan(&count); err != nil || count != 1 {
				t.Fatalf("cue association count=%d err=%v", count, err)
			}
		})
	}
}
