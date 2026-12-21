package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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

type round4TaskRecord struct {
	subject string
	task    access.TrustedTask
	err     error
	revoked bool
}

// round4TaskHost is a synthetic trusted host adapter. It resolves only by the
// server-derived (subject, taskID); request payload/headers never influence it.
type round4TaskHost struct {
	mu       sync.Mutex
	next     []round4TaskRecord
	byTask   map[string]*round4TaskRecord
	order    []string
	calls    int
	subjects []string
}

func newRound4TaskHost(records ...round4TaskRecord) *round4TaskHost {
	return &round4TaskHost{next: records, byTask: map[string]*round4TaskRecord{}}
}

func (h *round4TaskHost) Resolve(_ context.Context, subject, taskID string) (access.TrustedTask, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	h.subjects = append(h.subjects, subject)
	if taskID == "" {
		return access.TrustedTask{}, fmt.Errorf("missing task id: %w", access.ErrDenied)
	}
	if rec, ok := h.byTask[taskID]; ok {
		if rec.subject != subject || rec.revoked || rec.err != nil {
			return access.TrustedTask{}, access.ErrDenied
		}
		return rec.task, nil
	}
	if len(h.next) == 0 {
		return access.TrustedTask{}, access.ErrDenied
	}
	rec := h.next[0]
	h.next = h.next[1:]
	h.byTask[taskID] = &rec
	h.order = append(h.order, taskID)
	if rec.subject != "" && rec.subject != subject {
		return access.TrustedTask{}, access.ErrDenied
	}
	if rec.err != nil {
		return access.TrustedTask{}, rec.err
	}
	return rec.task, nil
}

func (h *round4TaskHost) revoke(taskID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if rec, ok := h.byTask[taskID]; ok {
		rec.revoked = true
	}
}
func (h *round4TaskHost) revokeAll() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, rec := range h.byTask {
		rec.revoked = true
	}
}
func (h *round4TaskHost) lastTask() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.order) == 0 {
		return ""
	}
	return h.order[len(h.order)-1]
}
func (h *round4TaskHost) callCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.calls
}
func (h *round4TaskHost) subjectLog() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.subjects...)
}

func round4HTTPTaskEnv(t *testing.T, db *storage.DB, host *round4TaskHost, allowed []string) *httptest.Server {
	t.Helper()
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	flow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
	})
	base := mcp.Config{
		Flow: flow, Name: "mnemos", Profile: "core", Version: "test-host-task",
		Memory: memory.NewService(memory.Config{Store: db.Observations()}), Sessions: sessions,
		Skills: skl, Touches: db.Touches(), Prewarm: pw,
		Cues:     memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
		HostTask: host.Resolve,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h, err := mcp.NewHTTPServer(mcp.HTTPConfig{
		Base: base, AllowedAgents: allowed, ListenAddr: mcp.DefaultMCPHTTPListenAddr,
		SessionTimeout: time.Minute, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		HealthCheck: func(ctx context.Context) error { return db.SQL().PingContext(ctx) },
		OpenBacklog: sessions.OpenBacklog,
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)
	return ts
}

func round4ConnectHTTP(t *testing.T, url, agent string) *mcpsdk.ClientSession {
	t.Helper()
	transport := &mcpsdk.StreamableClientTransport{Endpoint: url + "/mcp/" + agent, DisableStandaloneSSE: true}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "round4-host-task-client", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), transport, &mcpsdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect %s: %v", agent, err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func round4CallRaw(cs *mcpsdk.ClientSession, name string, args map[string]any) (*mcpsdk.CallToolResult, string, error) {
	res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: args})
	text := ""
	if res != nil && len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
			text = tc.Text
		}
	}
	return res, text, err
}

func round4Call(t *testing.T, cs *mcpsdk.ClientSession, name string, args map[string]any) (*mcpsdk.CallToolResult, string) {
	t.Helper()
	res, text, err := round4CallRaw(cs, name, args)
	if err != nil {
		t.Fatalf("CallTool %s transport error: %v", name, err)
	}
	return res, text
}

func round4Denied(cs *mcpsdk.ClientSession, name string, args map[string]any) bool {
	res, _, err := round4CallRaw(cs, name, args)
	return err != nil || res == nil || res.IsError
}

func TestMCPFixedHTTPHostTaskPerRequestNoProjectPersonalAndProjectBound(t *testing.T) {
	db, backend := openReliabilityDB(t)
	t.Logf("backend=%s", backend)
	ctx := context.Background()
	host := newRound4TaskHost(
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectExplicitNone}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectUnknown}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: "other", Project: access.TaskProjectExplicitNone}},
		round4TaskRecord{subject: httpAgentA, err: fmt.Errorf("task expired: %w", access.ErrDenied)},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, Project: access.TaskProjectExplicitBound}},
		round4TaskRecord{subject: httpAgentA, task: access.TrustedTask{SubjectID: httpAgentA, ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
	)
	ts := round4HTTPTaskEnv(t, db, host, []string{httpAgentA})

	personalCount := func() int {
		var n int
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM personal_observations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	projectCount := func() int {
		var n int
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Connection A: explicit no-project task -> personal read/write works.
	clientA := round4ConnectHTTP(t, ts.URL, httpAgentA)
	savePersonal, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "host task personal", "content": "host task personal body", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round4-p1",
	})
	if savePersonal.IsError {
		t.Fatalf("no-project personal save denied: %s", text)
	}
	var saved struct {
		ID string `json:"id"`
	}
	if err := jsonUnmarshal(text, &saved); err != nil || saved.ID == "" {
		t.Fatalf("personal save receipt=%s err=%v", text, err)
	}
	if personalCount() != 1 || projectCount() != 0 {
		t.Fatalf("personal save counts personal=%d project=%d", personalCount(), projectCount())
	}
	taskA := host.lastTask()
	if taskA == "" {
		t.Fatal("HostTask did not receive the server task id")
	}
	if got := host.subjectLog(); len(got) == 0 || got[len(got)-1] != httpAgentA {
		t.Fatalf("HostTask subject=%v want %s", got, httpAgentA)
	}
	// Same-key replay and same-key changed payload conflict on personal write.
	replay, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "host task personal", "content": "host task personal body", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round4-p1",
	})
	var replayOut struct {
		Replayed bool `json:"replayed"`
	}
	if replay.IsError || jsonUnmarshal(text, &replayOut) != nil || !replayOut.Replayed {
		t.Fatalf("personal replay wrong: %s", text)
	}
	conflict, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "host task personal", "content": "changed body", "type": "pattern",
		"scope": "personal", "source_kind": "user", "trust_tier": "curated", "event_key": "round4-p1",
	})
	if !conflict.IsError {
		t.Fatalf("same-key changed payload accepted: %s", text)
	}
	if personalCount() != 1 || projectCount() != 0 {
		t.Fatalf("conflict side effect personal=%d project=%d", personalCount(), projectCount())
	}
	searchPersonal, text := round4Call(t, clientA, "mnemos_search", map[string]any{
		"query": "host task personal", "scope": "personal", "limit": 5,
	})
	if searchPersonal.IsError || !strings.Contains(text, saved.ID) {
		t.Fatalf("personal search missing saved row: %s", text)
	}
	getPersonal, text := round4Call(t, clientA, "mnemos_get_many", map[string]any{
		"ids": []string{saved.ID}, "scope": "personal", "project": "",
	})
	if getPersonal.IsError || !strings.Contains(text, saved.ID) {
		t.Fatalf("personal get missing saved row: %s", text)
	}
	// No-project task cannot perform a project write.
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "none task project write", "content": "must not save", "type": "pattern",
		"scope": "project", "project": "proj-a", "event_key": "round4-p2",
	}) {
		t.Fatal("no-project task wrote project row")
	}
	if personalCount() != 1 || projectCount() != 0 {
		t.Fatalf("denied project write had side effect personal=%d project=%d", personalCount(), projectCount())
	}
	// Resource read also runs the per-request HostTask check.
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err != nil {
		t.Fatalf("valid task resource read failed: %v", err)
	}
	callsBeforeRevoke := host.callCount()

	// Revoke task A: subsequent tool and resource calls fail with no side effects.
	host.revoke(taskA)
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "revoked personal", "content": "must not save", "type": "pattern",
		"scope": "personal", "event_key": "round4-p3",
	}) {
		t.Fatal("revoked task personal save succeeded")
	}
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("revoked task resource read succeeded")
	}
	if host.callCount() <= callsBeforeRevoke {
		t.Fatal("HostTask was not re-invoked on each request")
	}
	if personalCount() != 1 || projectCount() != 0 {
		t.Fatalf("revoked task denial had side effect personal=%d project=%d", personalCount(), projectCount())
	}

	// Connection B: explicit project-bound task -> project write allowed only
	// for the bound project.
	clientB := round4ConnectHTTP(t, ts.URL, httpAgentA)
	saveProject, text := round4Call(t, clientB, "mnemos_save", map[string]any{
		"title": "host task project", "content": "host task project body", "type": "decision",
		"scope": "project", "project": "proj-a", "source_kind": "user", "trust_tier": "curated", "event_key": "round4-p4",
	})
	if saveProject.IsError {
		t.Fatalf("bound project save denied: %s", text)
	}
	taskB := host.lastTask()
	if taskB == "" || taskB == taskA {
		t.Fatalf("new connection reused task id: A=%q B=%q", taskA, taskB)
	}
	if !round4Denied(clientB, "mnemos_save", map[string]any{
		"title": "host task wrong project", "content": "must not save", "type": "decision",
		"scope": "project", "project": "proj-b", "source_kind": "user", "trust_tier": "curated", "event_key": "round4-p5",
	}) {
		t.Fatal("cross-project task write succeeded")
	}
	if personalCount() != 1 || projectCount() != 1 {
		t.Fatalf("project task denials had side effect personal=%d project=%d", personalCount(), projectCount())
	}

	// Connection C: unknown task state, wrong subject, callback error, and
	// mismatched project task all fail closed before handlers. Consume the
	// remaining scripted records one connection at a time.
	for _, tc := range []struct{ name string }{{"unknown"}, {"wrong-subject"}, {"callback-error"}, {"wrong-project"}} {
		client := round4ConnectHTTP(t, ts.URL, httpAgentA)
		if !round4Denied(client, "mnemos_save", map[string]any{
			"title": "denied " + tc.name, "content": "must not save", "type": "pattern",
			"scope": "personal", "event_key": "round4-denied-" + tc.name,
		}) {
			t.Fatalf("%s task save succeeded", tc.name)
		}
		if _, err := client.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
			t.Fatalf("%s task resource read succeeded", tc.name)
		}
	}
	if personalCount() != 1 || projectCount() != 1 {
		t.Fatalf("invalid task denials had side effect personal=%d project=%d", personalCount(), projectCount())
	}

	// Connection D: valid project task must still match requested project.
	clientD := round4ConnectHTTP(t, ts.URL, httpAgentA)
	if !round4Denied(clientD, "mnemos_search", map[string]any{
		"query": "host task project", "scope": "project", "project": "proj-b", "limit": 5,
	}) {
		t.Fatal("project-bound task searched a different project")
	}
	if res, text := round4Call(t, clientD, "mnemos_search", map[string]any{
		"query": "host task project", "scope": "project", "project": "proj-a", "limit": 5,
	}); res.IsError || !strings.Contains(text, "host task project") {
		t.Fatalf("project-bound task own search failed: %s", text)
	}
}

func TestMCPManagedStdioHostTaskPerRequestPolicyRevocationAndCrossTask(t *testing.T) {
	db, backend := openReliabilityDB(t)
	t.Logf("backend=%s", backend)
	ctx := context.Background()
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	policyFor := func(_ context.Context, sessionID string) (access.Policy, bool, error) {
		if sessionID == "" {
			return access.Policy{}, false, nil
		}
		return access.Policy{
			Identity: access.Identity{HostID: "synthetic-host", SubjectID: "bot-a", ProjectID: "proj-a", WorkspaceID: "workspace", HostInstance: "instance", SessionID: sessionID},
			Mode:     access.ReadWrite, WriterID: "bot-a", Recall: true, Inject: true, Capture: true, Touch: true,
		}, true, nil
	}
	host := newRound4TaskHost(
		round4TaskRecord{subject: "bot-a", task: access.TrustedTask{SubjectID: "bot-a", ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
		round4TaskRecord{subject: "bot-a", task: access.TrustedTask{SubjectID: "bot-a", ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}},
	)
	flow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
	})
	srv := mcp.NewServer(mcp.Config{
		Name: "mnemos", Version: "test-managed-host-task", Profile: "core", DefaultProject: "proj-a",
		Memory: memory.NewService(memory.Config{Store: db.Observations()}), Sessions: sessions, Skills: skl,
		Touches: db.Touches(), Prewarm: pw, Cues: memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
		Flow: flow, Access: db.Access(), HostPolicy: policyFor, HostTask: host.Resolve,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	connect := func() *mcpsdk.ClientSession {
		left, right := mcpsdk.NewInMemoryTransports()
		ss, err := srv.SDK().Connect(ctx, left, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ss.Close() })
		cs, err := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "round4-managed-client", Version: "0"}, nil).Connect(ctx, right, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}
	start := func(cs *mcpsdk.ClientSession, goal string) string {
		t.Helper()
		res, text := round4Call(t, cs, "mnemos_session_start", map[string]any{"goal": goal, "agent_id": "bot-a"})
		if res.IsError {
			t.Fatalf("session_start %s failed: %s", goal, text)
		}
		var out struct {
			SessionID string `json:"session_id"`
		}
		if err := jsonUnmarshal(text, &out); err != nil || out.SessionID == "" {
			t.Fatalf("session receipt=%s err=%v", text, err)
		}
		return out.SessionID
	}
	obsCount := func() int {
		var n int
		if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	clientA := connect()
	sessionA := start(clientA, "task A")
	res, text := round4Call(t, clientA, "mnemos_save", map[string]any{
		"title": "managed host task row", "content": "managed host task body", "type": "decision",
		"source_kind": "user", "trust_tier": "curated", "event_key": "round4-m1",
	})
	if res.IsError {
		t.Fatalf("managed bound save denied: %s", text)
	}
	if host.lastTask() != sessionA {
		t.Fatalf("HostTask task id=%q want bound session %q", host.lastTask(), sessionA)
	}
	if _, err := clientA.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err != nil {
		t.Fatalf("managed valid resource read failed: %v", err)
	}
	if got := host.subjectLog(); len(got) == 0 || got[len(got)-1] != "bot-a" {
		t.Fatalf("managed HostTask subject=%v", got)
	}
	before := obsCount()

	// Explicit no-project task conflicts with a project-bound policy identity.
	host.mu.Lock()
	host.byTask[sessionA].task = access.TrustedTask{SubjectID: "bot-a", Project: access.TaskProjectExplicitNone}
	host.mu.Unlock()
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "conflict none", "content": "must not save", "type": "decision", "event_key": "round4-m2",
	}) {
		t.Fatal("no-project task under project policy wrote")
	}
	// Wrong subject, wrong project and callback error are also denied.
	for name, task := range map[string]access.TrustedTask{
		"wrong-subject": {SubjectID: "other", ProjectID: "proj-a", Project: access.TaskProjectExplicitBound},
		"wrong-project": {SubjectID: "bot-a", ProjectID: "proj-b", Project: access.TaskProjectExplicitBound},
		"unknown":       {SubjectID: "bot-a", Project: access.TaskProjectUnknown},
	} {
		host.mu.Lock()
		host.byTask[sessionA].task = task
		host.mu.Unlock()
		if !round4Denied(clientA, "mnemos_save", map[string]any{
			"title": "invalid " + name, "content": "must not save", "type": "decision", "event_key": "round4-" + name,
		}) {
			t.Fatalf("%s task wrote", name)
		}
	}
	host.mu.Lock()
	host.byTask[sessionA].task = access.TrustedTask{SubjectID: "bot-a", ProjectID: "proj-a", Project: access.TaskProjectExplicitBound}
	host.byTask[sessionA].err = fmt.Errorf("task revoked: %w", access.ErrDenied)
	host.mu.Unlock()
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "callback denied", "content": "must not save", "type": "decision", "event_key": "round4-callback",
	}) {
		t.Fatal("callback error task wrote")
	}
	if obsCount() != before {
		t.Fatalf("invalid managed task denials wrote observations: %d want %d", obsCount(), before)
	}
	// Restore valid task, then revoke the persisted policy: LoadEffective fails
	// before HostTask, and writes are denied.
	host.mu.Lock()
	host.byTask[sessionA].err = nil
	host.mu.Unlock()
	revoker, ok := db.Access().(access.Revoker)
	if !ok {
		t.Fatal("access repository does not expose revocation")
	}
	if err := revoker.RevokePolicy(ctx, sessionA); err != nil {
		t.Fatal(err)
	}
	callsAfterRevoke := host.callCount()
	if !round4Denied(clientA, "mnemos_save", map[string]any{
		"title": "revoked policy", "content": "must not save", "type": "decision", "event_key": "round4-policy",
	}) {
		t.Fatal("revoked policy save succeeded")
	}
	if host.callCount() != callsAfterRevoke {
		t.Fatalf("HostTask called after policy revocation: %d -> %d", callsAfterRevoke, host.callCount())
	}
	if obsCount() != before {
		t.Fatalf("revoked policy write had side effect: %d want %d", obsCount(), before)
	}

	// Fresh connection gets a fresh bound session/task id; ending it closes
	// access and a second session on the same connection is rejected.
	clientB := connect()
	sessionB := start(clientB, "task B")
	if sessionB == sessionA {
		t.Fatalf("task B reused task/session: A=%q B=%q", sessionA, sessionB)
	}
	if res, text := round4Call(t, clientB, "mnemos_save", map[string]any{
		"title": "managed task B row", "content": "managed task B body", "type": "decision",
		"source_kind": "user", "trust_tier": "curated", "event_key": "round4-b1",
	}); res.IsError {
		t.Fatalf("task B save denied: %s", text)
	}
	if host.lastTask() != sessionB {
		t.Fatalf("task B HostTask task id=%q want %q (A=%q)", host.lastTask(), sessionB, sessionA)
	}
	if !round4Denied(clientB, "mnemos_session_start", map[string]any{"goal": "rebind task B"}) {
		t.Fatal("managed connection was rebound to another session")
	}
	if res, text := round4Call(t, clientB, "mnemos_session_end", map[string]any{"session_id": sessionB, "summary": "done"}); res.IsError {
		t.Fatalf("task B end failed: %s", text)
	}
	afterEnd := obsCount()
	if !round4Denied(clientB, "mnemos_save", map[string]any{
		"title": "after session end", "content": "must not save", "type": "decision", "event_key": "round4-after-end",
	}) {
		t.Fatal("ended session write succeeded")
	}
	if _, err := clientB.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: "mnemos://session/current"}); err == nil {
		t.Fatal("ended session resource read succeeded")
	}
	if obsCount() != afterEnd {
		t.Fatalf("ended session denial had side effect: %d want %d", obsCount(), afterEnd)
	}
}

func jsonUnmarshal(text string, v any) error {
	return json.Unmarshal([]byte(text), v)
}
