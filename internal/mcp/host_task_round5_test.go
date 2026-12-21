package mcp_test

import (
	"context"
	"strings"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
)

func round5TaskIDs(host *round4TaskHost) []string {
	host.mu.Lock()
	defer host.mu.Unlock()
	return append([]string(nil), host.order...)
}

func round5AssertSingleTaskID(t *testing.T, host *round4TaskHost, want string, step string) {
	t.Helper()
	ids := round5TaskIDs(host)
	if len(ids) != 1 || ids[0] != want {
		t.Fatalf("%s: HostTask task ids=%v want single transport id %q", step, ids, want)
	}
	if got := host.lastTask(); got != want {
		t.Fatalf("%s: HostTask last task=%q want %q", step, got, want)
	}
}

func round5AssertSecondTaskID(t *testing.T, host *round4TaskHost, first, second string, step string) {
	t.Helper()
	ids := round5TaskIDs(host)
	if len(ids) != 2 || ids[0] != first || ids[1] != second {
		t.Fatalf("%s: HostTask task ids=%v want [%q %q]", step, ids, first, second)
	}
	if got := host.lastTask(); got != second {
		t.Fatalf("%s: HostTask last task=%q want %q", step, got, second)
	}
}

func round5ParseSessionID(t *testing.T, text string) string {
	t.Helper()
	var out struct {
		SessionID string `json:"session_id"`
	}
	if err := jsonUnmarshal(text, &out); err != nil || out.SessionID == "" {
		t.Fatalf("session receipt=%s err=%v", text, err)
	}
	return out.SessionID
}

func TestMCPFixedHTTPHostTaskKeepsTransportTaskAcrossPersonalSessionLifecycle(t *testing.T) {
	db, backend := openReliabilityDB(t)
	t.Logf("backend=%s", backend)
	ctx := context.Background()
	host := newRound4TaskHost(
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectExplicitNone}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectExplicitNone}},
	)
	ts := round4HTTPTaskEnv(t, db, host, []string{httpAgentA})
	count := func(table string) int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	clientA := round4ConnectHTTP(t, ts.URL, httpAgentA)
	start, text := round4Call(t, clientA, "mnemos_session_start", map[string]any{
		"scope": "personal", "goal": "round5 personal task",
	})
	if start.IsError {
		t.Fatalf("personal session start denied: %s", text)
	}
	personalSession := round5ParseSessionID(t, text)
	ids := round5TaskIDs(host)
	if len(ids) != 1 || ids[0] == "" {
		t.Fatalf("session_start HostTask task ids=%v", ids)
	}
	transportTask := ids[0]
	round5AssertSingleTaskID(t, host, transportTask, "after personal session_start")

	// Consecutive personal writes/reads after session_start must keep the
	// original transport task id and bind the startup session server-side.
	save1, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "round5 personal one", "content": "round5 personal body one", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round5-p1",
	})
	if save1.IsError {
		t.Fatalf("personal write after session_start denied: %s", text)
	}
	var saved1 struct {
		ID string `json:"id"`
	}
	if err := jsonUnmarshal(text, &saved1); err != nil || saved1.ID == "" {
		t.Fatalf("personal save receipt=%s err=%v", text, err)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal write 1")
	save2, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "round5 personal two", "content": "round5 personal body two", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round5-p2",
	})
	if save2.IsError {
		t.Fatalf("personal write 2 after session_start denied: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal write 2")
	search, text := round4Call(t, clientA, "mnemos_search", map[string]any{
		"query": "round5 personal one", "scope": "personal", "limit": 5,
	})
	if search.IsError || !strings.Contains(text, saved1.ID) {
		t.Fatalf("personal search after session_start wrong: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal search")
	get, text := round4Call(t, clientA, "mnemos_get_many", map[string]any{
		"ids": []string{saved1.ID}, "scope": "personal", "project": "",
	})
	if get.IsError || !strings.Contains(text, saved1.ID) {
		t.Fatalf("personal get after session_start wrong: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal get")

	resource, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"})
	if err != nil || len(resource.Contents) == 0 {
		t.Fatalf("personal resource read after session_start failed: %+v err=%v", resource, err)
	}
	_ = personalSession
	round5AssertSingleTaskID(t, host, transportTask, "after personal resource read")

	end, text := round4Call(t, clientA, "mnemos_session_end", map[string]any{
		"scope": "personal", "session_id": personalSession, "summary": "round5 personal done",
	})
	if end.IsError {
		t.Fatalf("personal session end denied: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal session end")
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err != nil {
		t.Fatalf("personal resource read after session end failed: %v", err)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal session end resource read")

	// Revoking the original task rejects further calls with no side effect.
	beforeRevoke := count("personal_observations")
	host.revoke(transportTask)
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "round5 personal revoked", "content": "must not save", "type": "pattern",
		"scope": "personal", "event_key": "round5-p3",
	}) {
		t.Fatal("revoked personal task write succeeded")
	}
	if !round4Denied(clientA, "mnemos_search", map[string]any{
		"query": "round5 personal", "scope": "personal", "limit": 5,
	}) {
		t.Fatal("revoked personal task search succeeded")
	}
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("revoked personal task resource read succeeded")
	}
	round5AssertSingleTaskID(t, host, transportTask, "after personal revocation")
	if count("personal_observations") != beforeRevoke {
		t.Fatalf("revoked personal task denial had side effect: %d want %d", count("personal_observations"), beforeRevoke)
	}

	// A new connection gets a new transport task and does not inherit the old
	// (revoked) task.
	clientB := round4ConnectHTTP(t, ts.URL, httpAgentA)
	startB, text := round4Call(t, clientB, "mnemos_session_start", map[string]any{
		"scope": "personal", "goal": "round5 personal task B",
	})
	if startB.IsError {
		t.Fatalf("personal session B start denied: %s", text)
	}
	ids = round5TaskIDs(host)
	if len(ids) != 2 || ids[1] == transportTask || ids[1] == "" {
		t.Fatalf("new connection inherited task id: %v", ids)
	}
	transportTaskB := ids[1]
	if got := host.lastTask(); got != transportTaskB {
		t.Fatalf("new personal connection B task=%q want %q", got, transportTaskB)
	}
	round5AssertSecondTaskID(t, host, transportTask, transportTaskB, "new personal connection B session_start")
	saveB, text := round4Call(t, clientB, "mnemos_save", map[string]any{
		"title": "round5 personal B", "content": "round5 personal B body", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round5-p4",
	})
	if saveB.IsError {
		t.Fatalf("new connection personal write denied: %s", text)
	}
	round5AssertSecondTaskID(t, host, transportTask, transportTaskB, "new personal connection B write")
	if count("personal_observations") != beforeRevoke+1 {
		t.Fatalf("new connection B write count=%d want %d", count("personal_observations"), beforeRevoke+1)
	}
}

func TestMCPFixedHTTPHostTaskKeepsTransportTaskAcrossProjectSessionLifecycle(t *testing.T) {
	db, backend := openReliabilityDB(t)
	t.Logf("backend=%s", backend)
	ctx := context.Background()
	host := newRound4TaskHost(
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
	)
	ts := round4HTTPTaskEnv(t, db, host, []string{httpAgentA})
	count := func(table string) int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	clientA := round4ConnectHTTP(t, ts.URL, httpAgentA)
	start, text := round4Call(t, clientA, "mnemos_session_start", map[string]any{
		"scope": "project", "project": "proj-a", "goal": "round5 project task",
	})
	if start.IsError {
		t.Fatalf("project session start denied: %s", text)
	}
	projectSession := round5ParseSessionID(t, text)
	ids := round5TaskIDs(host)
	if len(ids) != 1 || ids[0] == "" {
		t.Fatalf("project session_start HostTask task ids=%v", ids)
	}
	transportTask := ids[0]
	round5AssertSingleTaskID(t, host, transportTask, "after project session_start")

	save1, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "round5 project one", "content": "round5 project body one", "type": "decision",
		"scope": "project", "project": "proj-a", "source_kind": "user", "trust_tier": "curated",
		"event_key": "round5-j1",
	})
	if save1.IsError {
		t.Fatalf("project write after session_start denied: %s", text)
	}
	var saved1 struct {
		ID string `json:"id"`
	}
	if err := jsonUnmarshal(text, &saved1); err != nil || saved1.ID == "" {
		t.Fatalf("project save receipt=%s err=%v", text, err)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project write 1")
	save2, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "round5 project two", "content": "round5 project body two", "type": "decision",
		"scope": "project", "project": "proj-a", "source_kind": "user", "trust_tier": "curated",
		"event_key": "round5-j2",
	})
	if save2.IsError {
		t.Fatalf("project write 2 after session_start denied: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project write 2")
	search, text := round4Call(t, clientA, "mnemos_search", map[string]any{
		"query": "round5 project one", "scope": "project", "project": "proj-a", "limit": 5,
	})
	if search.IsError || !strings.Contains(text, saved1.ID) {
		t.Fatalf("project search after session_start wrong: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project search")
	get, text := round4Call(t, clientA, "mnemos_get_many", map[string]any{
		"ids": []string{saved1.ID}, "scope": "project", "project": "proj-a",
	})
	if get.IsError || !strings.Contains(text, saved1.ID) {
		t.Fatalf("project get after session_start wrong: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project get")

	resource, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"})
	if err != nil {
		t.Fatalf("project resource read after session_start failed: %v", err)
	}
	if len(resource.Contents) == 0 || !strings.Contains(resource.Contents[0].Text, projectSession) {
		t.Fatalf("project resource read did not resolve startup session: %+v", resource)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project resource read")

	// Cross-project writes on this task are rejected without side effects.
	cross, _ := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "round5 project cross", "content": "must not save", "type": "decision",
		"scope": "project", "project": "proj-b", "source_kind": "user", "trust_tier": "curated",
		"event_key": "round5-jcross",
	})
	if !cross.IsError {
		t.Fatal("project task wrote another project")
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project cross-project denial")

	end, text := round4Call(t, clientA, "mnemos_session_end", map[string]any{
		"scope": "project", "project": "proj-a", "session_id": projectSession, "summary": "round5 project done",
	})
	if end.IsError {
		t.Fatalf("project session end denied: %s", text)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project session end")
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err != nil {
		t.Fatalf("project resource read after session end failed: %v", err)
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project session end resource read")

	beforeRevoke := count("observations")
	host.revoke(transportTask)
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "round5 project revoked", "content": "must not save", "type": "decision",
		"scope": "project", "project": "proj-a", "event_key": "round5-j3",
	}) {
		t.Fatal("revoked project task write succeeded")
	}
	if !round4Denied(clientA, "mnemos_search", map[string]any{
		"query": "round5 project", "scope": "project", "project": "proj-a", "limit": 5,
	}) {
		t.Fatal("revoked project task search succeeded")
	}
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("revoked project task resource read succeeded")
	}
	round5AssertSingleTaskID(t, host, transportTask, "after project revocation")
	if count("observations") != beforeRevoke {
		t.Fatalf("revoked project task denial had side effect: %d want %d", count("observations"), beforeRevoke)
	}

	clientB := round4ConnectHTTP(t, ts.URL, httpAgentA)
	startB, text := round4Call(t, clientB, "mnemos_session_start", map[string]any{
		"scope": "project", "project": "proj-a", "goal": "round5 project task B",
	})
	if startB.IsError {
		t.Fatalf("project session B start denied: %s", text)
	}
	ids = round5TaskIDs(host)
	if len(ids) != 2 || ids[1] == transportTask || ids[1] == "" {
		t.Fatalf("new project connection inherited task id: %v", ids)
	}
	transportTaskB := ids[1]
	round5AssertSecondTaskID(t, host, transportTask, transportTaskB, "new project connection B session_start")
	saveB, text := round4Call(t, clientB, "mnemos_save", map[string]any{
		"title": "round5 project B", "content": "round5 project B body", "type": "decision",
		"scope": "project", "project": "proj-a", "source_kind": "user", "trust_tier": "curated",
		"event_key": "round5-j4",
	})
	if saveB.IsError {
		t.Fatalf("new project connection write denied: %s", text)
	}
	round5AssertSecondTaskID(t, host, transportTask, transportTaskB, "new project connection B write")
	if count("observations") != beforeRevoke+1 {
		t.Fatalf("new project connection B write count=%d want %d", count("observations"), beforeRevoke+1)
	}
}
