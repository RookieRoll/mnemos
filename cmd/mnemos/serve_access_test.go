package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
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
	if got := replayed.Content[0].(*mcpsdk.TextContent).Text; got != firstText {
		t.Fatalf("replay result differs from original\nfirst: %s\nreplay: %s", firstText, got)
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
