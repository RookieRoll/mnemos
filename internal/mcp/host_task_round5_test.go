package mcp_test

import (
	"context"
	"encoding/json"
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

type round5SessionView struct {
	ID        string `json:"ID"`
	AgentID   string `json:"AgentID"`
	Project   string `json:"Project"`
	Goal      string `json:"Goal"`
	Status    string `json:"Status"`
	StartedAt string `json:"StartedAt"`
	EndedAt   any    `json:"EndedAt"`
}

func round5AssertTaskOrder(t *testing.T, host *round4TaskHost, want ...string) {
	t.Helper()
	got := round5TaskIDs(host)
	if len(got) != len(want) {
		t.Fatalf("HostTask task ids=%v want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("HostTask task ids=%v want %v", got, want)
		}
	}
}

func round5ReadCurrentText(t *testing.T, client *mcpsdk.ClientSession) string {
	t.Helper()
	res, err := client.ReadResource(context.Background(), &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"})
	if err != nil {
		t.Fatalf("read current session resource failed: %v", err)
	}
	if len(res.Contents) == 0 {
		t.Fatalf("current session resource had no contents: %+v", res)
	}
	return res.Contents[0].Text
}

func round5AssertNullSession(t *testing.T, text, step string) {
	t.Helper()
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatalf("%s: decode current session %q: %v", step, text, err)
	}
	v, ok := raw["session"]
	if len(raw) != 1 || !ok || strings.TrimSpace(string(v)) != "null" {
		t.Fatalf("%s: current session=%s want exact null session", step, text)
	}
}

func round5AssertActiveSession(t *testing.T, text, sessionID, agentID, project, goal, step string) {
	t.Helper()
	var view round5SessionView
	if err := json.Unmarshal([]byte(text), &view); err != nil {
		t.Fatalf("%s: decode current session %q: %v", step, text, err)
	}
	if view.ID != sessionID || view.AgentID != agentID || view.Project != project || view.Goal != goal || view.Status != "ok" || view.StartedAt == "" || view.EndedAt != nil {
		t.Fatalf("%s: current session=%s want id=%q agent_id=%q project=%q goal=%q status=ok started_at set ended_at null",
			step, text, sessionID, agentID, project, goal)
	}
}

func round5AssertClientTask(t *testing.T, client *mcpsdk.ClientSession, taskID string) {
	t.Helper()
	if taskID == "" || client.ID() != taskID {
		t.Fatalf("transport session id=%q want HostTask task id %q", client.ID(), taskID)
	}
}

func TestMCPFixedHTTPHostTaskKeepsTransportTaskAcrossPersonalSessionLifecycle(t *testing.T) {
	db, backend := openReliabilityDB(t)
	t.Logf("backend=%s", backend)
	ctx := context.Background()
	host := newRound4TaskHost(
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectExplicitNone}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectExplicitNone}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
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
	// Before any session starts on this connection, current must stay null.
	round5AssertNullSession(t, round5ReadCurrentText(t, clientA), "personal before session_start")
	ids := round5TaskIDs(host)
	if len(ids) != 1 || ids[0] == "" {
		t.Fatalf("session_start HostTask task ids=%v", ids)
	}
	transportTask := ids[0]
	round5AssertClientTask(t, clientA, transportTask)
	round5AssertTaskOrder(t, host, transportTask)

	start, text := round4Call(t, clientA, "mnemos_session_start", map[string]any{
		"scope": "personal", "goal": "round5 personal task",
	})
	if start.IsError {
		t.Fatalf("personal session start denied: %s", text)
	}
	personalSession := round5ParseSessionID(t, text)
	if personalSession == transportTask {
		t.Fatal("personal business session id conflated with transport task id")
	}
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

	// Active current session must carry the startup id and session fields,
	// attributed to the fixed trusted subject and with no project.
	round5AssertActiveSession(t, round5ReadCurrentText(t, clientA),
		personalSession, httpAgentA, "", "round5 personal task", "active personal current")
	round5AssertSingleTaskID(t, host, transportTask, "after personal current resource read")

	// Another connection starts a newer personal session; a project connection
	// also opens a newer project session. Both must stay invisible to clientA.
	clientB := round4ConnectHTTP(t, ts.URL, httpAgentA)
	startB, text := round4Call(t, clientB, "mnemos_session_start", map[string]any{
		"scope": "personal", "goal": "round5 other personal task B",
	})
	if startB.IsError {
		t.Fatalf("other personal session B start denied: %s", text)
	}
	sessionB := round5ParseSessionID(t, text)
	ids = round5TaskIDs(host)
	if len(ids) != 2 || ids[1] == "" || ids[1] == transportTask {
		t.Fatalf("other personal connection task ids=%v", ids)
	}
	transportB := ids[1]
	round5AssertClientTask(t, clientB, transportB)
	round5AssertActiveSession(t, round5ReadCurrentText(t, clientB),
		sessionB, httpAgentA, "", "round5 other personal task B", "other personal current")
	round5AssertTaskOrder(t, host, transportTask, transportB)

	clientP := round4ConnectHTTP(t, ts.URL, httpAgentA)
	startP, text := round4Call(t, clientP, "mnemos_session_start", map[string]any{
		"scope": "project", "project": "proj-a", "goal": "round5 other project task P",
	})
	if startP.IsError {
		t.Fatalf("other project session P start denied: %s", text)
	}
	projectOther := round5ParseSessionID(t, text)
	ids = round5TaskIDs(host)
	if len(ids) != 3 || ids[2] == "" || ids[2] == transportTask || ids[2] == transportB {
		t.Fatalf("other project connection task ids=%v", ids)
	}
	transportP := ids[2]
	round5AssertClientTask(t, clientP, transportP)
	round5AssertActiveSession(t, round5ReadCurrentText(t, clientP),
		projectOther, httpAgentA, "proj-a", "round5 other project task P", "other project current")
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)

	round5AssertActiveSession(t, round5ReadCurrentText(t, clientA),
		personalSession, httpAgentA, "", "round5 personal task", "personal current isolated from newer connections")
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)

	// Ending clientA's session must return null even while the newer personal
	// and project sessions remain open (never fall back to another connection).
	end, text := round4Call(t, clientA, "mnemos_session_end", map[string]any{
		"scope": "personal", "session_id": personalSession, "summary": "round5 personal done",
	})
	if end.IsError {
		t.Fatalf("personal session end denied: %s", text)
	}
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)
	round5AssertNullSession(t, round5ReadCurrentText(t, clientA), "personal current after end with other sessions open")
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)

	endB, text := round4Call(t, clientB, "mnemos_session_end", map[string]any{
		"scope": "personal", "session_id": sessionB, "summary": "round5 other personal done",
	})
	if endB.IsError {
		t.Fatalf("other personal session end denied: %s", text)
	}
	round5AssertNullSession(t, round5ReadCurrentText(t, clientB), "other personal current after end")
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)
	endP, text := round4Call(t, clientP, "mnemos_session_end", map[string]any{
		"scope": "project", "project": "proj-a", "session_id": projectOther, "summary": "round5 other project done",
	})
	if endP.IsError {
		t.Fatalf("other project session end denied: %s", text)
	}
	round5AssertNullSession(t, round5ReadCurrentText(t, clientP), "other project current after end")
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)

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
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP)
	if count("personal_observations") != beforeRevoke {
		t.Fatalf("revoked personal task denial had side effect: %d want %d", count("personal_observations"), beforeRevoke)
	}

	// A new connection gets a new transport task, serves only its own session,
	// and does not inherit the old (revoked) task.
	clientC := round4ConnectHTTP(t, ts.URL, httpAgentA)
	startC, text := round4Call(t, clientC, "mnemos_session_start", map[string]any{
		"scope": "personal", "goal": "round5 personal task C",
	})
	if startC.IsError {
		t.Fatalf("personal session C start denied: %s", text)
	}
	sessionC := round5ParseSessionID(t, text)
	ids = round5TaskIDs(host)
	if len(ids) != 4 || ids[3] == "" || ids[3] == transportTask || ids[3] == transportB || ids[3] == transportP {
		t.Fatalf("new connection C inherited task id: %v", ids)
	}
	transportC := ids[3]
	round5AssertClientTask(t, clientC, transportC)
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP, transportC)
	round5AssertActiveSession(t, round5ReadCurrentText(t, clientC),
		sessionC, httpAgentA, "", "round5 personal task C", "new personal connection C current")
	saveC, text := round4Call(t, clientC, "mnemos_save", map[string]any{
		"title": "round5 personal C", "content": "round5 personal C body", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round5-p4",
	})
	if saveC.IsError {
		t.Fatalf("new connection personal write denied: %s", text)
	}
	round5AssertTaskOrder(t, host, transportTask, transportB, transportP, transportC)
	if count("personal_observations") != beforeRevoke+1 {
		t.Fatalf("new connection C write count=%d want %d", count("personal_observations"), beforeRevoke+1)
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

	round5AssertActiveSession(t, round5ReadCurrentText(t, clientA),
		projectSession, httpAgentA, "proj-a", "round5 project task", "active project current")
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
	round5AssertNullSession(t, round5ReadCurrentText(t, clientA), "project current after end")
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
