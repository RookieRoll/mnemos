package mcp_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type fixedEnv struct {
	t        *testing.T
	client   *mcpsdk.ClientSession
	server   *mcpsdk.ServerSession
	db       *storage.DB
	mem      *memory.Service
	sessions *session.Service
	core     *continuity.Service
}

func newFixedEnv(t *testing.T, fixedAgent, project string, withContinuity bool) *fixedEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := storage.Open(context.Background(), filepath.Join(dir, "fixed.db"))
	if err != nil {
		t.Fatal(err)
	}
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches(),
	})
	cfg := mcp.Config{
		Name: "mnemos", Profile: "maintenance", Version: "test",
		FixedAgentID: fixedAgent, DefaultProject: project,
		Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	core := continuity.New(continuity.Config{Store: db.Continuity()})
	if withContinuity {
		flow := continuityflow.New(continuityflow.Config{Core: core, LegacySessions: sessions, Composer: pw})
		cfg.Flow = flow
		cfg.Continuity = flow
	}
	srv := mcp.NewServer(cfg)
	ctx := context.Background()
	t1, t2 := mcpsdk.NewInMemoryTransports()
	serverSession, err := srv.SDK().Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "test-client", Version: "0"}, nil)
	clientSession, err := client.Connect(ctx, t2, nil)
	if err != nil {
		_ = serverSession.Close()
		t.Fatal(err)
	}
	env := &fixedEnv{t: t, client: clientSession, server: serverSession, db: db, mem: mem, sessions: sessions, core: core}
	t.Cleanup(func() {
		_ = clientSession.Close()
		_ = serverSession.Close()
		_ = db.Close()
	})
	return env
}

func (e *fixedEnv) call(name string, args any) (*mcpsdk.CallToolResult, string) {
	e.t.Helper()
	res, err := e.client.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		e.t.Fatalf("CallTool %s: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
			text = tc.Text
		}
	}
	return res, text
}

func jsonMap(t *testing.T, text string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("invalid JSON %q: %v", text, err)
	}
	return m
}

func saveDirect(t *testing.T, mem *memory.Service, agent, project, title, content string) string {
	t.Helper()
	res, err := mem.Save(context.Background(), memory.SaveInput{
		Title: title, Content: content, Type: memory.TypeCorrection,
		AgentID: agent, Project: project, Importance: 7,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res.Observation.ID
}

func TestFixedAgentFillsOmittedAndRejectsConflict(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", false)

	res, text := env.call("mnemos_save", map[string]any{"title": "fixed omitted", "content": "content one", "type": "pattern"})
	if res.IsError {
		t.Fatal(text)
	}
	id := jsonMap(t, text)["id"].(string)
	_, getText := env.call("mnemos_get", map[string]any{"id": id})
	obs := jsonMap(t, getText)
	if obs["AgentID"] != "agent-fixed" || obs["Project"] != "proj" {
		t.Fatalf("stored identity=%v/%v", obs["AgentID"], obs["Project"])
	}

	res, text = env.call("mnemos_save", map[string]any{
		"title": "same value", "content": "content two", "type": "pattern", "agent_id": "agent-fixed", "project": "proj",
	})
	if res.IsError {
		t.Fatal(text)
	}

	res, text = env.call("mnemos_save", map[string]any{
		"title": "conflict save", "content": "must not store", "type": "pattern", "agent_id": "other", "project": "proj",
	})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflict save res.IsError=%v text=%s", res.IsError, text)
	}
	_, searchText := env.call("mnemos_search", map[string]any{"query": "must not store", "project": "proj"})
	if results := jsonMap(t, searchText)["results"].([]any); len(results) != 0 {
		t.Fatalf("conflicting save wrote a record: %s", searchText)
	}

	res, text = env.call("mnemos_search", map[string]any{"query": "fixed", "project": "proj", "agent_id": "other"})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflict search res.IsError=%v text=%s", res.IsError, text)
	}

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemos_correct", map[string]any{"title": "correct fixed", "tried": "a", "wrong_because": "b", "fix": "c"}},
		{"mnemos_convention", map[string]any{"title": "convention fixed", "rule": "always do x"}},
	} {
		res, text := env.call(tc.tool, tc.args)
		if res.IsError {
			t.Fatalf("%s: %s", tc.tool, text)
		}
		id := jsonMap(t, text)["id"].(string)
		_, got := env.call("mnemos_get", map[string]any{"id": id})
		if obs := jsonMap(t, got); obs["AgentID"] != "agent-fixed" || obs["Project"] != "proj" {
			t.Fatalf("%s stored identity=%v/%v", tc.tool, obs["AgentID"], obs["Project"])
		}
	}

	if res, text := env.call("mnemos_touch", map[string]any{"path": "main.go"}); res.IsError {
		t.Fatal(text)
	}
	if res, text := env.call("mnemos_touch", map[string]any{"path": "main.go", "agent_id": "other"}); !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflict touch res.IsError=%v text=%s", res.IsError, text)
	}

	if res, text := env.call("mnemos_skill_save", map[string]any{"name": "build", "description": "build it", "procedure": "1. go build"}); res.IsError {
		t.Fatal(text)
	}
	_, matchText := env.call("mnemos_skill_match", map[string]any{"query": "build"})
	if !strings.Contains(matchText, "build") {
		t.Fatalf("skill match missing fixed skill: %s", matchText)
	}
	if res, text := env.call("mnemos_skill_match", map[string]any{"query": "build", "agent_id": "other"}); !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflict match res.IsError=%v text=%s", res.IsError, text)
	}
}

func TestFixedAgentUnsetPreservesLegacyBehavior(t *testing.T) {
	env := newFixedEnv(t, "", "proj", false)
	res, text := env.call("mnemos_save", map[string]any{"title": "legacy omitted", "content": "legacy content", "type": "pattern"})
	if res.IsError {
		t.Fatal(text)
	}
	id := jsonMap(t, text)["id"].(string)
	_, got := env.call("mnemos_get", map[string]any{"id": id})
	if obs := jsonMap(t, got); obs["AgentID"] != "default" || obs["Project"] != "proj" {
		t.Fatalf("legacy identity=%v/%v", obs["AgentID"], obs["Project"])
	}
	res, text = env.call("mnemos_save", map[string]any{"title": "explicit", "content": "other", "type": "pattern", "agent_id": "other", "project": "other-project"})
	if res.IsError {
		t.Fatal(text)
	}
	otherID := jsonMap(t, text)["id"].(string)
	if res, text := env.call("mnemos_get", map[string]any{"id": otherID}); res.IsError || !strings.Contains(text, "other-project") {
		t.Fatalf("legacy cross-scope read failed res.IsError=%v text=%s", res.IsError, text)
	}
}

func continuityStartArgs(root, startKey string) map[string]any {
	return map[string]any{
		"protocol_version": 1, "project": "proj", "cwd": root, "workspace_root": root,
		"harness_kind": "test", "start_key": startKey,
	}
}

func TestFixedAgentRejectsTopLevelAndNestedContinuityConflicts(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", true)
	root := t.TempDir()

	res, text := env.call("mnemos_session_start", map[string]any{"continuity": continuityStartArgs(root, "nested-ok")})
	if res.IsError {
		t.Fatal(text)
	}
	obj := jsonMap(t, text)
	if obj["agent_id"] != "agent-fixed" || obj["project"] != "proj" {
		t.Fatalf("continuity identity=%v/%v", obj["agent_id"], obj["project"])
	}

	badNested := continuityStartArgs(root, "nested-bad")
	badNested["agent_id"] = "other"
	res, text = env.call("mnemos_session_start", map[string]any{"continuity": badNested})
	if !res.IsError || jsonMap(t, text)["code"] != "conflict" {
		t.Fatalf("nested conflict res.IsError=%v text=%s", res.IsError, text)
	}

	res, text = env.call("mnemos_session_start", map[string]any{
		"agent_id": "other", "continuity": continuityStartArgs(root, "top-bad"),
	})
	if !res.IsError || jsonMap(t, text)["code"] != "conflict" {
		t.Fatalf("top-level continuity conflict res.IsError=%v text=%s", res.IsError, text)
	}

	sameNested := continuityStartArgs(root, "nested-same")
	sameNested["agent_id"] = "agent-fixed"
	if res, text := env.call("mnemos_session_start", map[string]any{"continuity": sameNested}); res.IsError {
		t.Fatal(text)
	}
	sameBoth := continuityStartArgs(root, "both-same")
	sameBoth["agent_id"] = "agent-fixed"
	if res, text := env.call("mnemos_session_start", map[string]any{"agent_id": "agent-fixed", "continuity": sameBoth}); res.IsError {
		t.Fatal(text)
	}
	res, text = env.call("mnemos_session_start", map[string]any{"project": "proj", "goal": "g", "agent_id": "other"})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("legacy conflict res.IsError=%v text=%s", res.IsError, text)
	}
	res, text = env.call("mnemos_save", map[string]any{"title": "extra", "content": "x", "type": "pattern", "meta": map[string]any{"agent_id": "other"}})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("raw nested conflict res.IsError=%v text=%s", res.IsError, text)
	}
}

func TestFixedAgentIDReadsWritesAndRetriesStayScoped(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", false)
	ctx := context.Background()
	ownID := saveDirect(t, env.mem, "agent-fixed", "proj", "own title", "own searchable body")
	foreignAgentID := saveDirect(t, env.mem, "other", "proj", "secret foreign agent", "secret body one")
	foreignProjectID := saveDirect(t, env.mem, "agent-fixed", "other", "secret foreign project", "secret body two")

	if res, text := env.call("mnemos_get", map[string]any{"id": ownID}); res.IsError || !strings.Contains(text, "own title") {
		t.Fatalf("own get failed: %s", text)
	}
	for _, id := range []string{foreignAgentID, foreignProjectID, "missing-id"} {
		res, text := env.call("mnemos_get", map[string]any{"id": id})
		if !res.IsError || !strings.Contains(text, "observation not found: "+id) || strings.Contains(text, "secret") {
			t.Fatalf("foreign get id=%s res.IsError=%v text=%s", id, res.IsError, text)
		}
	}

	res, text := env.call("mnemos_get_many", map[string]any{"project": "proj", "ids": []string{ownID, foreignAgentID, foreignProjectID}})
	if res.IsError {
		t.Fatal(text)
	}
	var batch struct {
		Items []struct {
			ID          string         `json:"id"`
			Status      string         `json:"status"`
			Observation map[string]any `json:"observation"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(text), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Items) != 3 || batch.Items[0].Status != "ok" || batch.Items[1].Status != "unavailable" || batch.Items[2].Status != "unavailable" {
		t.Fatalf("batch items=%+v", batch.Items)
	}
	if strings.Contains(text, "secret") {
		t.Fatalf("batch leaked body: %s", text)
	}

	res, text = env.call("mnemos_search", map[string]any{"query": "secret", "project": "proj"})
	if results := jsonMap(t, text)["results"].([]any); len(results) != 0 {
		t.Fatalf("search leaked foreign data: %s", text)
	}
	res, text = env.call("mnemos_context", map[string]any{"query": "secret"})
	if res.IsError || strings.Contains(text, "secret") {
		t.Fatalf("context leaked foreign data: %s", text)
	}
	res, text = env.call("mnemos_context", map[string]any{"query": "own searchable"})
	if res.IsError || !strings.Contains(text, "own title") {
		t.Fatalf("context missed own data: %s", text)
	}
	res, text = env.call("mnemos_neighborhood", map[string]any{"id": foreignProjectID, "project": "proj"})
	if strings.Contains(text, "secret") {
		t.Fatalf("neighborhood leaked foreign data: %s", text)
	}
	res, text = env.call("mnemos_get_many", map[string]any{"project": "other", "ids": []string{ownID}})
	if res.IsError {
		t.Fatal(text)
	}
	batch.Items = nil
	if err := json.Unmarshal([]byte(text), &batch); err != nil {
		t.Fatal(err)
	}
	if len(batch.Items) != 1 || batch.Items[0].Status != "unavailable" {
		t.Fatalf("cross-project batch items=%+v", batch.Items)
	}

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemos_delete", map[string]any{"id": foreignProjectID}},
		{"mnemos_pin", map[string]any{"id": foreignProjectID, "pinned": true}},
		{"mnemos_promote", map[string]any{"id": foreignProjectID, "to_tier": "curated", "why_better": "concrete signal for test"}},
		{"mnemos_link", map[string]any{"source_id": foreignProjectID, "target_id": ownID, "link_type": "related"}},
		{"mnemos_evidence_check", map[string]any{"observation_id": foreignProjectID, "evidence_key": strings.Repeat("a", 64), "status": "unverified"}},
	} {
		if res, text := env.call(tc.tool, tc.args); !res.IsError || strings.Contains(text, "secret") {
			t.Fatalf("%s foreign res.IsError=%v text=%s", tc.tool, res.IsError, text)
		}
	}
	if _, err := env.mem.Get(ctx, foreignProjectID); err != nil {
		t.Fatalf("foreign record was changed or deleted: %v", err)
	}

	// Retry idempotency uses the fixed subject and project.
	payload := map[string]any{"title": "retry fixed", "content": "retry stable body", "type": "pattern", "event_key": "retry-fixed-1"}
	res1, text1 := env.call("mnemos_save", payload)
	res2, text2 := env.call("mnemos_save", payload)
	if res1.IsError || res2.IsError || jsonMap(t, text1)["id"] != jsonMap(t, text2)["id"] {
		t.Fatalf("retry not idempotent: %s / %s", text1, text2)
	}
	_, got := env.call("mnemos_get", map[string]any{"id": jsonMap(t, text1)["id"].(string)})
	if obs := jsonMap(t, got); obs["AgentID"] != "agent-fixed" || obs["Project"] != "proj" {
		t.Fatalf("retry identity=%v/%v", obs["AgentID"], obs["Project"])
	}
}

func TestFixedAgentSessionsAndContinuityRecovery(t *testing.T) {
	env := newFixedEnv(t, "agent-fixed", "proj", true)
	ctx := context.Background()

	res, text := env.call("mnemos_session_start", map[string]any{"goal": "fixed legacy"})
	if res.IsError {
		t.Fatal(text)
	}
	sessID := jsonMap(t, text)["session_id"].(string)
	sess, err := env.sessions.Get(ctx, sessID)
	if err != nil || sess.AgentID != "agent-fixed" || sess.Project != "proj" {
		t.Fatalf("legacy session=%+v err=%v", sess, err)
	}
	if res, text := env.call("mnemos_session_end", map[string]any{"session_id": sessID, "summary": "done"}); res.IsError || !strings.Contains(text, "closed (ok)") {
		t.Fatalf("own session end failed: %s", text)
	}

	foreignSession, err := env.sessions.Open(ctx, session.OpenInput{AgentID: "other", Project: "proj", Goal: "foreign"})
	if err != nil {
		t.Fatal(err)
	}
	res, text = env.call("mnemos_session_end", map[string]any{"session_id": foreignSession.ID, "summary": "x"})
	if !res.IsError || jsonMap(t, text)["code"] != "session_not_owned" {
		t.Fatalf("foreign end res.IsError=%v text=%s", res.IsError, text)
	}
	if got, err := env.sessions.Get(ctx, foreignSession.ID); err != nil || got.EndedAt != nil {
		t.Fatalf("foreign session changed: %+v err=%v", got, err)
	}
	otherProjectSession, err := env.sessions.Open(ctx, session.OpenInput{AgentID: "agent-fixed", Project: "other", Goal: "other project"})
	if err != nil {
		t.Fatal(err)
	}
	res, text = env.call("mnemos_session_end", map[string]any{"session_id": otherProjectSession.ID, "summary": "x"})
	if !res.IsError || jsonMap(t, text)["code"] != "session_not_owned" {
		t.Fatalf("cross-project end res.IsError=%v text=%s", res.IsError, text)
	}

	root := t.TempDir()
	res, text = env.call("mnemos_session_start", map[string]any{"continuity": continuityStartArgs(root, "continuity-fixed")})
	if res.IsError {
		t.Fatal(text)
	}
	cpSession := jsonMap(t, text)["session_id"].(string)
	res, text = env.call("mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": cpSession,
		"action": "save", "expected_revision": 0, "request_id": "cp-1",
		"payload": map[string]any{"task": "own task", "state": "active", "summary": "OWN_CHECKPOINT"},
	})
	if res.IsError || jsonMap(t, text)["status"] != "applied" {
		t.Fatalf("checkpoint omitted agent failed: %s", text)
	}
	res, text = env.call("mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "agent_id": "other", "cwd": root, "workspace_root": root, "session_id": cpSession,
		"action": "save", "expected_revision": 1, "request_id": "cp-2",
		"payload": map[string]any{"task": "bad", "state": "active", "summary": "x"},
	})
	if !res.IsError || jsonMap(t, text)["code"] != "conflict" {
		t.Fatalf("checkpoint conflict res.IsError=%v text=%s", res.IsError, text)
	}

	// A workspace-published checkpoint in another project must stay invisible.
	otherOut, err := env.core.Open(ctx, continuity.OpenInput{
		ProtocolVersion: 1, AgentID: "agent-fixed", Project: "other", CWD: root, WorkspaceRoot: root,
		HarnessKind: "test", StartKey: "other-project-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	if _, err := env.core.Checkpoint(ctx, continuity.CheckpointInput{
		ProtocolVersion: 1, AgentID: "agent-fixed", CWD: root, WorkspaceRoot: root, SessionID: otherOut.SessionID,
		Action: "save", ExpectedRevision: &zero, RequestID: "other-cp", Visibility: "workspace",
		Payload: &continuity.Payload{Task: "other", State: "active", Summary: "OTHER_PROJECT_SECRET"},
	}); err != nil {
		t.Fatal(err)
	}
	res, text = env.call("mnemos_resume_context", map[string]any{
		"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": cpSession,
	})
	if res.IsError || strings.Contains(text, "OTHER_PROJECT_SECRET") {
		t.Fatalf("resume leaked or failed res.IsError=%v text=%s", res.IsError, text)
	}
	res, text = env.call("mnemos_resume_context", map[string]any{
		"protocol_version": 1, "agent_id": "other", "cwd": root, "workspace_root": root, "session_id": cpSession,
	})
	if !res.IsError || jsonMap(t, text)["code"] != "conflict" {
		t.Fatalf("resume conflict res.IsError=%v text=%s", res.IsError, text)
	}
	res, text = env.call("mnemos_resume_context", map[string]any{
		"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": otherOut.SessionID,
	})
	if !res.IsError || strings.Contains(text, "OTHER_PROJECT_SECRET") {
		t.Fatalf("cross-project resume res.IsError=%v text=%s", res.IsError, text)
	}

	foreignOut, err := env.core.Open(ctx, continuity.OpenInput{
		ProtocolVersion: 1, AgentID: "other", Project: "proj", CWD: root, WorkspaceRoot: root,
		HarnessKind: "test", StartKey: "foreign-agent-session",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, text = env.call("mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": foreignOut.SessionID,
		"action": "save", "expected_revision": 0, "request_id": "foreign-cp",
		"payload": map[string]any{"task": "x", "state": "active", "summary": "x"},
	})
	if !res.IsError || jsonMap(t, text)["code"] != "unavailable" {
		t.Fatalf("foreign checkpoint res.IsError=%v text=%s", res.IsError, text)
	}
	res, text = env.call("mnemos_resume_context", map[string]any{
		"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": foreignOut.SessionID,
	})
	if !res.IsError || jsonMap(t, text)["code"] != "unavailable" {
		t.Fatalf("foreign resume res.IsError=%v text=%s", res.IsError, text)
	}
}
