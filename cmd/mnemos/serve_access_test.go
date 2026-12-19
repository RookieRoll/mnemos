package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestLocalHostPolicyBindsServerScopeAndFailsClosed(t *testing.T) {
	policy, enabled, err := localHostPolicy(context.Background(), "mnemos", "host-instance", config.Default().Access)(context.Background(), "session-id")
	if err != nil || !enabled {
		t.Fatalf("enabled=%v err=%v", enabled, err)
	}
	if policy.Identity.SubjectID != "default" || policy.Identity.ProjectID != "mnemos" || policy.Identity.WorkspaceID == "" || policy.Identity.HostID != "mnemos-local" || policy.Identity.HostInstance != "host-instance" || policy.Identity.SessionID != "session-id" {
		t.Fatalf("policy identity=%+v", policy.Identity)
	}
	effective, err := access.Resolve(policy, access.RequestScope{SubjectID: "default", ProjectID: "mnemos"})
	if err != nil || !effective.Write {
		t.Fatalf("effective=%+v err=%v", effective, err)
	}
	if _, err := access.Resolve(policy, access.RequestScope{SubjectID: "delegate", ProjectID: "mnemos"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("delegate scope error=%v", err)
	}
	_, enabled, err = localHostPolicy(context.Background(), "", "host-instance", config.Default().Access)(context.Background(), "session-id")
	if enabled || err == nil {
		t.Fatalf("missing project enabled=%v err=%v", enabled, err)
	}
}

func TestStockHostPolicyThroughMCPServeSession(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "serve-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	project := "checkout"
	srv := mcp.NewServer(mcp.Config{Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw, Access: db.Access(), HostPolicy: localHostPolicy(ctx, project, "host-instance", config.Default().Access), DefaultProject: project, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	left, right := mcpsdk.NewInMemoryTransports()
	ss, err := srv.SDK().Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "stock-serve-policy-test", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	if _, err := cs.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("unbound connection read a managed resource")
	}
	started, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"goal": "synthetic task A"}})
	if err != nil || started.IsError {
		t.Fatal(err)
	}
	var taskA struct {
		SessionID string `json:"session_id"`
	}
	if len(started.Content) == 0 || json.Unmarshal([]byte(started.Content[0].(*mcpsdk.TextContent).Text), &taskA) != nil || taskA.SessionID == "" {
		t.Fatalf("task A session receipt=%+v", started)
	}
	current, err := cs.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"})
	if err != nil || len(current.Contents) == 0 {
		t.Fatalf("bound current-session resource=%+v err=%v", current, err)
	}
	var currentView struct {
		ID string `json:"ID"`
	}
	if err := json.Unmarshal([]byte(current.Contents[0].Text), &currentView); err != nil || currentView.ID == "" {
		t.Fatalf("current-session resource was not scoped: %s err=%v", current.Contents[0].Text, err)
	}
	if _, err := cs.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://stats"}); err == nil {
		t.Fatal("bound connection read unscoped global statistics")
	}
	args := map[string]any{"title": "authorized synthetic memory", "content": "the host-bound writer may save this", "type": "pattern", "importance": 5, "event_key": "host-event-save-1"}
	allowed, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: args})
	if err != nil || allowed.IsError {
		t.Fatalf("authorized save result=%+v err=%v", allowed, err)
	}
	firstText := allowed.Content[0].(*mcpsdk.TextContent).Text
	replayed, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: args})
	if err != nil || replayed.IsError {
		t.Fatalf("event replay result=%+v err=%v", replayed, err)
	}
	var firstBody, replayBody map[string]any
	if err := json.Unmarshal([]byte(firstText), &firstBody); err != nil {
		t.Fatalf("decode first save: %v (%s)", err, firstText)
	}
	if err := json.Unmarshal([]byte(replayed.Content[0].(*mcpsdk.TextContent).Text), &replayBody); err != nil {
		t.Fatalf("decode replay save: %v", err)
	}
	if replayBody["id"] != firstBody["id"] || replayBody["deduped"] != firstBody["deduped"] || firstBody["replayed"] != false || replayBody["replayed"] != true {
		t.Fatalf("replay result changed identity/dedupe or missed replayed\nfirst: %s\nreplay: %v", firstText, replayBody)
	}
	assertCounts := func(wantObservations, wantReceipts int) {
		t.Helper()
		var observations, receipts int
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&observations); err != nil {
			t.Fatal(err)
		}
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts WHERE domain='observation.save'`).Scan(&receipts); err != nil {
			t.Fatal(err)
		}
		if observations != wantObservations || receipts != wantReceipts {
			t.Fatalf("observations=%d receipts=%d; want %d/%d", observations, receipts, wantObservations, wantReceipts)
		}
	}
	assertCounts(1, 1)
	conflictArgs := map[string]any{"title": "authorized synthetic memory", "content": "different payload", "type": "pattern", "importance": 5, "event_key": "host-event-save-1"}
	conflict, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: conflictArgs})
	if err != nil || !conflict.IsError {
		t.Fatalf("changed payload for same event key was not rejected: result=%+v err=%v", conflict, err)
	}
	assertCounts(1, 1)
	if _, err := db.SQL().ExecContext(ctx, `CREATE TRIGGER synthetic_fail_observation BEFORE INSERT ON observations WHEN NEW.title='synthetic forced rollback' BEGIN SELECT RAISE(ABORT,'synthetic write failure'); END`); err != nil {
		t.Fatal(err)
	}
	rollbackArgs := map[string]any{"title": "synthetic forced rollback", "content": "rollback target", "type": "pattern", "importance": 5, "event_key": "host-event-rollback-1"}
	failed, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: rollbackArgs})
	if err != nil || !failed.IsError {
		t.Fatalf("forced save failure result=%+v err=%v", failed, err)
	}
	var rollbackReceipts, rollbackRows int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts WHERE event_key='host-event-rollback-1'`).Scan(&rollbackReceipts); err != nil {
		t.Fatal(err)
	}
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE title='synthetic forced rollback'`).Scan(&rollbackRows); err != nil {
		t.Fatal(err)
	}
	if rollbackReceipts != 0 || rollbackRows != 0 {
		t.Fatalf("failed save left receipt/observation: %d/%d", rollbackReceipts, rollbackRows)
	}
	if _, err := db.SQL().ExecContext(ctx, `DROP TRIGGER synthetic_fail_observation`); err != nil {
		t.Fatal(err)
	}
	retried, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: rollbackArgs})
	if err != nil || retried.IsError {
		t.Fatalf("retry after rollback result=%+v err=%v", retried, err)
	}
	assertCounts(2, 2)
	args["agent_id"] = "delegate"
	denied, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: args})
	if err != nil {
		t.Fatal(err)
	}
	if !denied.IsError {
		t.Fatalf("delegate identity unexpectedly wrote: %+v", denied)
	}
	args["agent_id"] = "default"
	args["project"] = "other-project"
	deniedProject, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: args})
	if err != nil || !deniedProject.IsError {
		t.Fatalf("cross-project identity unexpectedly wrote: result=%+v err=%v", deniedProject, err)
	}
	foreign, err := sessions.Open(ctx, session.OpenInput{AgentID: "other", Project: project, Goal: "synthetic foreign session"})
	if err != nil {
		t.Fatal(err)
	}
	closed, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_end", Arguments: map[string]any{"session_id": foreign.ID, "host_session_id": "forged-host-session", "summary": "forged close"}})
	if err != nil || !closed.IsError {
		t.Fatalf("cross-session close was not rejected: result=%+v err=%v", closed, err)
	}
	stillOpen, err := sessions.Get(ctx, foreign.ID)
	if err != nil || stillOpen.EndedAt != nil {
		t.Fatalf("foreign session changed after denied close: %+v err=%v", stillOpen, err)
	}
	ended, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_end", Arguments: map[string]any{"session_id": taskA.SessionID, "summary": "synthetic task A complete"}})
	if err != nil || ended.IsError {
		t.Fatalf("own session end result=%+v err=%v", ended, err)
	}
	spoofedStart, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"agent_id": "other", "project": "other-project", "goal": "synthetic task B forged"}})
	if err == nil && !spoofedStart.IsError {
		t.Fatalf("task B forged scope unexpectedly reused task A host binding: result=%+v err=%v", spoofedStart, err)
	}
	taskBOnSameConnection, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"goal": "synthetic task B"}})
	if err == nil && !taskBOnSameConnection.IsError {
		t.Fatalf("retired managed connection was reused for task B: %+v", taskBOnSameConnection)
	}
	leftB, rightB := mcpsdk.NewInMemoryTransports()
	serverB, err := srv.SDK().Connect(ctx, leftB, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer serverB.Close()
	clientB, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "stock-serve-task-b", Version: "1"}, nil).Connect(ctx, rightB, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer clientB.Close()
	taskBResult, err := clientB.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"goal": "synthetic task B"}})
	if err != nil || taskBResult.IsError {
		t.Fatalf("task B independent connection binding result=%+v err=%v", taskBResult, err)
	}
	var taskB struct {
		SessionID string `json:"session_id"`
	}
	if len(taskBResult.Content) == 0 || json.Unmarshal([]byte(taskBResult.Content[0].(*mcpsdk.TextContent).Text), &taskB) != nil || taskB.SessionID == "" || taskB.SessionID == taskA.SessionID {
		t.Fatalf("task B reused task A session: A=%s B=%+v", taskA.SessionID, taskB)
	}
	if _, found, err := access.LoadEffective(ctx, db.Access(), taskB.SessionID, "other", "other-project"); err == nil || found {
		t.Fatalf("task B forged scope resolved effective policy: found=%v err=%v", found, err)
	}
}

type toggledAccessRepo struct {
	repo       access.Repository
	failPolicy atomic.Bool
	failSave   atomic.Bool
}

func (r *toggledAccessRepo) Policy(ctx context.Context, sessionID string) (access.Policy, error) {
	if r.failPolicy.Load() {
		return access.Policy{}, errors.New("synthetic policy storage failure")
	}
	return r.repo.Policy(ctx, sessionID)
}
func (r *toggledAccessRepo) SavePolicy(ctx context.Context, policy access.Policy) error {
	if r.failSave.Load() {
		return errors.New("synthetic policy save failure")
	}
	return r.repo.SavePolicy(ctx, policy)
}
func (r *toggledAccessRepo) RevokePolicy(ctx context.Context, sessionID string) error {
	revoker, ok := r.repo.(access.Revoker)
	if !ok {
		return errors.New("synthetic repository is not a revoker")
	}
	return revoker.RevokePolicy(ctx, sessionID)
}

func newStockAccessMCPServer(db *storage.DB, ctx context.Context, project, hostInstance string, repo access.Repository) *mcp.Server {
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	if repo == nil {
		repo = db.Access()
	}
	return mcp.NewServer(mcp.Config{Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw, Access: repo, HostPolicy: localHostPolicy(ctx, project, hostInstance, config.Default().Access), DefaultProject: project, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
}

func dialStockMCP(t *testing.T, ctx context.Context, srv *mcp.Server) (*mcpsdk.ClientSession, *mcpsdk.ServerSession) {
	t.Helper()
	left, right := mcpsdk.NewInMemoryTransports()
	ss, err := srv.SDK().Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "stock-access-test", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	return cs, ss
}

func startStockSession(t *testing.T, ctx context.Context, cs *mcpsdk.ClientSession) string {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"goal": "synthetic managed task"}})
	if err != nil || res.IsError {
		t.Fatalf("session start result=%+v err=%v", res, err)
	}
	var body struct {
		SessionID string `json:"session_id"`
	}
	if len(res.Content) == 0 || json.Unmarshal([]byte(res.Content[0].(*mcpsdk.TextContent).Text), &body) != nil || body.SessionID == "" {
		t.Fatalf("session receipt=%+v", res)
	}
	return body.SessionID
}

func callStockTool(t *testing.T, ctx context.Context, cs *mcpsdk.ClientSession, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	if len(res.Content) == 0 {
		return "", res.IsError
	}
	return res.Content[0].(*mcpsdk.TextContent).Text, res.IsError
}

func TestMCPEventKeyIdempotentAcrossConnectionsAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "events-restart.db")
	db, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	project := "checkout"
	srv := newStockAccessMCPServer(db, ctx, project, "host-instance", nil)
	clientA, serverA := dialStockMCP(t, ctx, srv)
	defer clientA.Close()
	defer serverA.Close()
	sessionA := startStockSession(t, ctx, clientA)
	args := map[string]any{"title": "shared source event", "content": "same payload must replay once", "type": "pattern", "importance": 5, "event_key": "cross-connection-1"}
	first, failed := callStockTool(t, ctx, clientA, "mnemos_save", args)
	if failed {
		t.Fatalf("first save failed: %s", first)
	}
	clientB, serverB := dialStockMCP(t, ctx, srv)
	defer clientB.Close()
	defer serverB.Close()
	sessionB := startStockSession(t, ctx, clientB)
	if sessionB == sessionA {
		t.Fatalf("new connection reused session %s", sessionB)
	}
	replayed, failed := callStockTool(t, ctx, clientB, "mnemos_save", args)
	if failed {
		t.Fatalf("cross-connection replay failed: %s", replayed)
	}
	var firstBody, replayBody map[string]any
	if err := json.Unmarshal([]byte(first), &firstBody); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(replayed), &replayBody); err != nil {
		t.Fatal(err)
	}
	if replayBody["id"] != firstBody["id"] || replayBody["deduped"] != firstBody["deduped"] || firstBody["replayed"] != false || replayBody["replayed"] != true {
		t.Fatalf("cross-connection replay changed identity/dedupe or missed replayed\nfirst: %s\nreplay: %s", first, replayed)
	}
	var observations, receipts int
	assertCounts := func(wantObs, wantReceipts int) {
		t.Helper()
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&observations); err != nil {
			t.Fatal(err)
		}
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM scoped_event_receipts`).Scan(&receipts); err != nil {
			t.Fatal(err)
		}
		if observations != wantObs || receipts != wantReceipts {
			t.Fatalf("observations=%d receipts=%d want %d/%d", observations, receipts, wantObs, wantReceipts)
		}
	}
	assertCounts(1, 1)

	clientC, serverC := dialStockMCP(t, ctx, srv)
	defer clientC.Close()
	defer serverC.Close()
	clientD, serverD := dialStockMCP(t, ctx, srv)
	defer clientD.Close()
	defer serverD.Close()
	startStockSession(t, ctx, clientC)
	startStockSession(t, ctx, clientD)
	concurrent := map[string]any{"title": "concurrent source event", "content": "one event under concurrent retries", "type": "pattern", "importance": 5, "event_key": "concurrent-1"}
	var wg sync.WaitGroup
	results := make(chan string, 2)
	failures := make(chan bool, 2)
	for i, client := range []*mcpsdk.ClientSession{clientC, clientD} {
		wg.Add(1)
		go func(n int, cs *mcpsdk.ClientSession) {
			defer wg.Done()
			text, isErr := callStockTool(t, ctx, cs, "mnemos_save", concurrent)
			results <- text
			failures <- isErr
		}(i, client)
	}
	wg.Wait()
	close(results)
	close(failures)
	var texts []string
	for text := range results {
		texts = append(texts, text)
	}
	for isErr := range failures {
		if isErr {
			t.Fatalf("concurrent event save failed: %v", texts)
		}
	}
	if len(texts) != 2 {
		t.Fatalf("concurrent event results=%d want 2", len(texts))
	}
	var bodies []map[string]any
	for _, text := range texts {
		var body map[string]any
		if err := json.Unmarshal([]byte(text), &body); err != nil {
			t.Fatalf("decode concurrent replay: %v (%s)", err, text)
		}
		bodies = append(bodies, body)
	}
	if bodies[0]["id"] != bodies[1]["id"] || bodies[0]["deduped"] != bodies[1]["deduped"] || bodies[0]["replayed"] == bodies[1]["replayed"] {
		t.Fatalf("concurrent event replays differ: %v", bodies)
	}
	firstCount, replayCount := 0, 0
	for _, body := range bodies {
		switch body["replayed"] {
		case false:
			firstCount++
		case true:
			replayCount++
		}
	}
	if firstCount != 1 || replayCount != 1 {
		t.Fatalf("concurrent replay flags first=%d replay=%d want 1/1", firstCount, replayCount)
	}
	assertCounts(2, 2)
	var concurrentRows int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE title='concurrent source event'`).Scan(&concurrentRows); err != nil || concurrentRows != 1 {
		t.Fatalf("concurrent rows=%d err=%v", concurrentRows, err)
	}

	_ = clientA.Close()
	_ = clientB.Close()
	_ = clientC.Close()
	_ = clientD.Close()
	_ = serverA.Close()
	_ = serverB.Close()
	_ = serverC.Close()
	_ = serverD.Close()
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := newStockAccessMCPServer(db, ctx, project, "host-instance", nil)
	clientE, serverE := dialStockMCP(t, ctx, restarted)
	defer clientE.Close()
	defer serverE.Close()
	startStockSession(t, ctx, clientE)
	afterRestart, failed := callStockTool(t, ctx, clientE, "mnemos_save", args)
	if failed {
		t.Fatalf("restart replay failed: %s", afterRestart)
	}
	var restartBody map[string]any
	if err := json.Unmarshal([]byte(afterRestart), &restartBody); err != nil {
		t.Fatal(err)
	}
	if restartBody["id"] != firstBody["id"] || restartBody["deduped"] != firstBody["deduped"] || restartBody["replayed"] != true {
		t.Fatalf("restart replay changed identity/dedupe or missed replayed\nfirst: %s\nrestart: %s", first, afterRestart)
	}
	assertCounts(2, 2)
}

func TestManagedMCPRevocationAndStorageFailureFailClosed(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "mcp-denial.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repo := &toggledAccessRepo{repo: db.Access()}
	project := "checkout"
	srv := newStockAccessMCPServer(db, ctx, project, "host-instance", repo)
	client, ss := dialStockMCP(t, ctx, srv)
	defer client.Close()
	defer ss.Close()
	session := startStockSession(t, ctx, client)
	args := map[string]any{"title": "authorized write", "content": "one row", "type": "pattern", "importance": 5}
	if text, failed := callStockTool(t, ctx, client, "mnemos_save", args); failed {
		t.Fatalf("authorized save failed: %s", text)
	}
	repo.failPolicy.Store(true)
	if text, failed := callStockTool(t, ctx, client, "mnemos_save", map[string]any{"title": "storage failure", "content": "must not save", "type": "pattern", "importance": 5}); !failed {
		t.Fatalf("storage failure save succeeded: %s", text)
	}
	if _, err := client.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("storage failure resource read succeeded")
	}
	repo.failPolicy.Store(false)
	if err := db.Access().(access.Revoker).RevokePolicy(ctx, session); err != nil {
		t.Fatal(err)
	}
	if text, failed := callStockTool(t, ctx, client, "mnemos_save", map[string]any{"title": "revoked write", "content": "must not save", "type": "pattern", "importance": 5}); !failed {
		t.Fatalf("revoked save succeeded: %s", text)
	}
	if _, err := client.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("revoked resource read succeeded")
	}
	var rows int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("denied saves persisted rows=%d err=%v", rows, err)
	}
}

func TestStockHTTPTrustedHostEntry(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stock-http.db")
	db, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Default()
	cfg.Storage.Path = path
	cfg.Access.Managed = true
	cfg.Access.WriterID = "writer"
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	sess := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	flow := continuityflow.New(continuityflow.Config{Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sess, Composer: pw})
	policy := access.Policy{Identity: access.Identity{HostID: "host", SubjectID: "writer", ProjectID: "project", WorkspaceID: "workspace", HostInstance: "instance", SessionID: "http-session"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true, Inject: true, Capture: true, Touch: true}
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('http-session','writer','project','synthetic')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Access().SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	hostSession := func(*http.Request) (access.Identity, bool, error) { return policy.Identity, true, nil }
	handler := buildAPIServer(cfg, db, mem, sess, skl, pw, flow, hostSession, logger).Handler()
	post := func(h http.Handler, body string) int {
		r := httptest.NewRequest(http.MethodPost, "/v1/observations", bytes.NewReader([]byte(body)))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if code := post(handler, `{"Title":"stock http bound","Content":"bound content","Type":"pattern"}`); code != http.StatusCreated {
		t.Fatalf("stock http bound save status=%d", code)
	}
	if code := post(handler, `{"Title":"forged","Content":"forged","Type":"pattern","Project":"other"}`); code < 400 {
		t.Fatalf("stock http forged project status=%d", code)
	}
	if err := db.Access().(access.Revoker).RevokePolicy(ctx, "http-session"); err != nil {
		t.Fatal(err)
	}
	if code := post(handler, `{"Title":"revoked","Content":"revoked","Type":"pattern"}`); code != http.StatusForbidden {
		t.Fatalf("stock http revoked status=%d", code)
	}
	noResolver := buildAPIServer(cfg, db, mem, sess, skl, pw, flow, nil, logger).Handler()
	if code := post(noResolver, `{"Title":"missing resolver","Content":"deny","Type":"pattern"}`); code != http.StatusUnauthorized {
		t.Fatalf("stock http missing resolver status=%d", code)
	}
	legacyCfg := config.Default()
	legacyCfg.Storage.Path = path
	legacy := buildAPIServer(legacyCfg, db, mem, sess, skl, pw, flow, nil, logger).Handler()
	if code := post(legacy, `{"Title":"legacy client","Content":"independent","Type":"pattern"}`); code != http.StatusCreated {
		t.Fatalf("stock http legacy independent status=%d", code)
	}
}

func TestManagedMCPContinuityStartPositiveAndRootChecks(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	otherRoot := t.TempDir()
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "managed-continuity.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mem := memory.NewService(memory.Config{Store: db.Observations()})
	if _, err := mem.Save(ctx, memory.SaveInput{AgentID: "publisher", Project: "checkout", Title: "in scope continuity rule", Content: "in scope rule detail", Type: memory.TypeCorrection, Importance: 8}); err != nil {
		t.Fatal(err)
	}
	if _, err := mem.Save(ctx, memory.SaveInput{AgentID: "publisher", Project: "other-project", Title: "foreign continuity secret", Content: "foreign secret detail", Type: memory.TypeCorrection, Importance: 8}); err != nil {
		t.Fatal(err)
	}
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	hostPolicy := func(_ context.Context, sessionID string) (access.Policy, bool, error) {
		return access.Policy{Identity: access.Identity{HostID: "host", SubjectID: "publisher", ProjectID: "checkout", WorkspaceID: workspace.Key, HostInstance: "instance", SessionID: sessionID}, Mode: access.ReadWrite, WriterID: "publisher", Recall: true, Inject: true, Capture: true, Touch: true}, true, nil
	}
	flow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
		BindSession: func(bindCtx context.Context, binding continuityflow.SessionBinding) (context.Context, error) {
			return bindProvidedHostPolicy(bindCtx, db.Access(), hostPolicy, binding)
		},
	})
	srv := mcp.NewServer(mcp.Config{Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw, Flow: flow, Access: db.Access(), HostPolicy: hostPolicy, DefaultProject: "checkout", Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	client, ss := dialStockMCP(t, ctx, srv)
	defer client.Close()
	defer ss.Close()
	startArgs := func(key, cwd, agent, project string) map[string]any {
		return map[string]any{"goal": "managed continuity task", "agent_id": agent, "project": project, "continuity": map[string]any{
			"protocol_version": 1, "start_key": key, "harness_kind": "pi", "cwd": cwd, "workspace_root": cwd, "agent_id": agent, "project": project,
		}}
	}
	res, err := client.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: startArgs("start-ok", root, "publisher", "checkout")})
	if err != nil || res.IsError || len(res.Content) == 0 {
		t.Fatalf("managed continuity start result=%+v err=%v", res, err)
	}
	raw := res.Content[0].(*mcpsdk.TextContent).Text
	var opened struct {
		SessionID string `json:"session_id"`
		Prewarm   string `json:"prewarm"`
	}
	if err := json.Unmarshal([]byte(raw), &opened); err != nil || opened.SessionID == "" {
		t.Fatalf("managed continuity response=%s err=%v", raw, err)
	}
	if strings.Contains(opened.Prewarm, "foreign continuity secret") {
		t.Fatalf("managed continuity prewarm leaked another project: %s", opened.Prewarm)
	}
	effective, found, err := access.LoadEffective(ctx, db.Access(), opened.SessionID, "publisher", "checkout")
	if err != nil || !found || effective.Identity.WorkspaceID != workspace.Key || !effective.Write {
		t.Fatalf("managed continuity policy effective=%+v found=%v err=%v", effective, found, err)
	}
	for i, args := range []map[string]any{
		startArgs("start-wrong-root", otherRoot, "publisher", "checkout"),
		startArgs("start-wrong-agent", root, "other-agent", "checkout"),
		startArgs("start-wrong-project", root, "publisher", "other-project"),
	} {
		badClient, badServer := dialStockMCP(t, ctx, srv)
		badRes, badErr := badClient.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: args})
		if badErr == nil && !badRes.IsError {
			t.Fatalf("invalid continuity binding case %d accepted: %+v", i, badRes)
		}
		_ = badClient.Close()
		_ = badServer.Close()
	}
	var policyCount int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM session_access_policies`).Scan(&policyCount); err != nil || policyCount != 1 {
		t.Fatalf("invalid continuity bindings persisted policies=%d err=%v", policyCount, err)
	}
}

func TestManagedMCPWithoutTrustedHostBindingFailsClosed(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "unbound-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv := mcp.NewServer(mcp.Config{Memory: memory.NewService(memory.Config{Store: db.Observations()}), Sessions: session.NewService(session.Config{Store: db.Sessions()}), Skills: skills.NewService(skills.Config{Store: db.Skills()}), Access: db.Access(), DefaultProject: "synthetic"})
	left, right := mcpsdk.NewInMemoryTransports()
	ss, err := srv.SDK().Connect(ctx, left, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "untrusted-test", Version: "1"}, nil).Connect(ctx, right, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	result, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"agent_id": "default", "project": "synthetic"}})
	if err == nil && !result.IsError {
		t.Fatalf("missing trusted host callback authorized start: %+v", result)
	}
}
