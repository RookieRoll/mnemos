package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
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

type mp306Actor struct {
	id, goal string
	cs       *mcpsdk.ClientSession
}

func mp306JSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func mp306Tool(t *testing.T, ctx context.Context, cs *mcpsdk.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("tool %s: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
			text = tc.Text
		}
	}
	return text, res.IsError
}

func mp306ToolJSON(t *testing.T, ctx context.Context, cs *mcpsdk.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	text, isErr := mp306Tool(t, ctx, cs, name, args)
	if isErr {
		t.Fatalf("tool %s error: %s", name, text)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(text), &v); err != nil {
		t.Fatalf("tool %s non-JSON response %q: %v", name, text, err)
	}
	return v
}

func mp306Start(t *testing.T, ctx context.Context, db *storage.DB, f managedCLIFixture, tag, project, root, goal string) (mp306Actor, string) {
	t.Helper()
	w, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	host := func(_ context.Context, id string) (access.Policy, bool, error) {
		return access.Policy{
			Identity: access.Identity{HostID: "synthetic", HostInstance: "host-" + tag, SubjectID: f.subject, ProjectID: project, WorkspaceID: w.Key, SessionID: id},
			Mode:     access.ReadOnly, WriterID: f.subject, Recall: true, Inject: true, Capture: false, Touch: false,
		}, true, nil
	}
	sess := session.NewService(session.Config{Store: db.Sessions()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	flow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sess, Composer: pw,
		BindSession: newHostPolicyBinder(db.Access(), host),
	})
	srv := mcp.NewServer(mcp.Config{
		Memory: memory.NewService(memory.Config{Store: db.Observations()}), Sessions: sess,
		Skills: skills.NewService(skills.Config{Store: db.Skills()}), Touches: db.Touches(),
		Prewarm: pw, Flow: flow, Access: db.Access(), HostPolicy: host,
		DefaultProject: project, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	cs, ss := dialStockMCP(t, ctx, srv)
	t.Cleanup(func() { cs.Close(); ss.Close() })
	v := mp306ToolJSON(t, ctx, cs, "mnemos_session_start", map[string]any{
		"agent_id": f.subject, "project": project, "goal": goal,
		"continuity": map[string]any{
			"protocol_version": 1, "start_key": "306-" + tag, "harness_kind": "pi",
			"cwd": root, "workspace_root": root, "agent_id": f.subject, "project": project, "goal": goal,
		},
	})
	id, _ := v["session_id"].(string)
	if id == "" {
		t.Fatalf("%s start missing session_id: %s", tag, mp306JSON(t, v))
	}
	initial, _ := v["prewarm"].(string)
	return mp306Actor{id: id, goal: goal, cs: cs}, initial
}

func mp306Save(t *testing.T, ctx context.Context, c mp306Actor, subject, root, requestID string, rev int, visibility, task, summary string) {
	t.Helper()
	v := mp306ToolJSON(t, ctx, c.cs, "mnemos_checkpoint", map[string]any{
		"protocol_version": 1, "session_id": c.id, "agent_id": subject, "cwd": root, "workspace_root": root,
		"action": "save", "expected_revision": rev, "request_id": requestID, "visibility": visibility,
		"payload": map[string]any{"task": task, "state": "active", "summary": summary},
	})
	if v["status"] != "applied" {
		t.Fatalf("checkpoint save %s: %s", requestID, mp306JSON(t, v))
	}
}

func mp306CLI(t *testing.T, ctx context.Context, sessionID, op string, payload map[string]any) (map[string]any, error, string) {
	t.Helper()
	var callErr error
	out := captureStdout(t, func() {
		callErr = runContinuity(withTrustedHostBinding(ctx, trustedHostBinding{SessionID: sessionID}), []string{op, "--payload", mp306JSON(t, payload)})
	})
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("continuity %s non-JSON %q (callErr=%v): %v", op, out, callErr, err)
	}
	return v, callErr, out
}

func mp306Prewarm(t *testing.T, ctx context.Context, sessionID, project, root string) map[string]any {
	t.Helper()
	payload := mp306JSON(t, map[string]any{"hook_event_name": "SessionStart", "cwd": root, "session_id": sessionID})
	var callErr error
	out := captureStdout(t, func() {
		callErr = runPrewarm(withTrustedHostBinding(ctx, trustedHostBinding{SessionID: sessionID}),
			[]string{"--open-session=false", "--format", "json", "--payload", payload})
	})
	if callErr != nil {
		t.Fatalf("managed prewarm: %v", callErr)
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("prewarm non-JSON %q: %v", out, err)
	}
	if v["session_id"] != sessionID || v["project"] != project {
		t.Errorf("prewarm identity got session=%v project=%v want session=%s project=%s", v["session_id"], v["project"], sessionID, project)
	}
	return v
}

func mp306NoLeak(t *testing.T, label, raw string, forbidden ...string) {
	t.Helper()
	for _, value := range forbidden {
		if value != "" && strings.Contains(raw, value) {
			t.Errorf("%s leaked %q: %s", label, value, raw)
		}
	}
}

func mp306CheckpointSQL(t *testing.T, db *storage.DB, id string, wantRev int, wantVis, wantBody, forbidBody string) {
	t.Helper()
	var rev int
	var vis, payload string
	if err := db.SQL().QueryRow("select revision,visibility,coalesce(payload,'') from session_checkpoints where session_id=?", id).Scan(&rev, &vis, &payload); err != nil {
		t.Fatal(err)
	}
	if rev != wantRev || vis != wantVis || !strings.Contains(payload, wantBody) || (forbidBody != "" && strings.Contains(payload, forbidBody)) {
		t.Fatalf("checkpoint SQL session=%s rev=%d vis=%s payload=%s want rev=%d vis=%s body=%q forbid=%q", id, rev, vis, payload, wantRev, wantVis, wantBody, forbidBody)
	}
}

func TestManagedPrewarmHidesPrivateGoalAndEndedSummary(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	db := f.openDB(t)
	t.Cleanup(func() { _ = db.Close() })
	const project = "P"
	const goalA = "synthetic A-private"
	const summaryA = "SUMMARY306-A-private"
	root := f.root

	a, initialA := mp306Start(t, ctx, db, f, "A-private", project, root, goalA)
	mp306NoLeak(t, "A initial prewarm", initialA, goalA, "body306-A")
	if _, err := memory.NewService(memory.Config{Store: db.Observations()}).Save(ctx, memory.SaveInput{
		AgentID: f.subject, Project: project, Title: "authorized306 knowledge",
		Content: "P authorized knowledge 306 detail applies here", Type: memory.TypeCorrection, Importance: 8,
	}); err != nil {
		t.Fatal(err)
	}
	mp306Save(t, ctx, a, f.subject, root, "306-save-a", 0, "owner", "task-A", "body306-A")
	mp306CheckpointSQL(t, db, a.id, 1, "owner", "body306-A", "")

	b, initialB := mp306Start(t, ctx, db, f, "B", project, root, "synthetic B")
	mp306NoLeak(t, "B continuity start prewarm", initialB, a.id, goalA, "body306-A")

	before := mp306Prewarm(t, ctx, b.id, project, root)
	t.Logf("prewarm step 13 response: %s", mp306JSON(t, before))
	textBefore, _ := before["text"].(string)
	mp306NoLeak(t, "B prewarm before clear", textBefore+" "+mp306JSON(t, before), a.id, goalA, "body306-A")
	if !strings.Contains(textBefore, "authorized306 knowledge") {
		t.Errorf("B managed prewarm dropped authorized project knowledge: %s", textBefore)
	}

	cleared, clearErr, clearOut := mp306CLI(t, ctx, a.id, "checkpoint", map[string]any{
		"protocol_version": 1, "session_id": a.id, "agent_id": f.subject, "cwd": root, "workspace_root": root,
		"action": "clear", "expected_revision": 1, "request_id": "306-clear-a",
	})
	if clearErr != nil || cleared["status"] != "applied" {
		t.Fatalf("A clear err=%v body=%s", clearErr, clearOut)
	}
	mp306CheckpointSQL(t, db, a.id, 2, "owner", "", "body306-A")
	aOwn, aOwnErr, aOwnOut := mp306CLI(t, ctx, a.id, "context", map[string]any{
		"protocol_version": 1, "session_id": a.id, "agent_id": f.subject, "cwd": root, "workspace_root": root,
		"source_session_id": a.id,
	})
	if aOwnErr != nil || aOwn["status"] != "cleared" {
		t.Fatalf("A own context err=%v body=%s", aOwnErr, aOwnOut)
	}
	mp306NoLeak(t, "A own cleared context", aOwnOut, "body306-A")
	bReadA, bReadErr, bReadOut := mp306CLI(t, ctx, b.id, "context", map[string]any{
		"protocol_version": 1, "session_id": b.id, "agent_id": f.subject, "cwd": root, "workspace_root": root,
		"source_session_id": a.id,
	})
	if bReadErr == nil || bReadA["code"] != "unavailable" {
		t.Fatalf("B explicit cleared A err=%v body=%s", bReadErr, bReadOut)
	}
	mp306NoLeak(t, "B explicit cleared A", bReadOut, a.id)

	if text, isErr := mp306Tool(t, ctx, a.cs, "mnemos_session_end", map[string]any{"session_id": a.id, "summary": summaryA}); isErr {
		t.Fatalf("A session_end: %s", text)
	}
	var storedSummary string
	if err := db.SQL().QueryRow("select summary from sessions where id=? and ended_at is not null", a.id).Scan(&storedSummary); err != nil || storedSummary != summaryA {
		t.Fatalf("A ended SQL summary=%q err=%v", storedSummary, err)
	}

	after := mp306Prewarm(t, ctx, b.id, project, root)
	t.Logf("prewarm step 21 response: %s", mp306JSON(t, after))
	textAfter, _ := after["text"].(string)
	mp306NoLeak(t, "B prewarm after A ended", textAfter+" "+mp306JSON(t, after), a.id, goalA, summaryA, "body306-A")
	if !strings.Contains(textAfter, "authorized306 knowledge") {
		t.Errorf("B managed prewarm after A ended dropped authorized project knowledge: %s", textAfter)
	}
}

func TestManagedPrewarmOpenAndLegacyBoundHidePrivateSessions(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	db := f.openDB(t)
	t.Cleanup(func() { _ = db.Close() })
	sess := session.NewService(session.Config{Store: db.Sessions()})
	private, err := sess.Open(ctx, session.OpenInput{AgentID: f.subject, Project: f.project, Goal: "synthetic A-private"})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Close(ctx, session.CloseInput{ID: private.ID, Summary: "SUMMARY306-A-private"}); err != nil {
		t.Fatal(err)
	}
	payload := mp306JSON(t, map[string]any{"hook_event_name": "SessionStart", "cwd": f.root, "session_id": "host-open-306"})
	var callErr error
	out := captureStdout(t, func() {
		callErr = runPrewarm(withTrustedHostBinding(ctx, trustedHostBinding{Policy: f.provider}), []string{"--project", f.project, "--format", "json", "--payload", payload})
	})
	if callErr != nil {
		t.Fatalf("managed prewarm open: %v", callErr)
	}
	var opened map[string]any
	if err := json.Unmarshal([]byte(out), &opened); err != nil {
		t.Fatalf("managed prewarm open non-JSON %q: %v", out, err)
	}
	openID, _ := opened["session_id"].(string)
	if openID == "" || opened["project"] != f.project {
		t.Fatalf("managed prewarm open identity: %s", out)
	}
	text, _ := opened["text"].(string)
	mp306NoLeak(t, "managed prewarm open", text+" "+out, "synthetic A-private", "SUMMARY306-A-private")
	bound := mp306Prewarm(t, ctx, openID, f.project, f.root)
	boundText, _ := bound["text"].(string)
	mp306NoLeak(t, "managed prewarm legacy bound", boundText+" "+mp306JSON(t, bound), "synthetic A-private", "SUMMARY306-A-private")
}

func TestManagedPrewarmSharedCheckpointAndRevocation(t *testing.T) {
	f := newManagedCLIFixture(t, true)
	ctx := context.Background()
	db := f.openDB(t)
	t.Cleanup(func() { _ = db.Close() })
	const project = "P"
	const goalA = "synthetic A-private"
	root := f.root

	a, _ := mp306Start(t, ctx, db, f, "A-share", project, root, goalA)
	mp306Save(t, ctx, a, f.subject, root, "306-share-owner", 0, "owner", "task-A", "private306-A")
	mp306Save(t, ctx, a, f.subject, root, "306-share-publish", 1, "workspace", "task-shared", "shared306-A")
	mp306CheckpointSQL(t, db, a.id, 2, "workspace", "shared306-A", "private306-A")

	b, _ := mp306Start(t, ctx, db, f, "B-share", project, root, "synthetic B-share")
	selected, selErr, selOut := mp306CLI(t, ctx, b.id, "context", map[string]any{
		"protocol_version": 1, "session_id": b.id, "agent_id": f.subject, "cwd": root, "workspace_root": root,
		"source_session_id": a.id,
	})
	if selErr != nil || selected["status"] != "selected" || !strings.Contains(selOut, "shared306-A") {
		t.Fatalf("B explicit shared checkpoint err=%v body=%s", selErr, selOut)
	}

	shared := mp306Prewarm(t, ctx, b.id, project, root)
	t.Logf("prewarm shared checkpoint response: %s", mp306JSON(t, shared))
	sharedText, _ := shared["text"].(string)
	mp306NoLeak(t, "B prewarm with shared checkpoint", sharedText+" "+mp306JSON(t, shared), goalA, "private306-A", "body306-A")
	if !strings.Contains(sharedText, "candidate") || !strings.Contains(sharedText, a.id) {
		t.Errorf("B managed prewarm lost explicit shared checkpoint candidate: %s", sharedText)
	}

	mp306Save(t, ctx, a, f.subject, root, "306-share-revoke", 2, "owner", "task-A", "private306-A2")
	mp306CheckpointSQL(t, db, a.id, 3, "owner", "private306-A2", "shared306-A")
	revoked, revErr, revOut := mp306CLI(t, ctx, b.id, "context", map[string]any{
		"protocol_version": 1, "session_id": b.id, "agent_id": f.subject, "cwd": root, "workspace_root": root,
		"source_session_id": a.id,
	})
	if revErr == nil || revoked["code"] != "unavailable" {
		t.Fatalf("B explicit revoked checkpoint err=%v body=%s", revErr, revOut)
	}
	afterRevoke := mp306Prewarm(t, ctx, b.id, project, root)
	t.Logf("prewarm after revoke response: %s", mp306JSON(t, afterRevoke))
	afterText, _ := afterRevoke["text"].(string)
	mp306NoLeak(t, "B prewarm after revoke", afterText+" "+mp306JSON(t, afterRevoke), a.id, goalA, "shared306-A", "private306-A2", "body306-A")
}
