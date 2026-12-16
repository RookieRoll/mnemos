package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestLocalHostPolicyBindsServerScopeAndFailsClosed(t *testing.T) {
	policy, enabled, err := localHostPolicy(context.Background(), "mnemos", "host-instance")(context.Background(), "session-id")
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
	_, enabled, err = localHostPolicy(context.Background(), "", "host-instance")(context.Background(), "session-id")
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
	srv := mcp.NewServer(mcp.Config{Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw, Access: db.Access(), HostPolicy: localHostPolicy(ctx, project, "host-instance"), DefaultProject: project, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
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
	if _, err := cs.CallTool(ctx, &mcpsdk.CallToolParams{Name: "mnemos_session_start", Arguments: map[string]any{"goal": "synthetic scoped write"}}); err != nil {
		t.Fatal(err)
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
}
