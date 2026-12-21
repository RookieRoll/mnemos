package mcp_test

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func newFixedScopeHTTPEnv(t *testing.T) (*httpTestEnv, *memory.Service) {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "fixed-scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mem := memory.NewService(memory.Config{
		Store: db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}},
		},
	})
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches(),
	})
	flow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
	})
	e := &httpTestEnv{
		t: t, db: db, sessions: sessions, timeout: time.Minute,
		base: mcp.Config{
			Flow: flow, Name: "mnemos", Profile: "maintenance", Version: "test-scope",
			FixedAgentID: "dev-pi", FixedHTTP: true, DefaultProject: "proj-a",
			Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw,
			Cues:   memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
	e.startServer([]string{"dev-pi", "reviewer"})
	t.Cleanup(func() {
		if e.ts != nil {
			e.ts.Close()
		}
	})
	return e, mem
}

func mustToolError(t *testing.T, res *toolResultLike) {
	t.Helper()
}

type toolResultLike struct{}

func TestFixedHTTPOldAndNewScopePaths(t *testing.T) {
	env, mem := newFixedScopeHTTPEnv(t)
	client := env.connect("dev-pi")
	ctx := context.Background()
	// Prepare a verified formal project record and approved global grant for audience dev-pi on proj-a.
	ctxA := access.WithFixedScope(ctx, "dev-pi", "proj-a")
	projectRec, err := mem.Save(ctxA, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "global formal", Content: "scopeword global formal", Type: memory.TypeConvention,
		SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
	if _, err := mem.VerifyObservation(ctxReview, memory.VerifyInput{
		ObservationID: projectRec.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "v1", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	grant, _, err := mem.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
		ObservationID: projectRec.Observation.ID, Project: "proj-a", AudienceSubject: "dev-pi",
		ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "g1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewed", EventKey: "a1"}); err != nil {
		t.Fatal(err)
	}

	// Old client (no scope): missing project fails; explicit project works and sees only project data.
	res, text := callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "old no project", "content": "old no project body", "type": "pattern",
	})
	if !res.IsError {
		t.Fatalf("old client save without project should fail: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "old project", "content": "scopeword old project", "type": "pattern", "project": "proj-a",
	})
	if res.IsError {
		t.Fatalf("old client project save failed: %s", text)
	}
	oldOut := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "project": "proj-a"})
	if oldOut["results"] == nil {
		t.Fatalf("old search unexpected: %v", oldOut)
	}

	// New client explicit personal: no project accepted, receipt fields present.
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "personal note", "content": "scopeword personal note", "type": "preference", "scope": "personal",
	})
	if res.IsError {
		t.Fatalf("personal save failed: %s", text)
	}
	cnew := mustHTTPToolJSON(t, client, "mnemos_correct", map[string]any{
		"title": "personal correction", "tried": "x", "wrong_because": "y", "fix": "z", "scope": "personal", "event_key": "corr-personal",
	})
	if cnew["result"] != "new" || cnew["agent_id"] != "dev-pi" || cnew["effective_id"] != cnew["id"] {
		t.Fatalf("personal correct receipt wrong: %v", cnew)
	}
	cReplay := mustHTTPToolJSON(t, client, "mnemos_correct", map[string]any{
		"title": "personal correction", "tried": "x", "wrong_because": "y", "fix": "z", "scope": "personal", "event_key": "corr-personal",
	})
	if cReplay["result"] != "replayed" || cReplay["effective_id"] != cnew["id"] {
		t.Fatalf("personal correct replay wrong: %v", cReplay)
	}
	convnew := mustHTTPToolJSON(t, client, "mnemos_convention", map[string]any{
		"title": "personal convention", "rule": "do personal thing", "scope": "personal",
	})
	if convnew["agent_id"] != "dev-pi" || convnew["effective_id"] != convnew["id"] || convnew["project"] != "" {
		t.Fatalf("personal convention receipt wrong: %v", convnew)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "personal bad", "content": "bad", "type": "pattern", "scope": "personal", "project": "proj-a",
	})
	if !res.IsError {
		t.Fatalf("personal save with project should fail: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "wild", "content": "bad", "type": "pattern", "scope": "project", "project": "*",
	})
	if !res.IsError {
		t.Fatalf("project wildcard should fail: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "direct global", "content": "bad", "type": "pattern", "scope": "global", "project": "proj-a",
	})
	if !res.IsError {
		t.Fatalf("direct global save should fail: %s", text)
	}

	// Personal search/get/get_many isolation and receipt replay/conflict.
	saved := mustHTTPToolJSON(t, client, "mnemos_save", map[string]any{
		"title": "personal retry", "content": "scopeword personal retry", "type": "pattern", "scope": "personal", "event_key": "retry-personal",
	})
	pid, _ := saved["id"].(string)
	if pid == "" || saved["scope"] != nil {
		// receipt fields checked below; scope optional
	}
	if saved["result"] != "new" || saved["agent_id"] != "dev-pi" || saved["effective_id"] != pid {
		t.Fatalf("personal receipt wrong: %v", saved)
	}
	replay := mustHTTPToolJSON(t, client, "mnemos_save", map[string]any{
		"title": "personal retry", "content": "scopeword personal retry", "type": "pattern", "scope": "personal", "event_key": "retry-personal",
	})
	if replay["result"] != "replayed" || replay["effective_id"] != pid || replay["deduped"] != false {
		t.Fatalf("personal replay receipt wrong: %v", replay)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "personal retry", "content": "different payload", "type": "pattern", "scope": "personal", "event_key": "retry-personal",
	})
	if !res.IsError {
		t.Fatalf("personal event key conflict should fail: %s", text)
	}
	psearch := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "scope": "personal"})
	results, _ := psearch["results"].([]any)
	if len(results) < 2 {
		t.Fatalf("personal search missing rows: %v", psearch)
	}
	for _, r := range results {
		m := r.(map[string]any)
		if p, ok := m["project"]; ok && p != "" && p != nil {
			t.Fatalf("personal result carried project: %v", m)
		}
	}
	oldSearch := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "project": "proj-a"})
	for _, r := range oldSearch["results"].([]any) {
		if r.(map[string]any)["id"] == pid || r.(map[string]any)["title"] == "personal retry" {
			t.Fatalf("old project search leaked personal: %v", oldSearch)
		}
	}
	res, text = callHTTPTool(t, client, "mnemos_get", map[string]any{"id": pid, "scope": "personal"})
	if res.IsError {
		t.Fatalf("personal get failed: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_get", map[string]any{"id": pid})
	if !res.IsError {
		t.Fatalf("old get should not read personal by id: %s", text)
	}
	gm := mustHTTPToolJSON(t, client, "mnemos_get_many", map[string]any{"ids": []string{pid}, "scope": "personal", "project": ""})
	items, _ := gm["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["status"] != "ok" {
		t.Fatalf("personal get_many failed: %v", gm)
	}

	// Combined read sees personal + current project + approved global.
	comb := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "scope": "combined", "project": "proj-a"})
	foundPersonal, foundGlobal := false, false
	for _, r := range comb["results"].([]any) {
		m := r.(map[string]any)
		if m["id"] == pid {
			foundPersonal = true
		}
		if m["id"] == projectRec.Observation.ID {
			foundGlobal = true
		}
	}
	if !foundPersonal || !foundGlobal {
		t.Fatalf("combined search missing personal/global: %v", comb)
	}
	glob := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "scope": "global", "project": "proj-a"})
	foundG := false
	for _, r := range glob["results"].([]any) {
		if r.(map[string]any)["id"] == projectRec.Observation.ID {
			foundG = true
		}
	}
	if !foundG {
		t.Fatalf("global search missing grant: %v", glob)
	}

	// Context query mode honours personal/combined scope and old search stays project-only.
	pctx := mustHTTPToolJSON(t, client, "mnemos_context", map[string]any{"query": "scopeword", "scope": "personal"})
	if text, _ := pctx["text"].(string); text == "" || !strings.Contains(text, "personal retry") {
		t.Fatalf("personal context missing personal content: %v", pctx)
	}
	cctx := mustHTTPToolJSON(t, client, "mnemos_context", map[string]any{"query": "scopeword", "scope": "combined", "project": "proj-a"})
	if text, _ := cctx["text"].(string); !strings.Contains(text, "personal retry") || !strings.Contains(text, "global formal") {
		t.Fatalf("combined context missing scope content: %v", cctx)
	}

	// Personal session, write binding, checkpoint save/replay/conflict/clear, resume.
	ss := mustHTTPToolJSON(t, client, "mnemos_session_start", map[string]any{"scope": "personal", "goal": "personal work"})
	psid, _ := ss["session_id"].(string)
	if psid == "" || ss["scope"] != "personal" {
		t.Fatalf("personal session start wrong: %v", ss)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "personal with session", "content": "scopeword session record", "type": "pattern", "scope": "personal", "session_id": psid,
	})
	if res.IsError {
		t.Fatalf("personal save with own session failed: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "personal other session", "content": "scopeword bad session", "type": "pattern", "scope": "personal", "session_id": "not-own-session",
	})
	if !res.IsError {
		t.Fatalf("personal save with foreign session should fail: %s", text)
	}
	cp := mustHTTPToolJSON(t, client, "mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "session_id": psid, "action": "save", "expected_revision": 0,
		"request_id": "req-1", "scope": "personal",
		"payload": map[string]any{"task": "t", "state": "active", "summary": "s"},
	})
	if cp["status"] != "applied" {
		t.Fatalf("personal checkpoint wrong: %v", cp)
	}
	cpReplay := mustHTTPToolJSON(t, client, "mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "session_id": psid, "action": "save", "expected_revision": 0,
		"request_id": "req-1", "scope": "personal",
		"payload": map[string]any{"task": "t", "state": "active", "summary": "s"},
	})
	if cpReplay["status"] != "replayed" {
		t.Fatalf("personal checkpoint replay wrong: %v", cpReplay)
	}
	res, text = callHTTPTool(t, client, "mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "session_id": psid, "action": "save", "expected_revision": 0,
		"request_id": "req-2", "scope": "personal",
		"payload": map[string]any{"task": "t", "state": "active", "summary": "s2"},
	})
	if !res.IsError {
		t.Fatalf("personal checkpoint stale revision should fail: %s", text)
	}
	rc := mustHTTPToolJSON(t, client, "mnemos_resume_context", map[string]any{
		"protocol_version": 1, "session_id": psid, "scope": "personal",
	})
	if rc["status"] != "candidates" {
		t.Fatalf("personal resume wrong: %v", rc)
	}
	cpClear := mustHTTPToolJSON(t, client, "mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "session_id": psid, "action": "clear", "expected_revision": 1,
		"request_id": "req-clear", "scope": "personal",
	})
	if cpClear["status"] != "applied" {
		t.Fatalf("personal checkpoint clear wrong: %v", cpClear)
	}
	rcCleared := mustHTTPToolJSON(t, client, "mnemos_resume_context", map[string]any{
		"protocol_version": 1, "session_id": psid, "scope": "personal",
	})
	if rcCleared["status"] != "cleared" {
		t.Fatalf("personal resume after clear wrong: %v", rcCleared)
	}
	res, text = callHTTPTool(t, client, "mnemos_session_start", map[string]any{"scope": "global", "project": "proj-a"})
	if !res.IsError {
		t.Fatalf("global session start should fail: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_session_end", map[string]any{"session_id": psid, "summary": "done", "scope": "personal"})
	if res.IsError {
		t.Fatalf("personal session end failed: %s", text)
	}
	// Session close then checkpoint is unavailable.
	res, text = callHTTPTool(t, client, "mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "session_id": psid, "action": "save", "expected_revision": 2,
		"request_id": "req-after-close", "scope": "personal",
		"payload": map[string]any{"task": "t", "state": "active", "summary": "s"},
	})
	if !res.IsError {
		t.Fatalf("checkpoint after personal session close should fail: %s", text)
	}
	// Invalid scope rejected.
	res, text = callHTTPTool(t, client, "mnemos_search", map[string]any{"query": "x", "scope": "bogus", "project": "proj-a"})
	if !res.IsError {
		t.Fatalf("invalid scope should fail: %s", text)
	}
}
