package mcp_test

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func newHTTPTitleIndexEnv(t *testing.T) *httpTestEnv {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "http-title-index.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches(),
	})
	flow := continuityflow.New(continuityflow.Config{
		Core:           continuity.New(continuity.Config{Store: db.Continuity()}),
		LegacySessions: sessions, Composer: pw, ContinuityIndex: true, PrewarmMaxTokens: 500,
	})
	e := &httpTestEnv{
		t: t, db: db, sessions: sessions, timeout: time.Minute,
		base: mcp.Config{
			Flow: flow, Name: "mnemos", Profile: "maintenance", Version: "test-http",
			Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw,
			Cues:   memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
	e.startServer([]string{httpAgentA, httpAgentB})
	t.Cleanup(func() {
		if e.ts != nil {
			e.ts.Close()
		}
	})
	return e
}

func TestHTTPContinuityTitleIndexIncludesSharedAndIsolatesPrivate(t *testing.T) {
	env := newHTTPTitleIndexEnv(t)
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)
	saveA := func(args map[string]any) string {
		t.Helper()
		out := mustHTTPToolJSON(t, clientA, "mnemos_save", args)
		id, _ := out["id"].(string)
		if id == "" {
			t.Fatalf("save returned no id: %v", out)
		}
		return id
	}
	sharedID := saveA(map[string]any{
		"title": "SHARED TITLE", "content": "shared body", "type": "pattern", "project": "proj",
		"source_kind": "user", "trust_tier": "curated",
	})
	saveA(map[string]any{
		"title": "PRIVATE TITLE", "content": "private body", "type": "decision", "project": "proj",
	})
	saveA(map[string]any{
		"title": "RAW TITLE", "content": "raw body", "type": "pattern", "project": "proj",
		"source_kind": "user", "trust_tier": "raw",
	})
	saveA(map[string]any{
		"title": "OTHER PROJECT TITLE", "content": "other project body", "type": "pattern", "project": "otherproj",
		"source_kind": "user", "trust_tier": "curated",
	})
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	saveA(map[string]any{
		"title": "EXPIRED TITLE", "content": "expired body", "type": "pattern", "project": "proj",
		"source_kind": "user", "trust_tier": "curated", "valid_until": past,
	})

	root := t.TempDir()
	started := mustHTTPToolJSON(t, clientB, "mnemos_session_start", map[string]any{
		"project": "proj",
		"continuity": map[string]any{
			"protocol_version": 1, "project": "proj", "cwd": root, "workspace_root": root,
			"harness_kind": "test", "start_key": "http-title-shared",
		},
	})
	prewarm, _ := started["prewarm"].(string)
	if !strings.Contains(prewarm, sharedID) || !strings.Contains(prewarm, "SHARED TITLE") || !strings.Contains(prewarm, "("+httpAgentA+")") {
		t.Fatalf("HTTP fixed continuity title index missed shared record/author %s: %s", sharedID, prewarm)
	}
	for _, forbidden := range []string{"PRIVATE TITLE", "RAW TITLE", "OTHER PROJECT TITLE", "EXPIRED TITLE"} {
		if strings.Contains(prewarm, forbidden) {
			t.Fatalf("HTTP title index leaked %s: %s", forbidden, prewarm)
		}
	}
}
