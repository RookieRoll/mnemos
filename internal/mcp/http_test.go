package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

const (
	httpAgentA = "ba45cee6-1a28-420b-9b27-3c2f08750a29"
	httpAgentB = "7a0973ac-9ad7-41ef-a80d-2c6cefca2e84"
	httpAgentC = "381c6bd9-4628-4a06-a110-5c62f11ae778"
)

type httpTestEnv struct {
	t        *testing.T
	db       *storage.DB
	sessions *session.Service
	base     mcp.Config
	timeout  time.Duration
	ts       *httptest.Server
}

func newHTTPTestEnv(t *testing.T, allowed []string, timeout time.Duration) *httpTestEnv {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "http-mcp.db"))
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
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
	})
	e := &httpTestEnv{
		t:        t,
		db:       db,
		sessions: sessions,
		timeout:  timeout,
		base: mcp.Config{
			Flow: flow, Name: "mnemos", Profile: "core", Version: "test-http",
			Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw,
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
	e.startServer(allowed)
	t.Cleanup(func() {
		if e.ts != nil {
			e.ts.Close()
		}
	})
	return e
}

func (e *httpTestEnv) startServer(allowed []string) {
	e.t.Helper()
	h, err := mcp.NewHTTPServer(mcp.HTTPConfig{
		Base:           e.base,
		AllowedAgents:  allowed,
		ListenAddr:     mcp.DefaultMCPHTTPListenAddr,
		SessionTimeout: e.timeout,
		Logger:         slog.New(slog.NewTextHandler(io.Discard, nil)),
		HealthCheck:    func(ctx context.Context) error { return e.db.SQL().PingContext(ctx) },
		OpenBacklog:    e.sessions.OpenBacklog,
	})
	if err != nil {
		e.t.Fatal(err)
	}
	if e.ts != nil {
		e.ts.Close()
	}
	e.ts = httptest.NewServer(h)
}

func (e *httpTestEnv) connect(agent string) *mcpsdk.ClientSession {
	e.t.Helper()
	transport := &mcpsdk.StreamableClientTransport{
		Endpoint:             e.ts.URL + "/mcp/" + agent,
		DisableStandaloneSSE: true,
	}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "http-test-client", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), transport, &mcpsdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		e.t.Fatalf("connect %s: %v", agent, err)
	}
	e.t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func callHTTPTool(t *testing.T, cs *mcpsdk.ClientSession, name string, args any) (*mcpsdk.CallToolResult, string) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	text := ""
	if len(res.Content) > 0 {
		if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
			text = tc.Text
		}
	}
	return res, text
}

func countSQL(t *testing.T, db *storage.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := db.SQL().QueryRowContext(context.Background(), query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

func TestHTTPServerFailClosedPathsAndHealthz(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA, httpAgentB}, time.Minute)

	get, err := http.Get(env.ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer get.Body.Close()
	if get.StatusCode != http.StatusOK {
		t.Fatalf("healthz status = %d", get.StatusCode)
	}
	var health struct {
		Status               string `json:"status"`
		Version              string `json:"version"`
		Database             string `json:"database"`
		RegisteredIdentities int    `json:"registered_identities"`
	}
	if err := json.NewDecoder(get.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if health.Status != "ok" || health.Version != "test-http" || health.Database != "ok" || health.RegisteredIdentities != 2 {
		t.Fatalf("healthz = %+v", health)
	}

	postHealth, err := http.Post(env.ts.URL+"/healthz", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	postHealth.Body.Close()
	if postHealth.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /healthz status = %d, want 405", postHealth.StatusCode)
	}

	if !strings.Contains(env.ts.URL, "127.0.0.1") {
		t.Fatalf("test server not loopback: %s", env.ts.URL)
	}
	paths := []string{
		"/mcp", "/mcp/", "/mcp/default", "/mcp/00000000-0000-0000-0000-000000000000",
		"/mcp/" + httpAgentA + "/extra", "/mcp/" + strings.ToUpper(httpAgentA), "/other",
	}
	for _, path := range paths {
		req, err := http.NewRequest(http.MethodPost, env.ts.URL+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound && resp.StatusCode != http.StatusForbidden {
			t.Errorf("path %q status = %d, want 403/404 (body %s)", path, resp.StatusCode, body)
		}
	}

	// Closing the database must make /healthz report the connectivity failure.
	if err := env.db.Close(); err != nil {
		t.Fatal(err)
	}
	downResp, err := http.Get(env.ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer downResp.Body.Close()
	if downResp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("healthz with closed DB status = %d, want 503", downResp.StatusCode)
	}
	health = struct {
		Status               string `json:"status"`
		Version              string `json:"version"`
		Database             string `json:"database"`
		RegisteredIdentities int    `json:"registered_identities"`
	}{}
	if err := json.NewDecoder(downResp.Body).Decode(&health); err != nil {
		t.Fatal(err)
	}
	if health.Status != "degraded" || health.Database != "error" {
		t.Fatalf("degraded healthz = %+v", health)
	}
}

func TestHTTPServerValidationHelpers(t *testing.T) {
	for _, bad := range []string{"", "127.0.0.1", "0.0.0.0:18765", ":18765", "localhost:18765", "127.0.0.1:0", "127.0.0.1:99999", "[::1]:18765"} {
		if err := mcp.ValidateLoopbackAddr(bad); err == nil {
			t.Errorf("ValidateLoopbackAddr(%q) accepted invalid address", bad)
		}
	}
	if err := mcp.ValidateLoopbackAddr("127.0.0.1:18765"); err != nil {
		t.Errorf("ValidateLoopbackAddr(valid) = %v", err)
	}
	cfg := mcp.Config{Name: "mnemos", Version: "test"}
	health := func(context.Context) error { return nil }
	for _, tc := range []struct {
		name string
		cfg  mcp.HTTPConfig
	}{
		{"non-loopback", mcp.HTTPConfig{Base: cfg, AllowedAgents: []string{httpAgentA}, ListenAddr: "0.0.0.0:18765", SessionTimeout: time.Minute, HealthCheck: health}},
		{"zero timeout", mcp.HTTPConfig{Base: cfg, AllowedAgents: []string{httpAgentA}, ListenAddr: "127.0.0.1:18765", HealthCheck: health}},
		{"empty allowlist", mcp.HTTPConfig{Base: cfg, ListenAddr: "127.0.0.1:18765", SessionTimeout: time.Minute, HealthCheck: health}},
		{"invalid uuid", mcp.HTTPConfig{Base: cfg, AllowedAgents: []string{"default"}, ListenAddr: "127.0.0.1:18765", SessionTimeout: time.Minute, HealthCheck: health}},
		{"duplicate uuid", mcp.HTTPConfig{Base: cfg, AllowedAgents: []string{httpAgentA, httpAgentA}, ListenAddr: "127.0.0.1:18765", SessionTimeout: time.Minute, HealthCheck: health}},
		{"missing healthcheck", mcp.HTTPConfig{Base: cfg, AllowedAgents: []string{httpAgentA}, ListenAddr: "127.0.0.1:18765", SessionTimeout: time.Minute}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := mcp.NewHTTPServer(tc.cfg); err == nil {
				t.Fatalf("NewHTTPServer accepted %s", tc.name)
			}
		})
	}
}

func TestHTTPServerIdentityRoutingIsolationAndEventKeys(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA, httpAgentB}, time.Minute)
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)

	// HTTP tools/list exposes event_key on the three write tools.
	list, err := clientA.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, tool := range list.Tools {
		switch tool.Name {
		case "mnemos_save", "mnemos_correct", "mnemos_convention":
			found[tool.Name] = true
			schema, _ := tool.InputSchema.(map[string]any)
			props, _ := schema["properties"].(map[string]any)
			if _, ok := props["event_key"]; !ok {
				t.Errorf("%s HTTP inputSchema lacks event_key: %+v", tool.Name, props)
			}
		}
	}
	if len(found) != 3 {
		t.Fatalf("missing write tools in core HTTP tools/list: %v", found)
	}

	// Omitted agent_id resolves to the path UUID, including session start.
	res, text := callHTTPTool(t, clientA, "mnemos_session_start", map[string]any{"project": "proj", "goal": "alpha work"})
	if res.IsError {
		t.Fatalf("session_start A: %s", text)
	}
	sessA := jsonMap(t, text)["session_id"].(string)
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM sessions WHERE id=? AND agent_id=?`, sessA, httpAgentA); n != 1 {
		t.Fatalf("session A not owned by path UUID, count=%d", n)
	}

	// Save with omitted agent_id and event_key; retry must return the same row.
	payload := map[string]any{"title": "alpha shared title", "content": "alpha searchable body", "type": "pattern", "project": "proj", "event_key": "evt-save-a-1"}
	res1, text1 := callHTTPTool(t, clientA, "mnemos_save", payload)
	if res1.IsError {
		t.Fatalf("save A: %s", text1)
	}
	obsA := jsonMap(t, text1)["id"].(string)
	res2, text2 := callHTTPTool(t, clientA, "mnemos_save", payload)
	if res2.IsError {
		t.Fatalf("retry save A: %s", text2)
	}
	if got := jsonMap(t, text2)["id"]; got != obsA {
		t.Fatalf("event_key retry id=%v want %v", got, obsA)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id=?`, httpAgentA); n != 1 {
		t.Fatalf("A observation count=%d, want 1", n)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id='default'`); n != 0 {
		t.Fatalf("default rows written: %d", n)
	}

	// Correct and convention also fill the fixed identity and dedup event_key.
	res, text = callHTTPTool(t, clientA, "mnemos_correct", map[string]any{
		"title": "alpha correction", "tried": "old way", "wrong_because": "it broke", "fix": "use new way",
		"project": "proj", "event_key": "evt-correct-a-1",
	})
	if res.IsError {
		t.Fatalf("correct A: %s", text)
	}
	corrID := jsonMap(t, text)["id"].(string)
	_, text = callHTTPTool(t, clientA, "mnemos_correct", map[string]any{
		"title": "alpha correction", "tried": "old way", "wrong_because": "it broke", "fix": "use new way",
		"project": "proj", "event_key": "evt-correct-a-1",
	})
	if got := jsonMap(t, text)["id"]; got != corrID {
		t.Fatalf("correct retry id=%v want %v", got, corrID)
	}
	res, text = callHTTPTool(t, clientA, "mnemos_convention", map[string]any{
		"title": "alpha convention", "rule": "always test", "project": "proj", "event_key": "evt-conv-a-1",
	})
	if res.IsError {
		t.Fatalf("convention A: %s", text)
	}
	convID := jsonMap(t, text)["id"].(string)
	_, text = callHTTPTool(t, clientA, "mnemos_convention", map[string]any{
		"title": "alpha convention", "rule": "always test", "project": "proj", "event_key": "evt-conv-a-1",
	})
	if got := jsonMap(t, text)["id"]; got != convID {
		t.Fatalf("convention retry id=%v want %v", got, convID)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id=?`, httpAgentA); n != 3 {
		t.Fatalf("A observation count=%d, want 3", n)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id='default'`); n != 0 {
		t.Fatalf("default rows written: %d", n)
	}

	// B is a separate identity/project scope: cannot search, batch-read, or close A.
	res, text = callHTTPTool(t, clientB, "mnemos_search", map[string]any{"query": "alpha", "project": "proj"})
	if res.IsError {
		t.Fatalf("search B: %s", text)
	}
	if results, _ := jsonMap(t, text)["results"].([]any); len(results) != 0 {
		t.Fatalf("B search saw A data: %s", text)
	}
	res, text = callHTTPTool(t, clientB, "mnemos_get_many", map[string]any{"project": "proj", "ids": []string{obsA}})
	if res.IsError {
		t.Fatalf("get_many B: %s", text)
	}
	if strings.Contains(text, "alpha searchable body") {
		t.Fatalf("B get_many leaked A body: %s", text)
	}

	obsBefore := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`)
	sessBefore := countSQL(t, env.db, `SELECT COUNT(*) FROM sessions`)
	res, text = callHTTPTool(t, clientB, "mnemos_save", map[string]any{
		"title": "wrong identity", "content": "must not land", "type": "pattern",
		"project": "proj", "agent_id": httpAgentA, "event_key": "evt-conflict-1",
	})
	if !res.IsError || !strings.Contains(text, "fixed agent_id conflict") {
		t.Fatalf("conflicting agent_id on B was not rejected: IsError=%v text=%s", res.IsError, text)
	}
	res, text = callHTTPTool(t, clientB, "mnemos_session_end", map[string]any{"session_id": sessA, "summary": "stolen"})
	if !res.IsError || !strings.Contains(text, "session_not_owned") {
		t.Fatalf("B closing A session not rejected: IsError=%v text=%s", res.IsError, text)
	}
	if countSQL(t, env.db, `SELECT COUNT(*) FROM observations`) != obsBefore || countSQL(t, env.db, `SELECT COUNT(*) FROM sessions`) != sessBefore {
		t.Fatal("rejected cross-identity calls changed row counts")
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM scoped_event_receipts WHERE event_key='evt-conflict-1'`); n != 0 {
		t.Fatalf("conflict wrote event receipt: %d", n)
	}
	openA, err := env.sessions.Get(context.Background(), sessA)
	if err != nil || openA.EndedAt != nil {
		t.Fatalf("A session was mutated by B: %+v err=%v", openA, err)
	}

	// A second connection to the same Bot cannot close the first connection's session either.
	clientA2 := env.connect(httpAgentA)
	res, text = callHTTPTool(t, clientA2, "mnemos_session_end", map[string]any{"session_id": sessA, "summary": "not mine"})
	if !res.IsError || !strings.Contains(text, "session_not_owned") {
		t.Fatalf("second A connection closed first connection's session: IsError=%v text=%s", res.IsError, text)
	}
	if openA, _ = env.sessions.Get(context.Background(), sessA); openA.EndedAt != nil {
		t.Fatal("A session ended by wrong connection")
	}
	// Same Bot concurrent connection keeps its own independent current session.
	res, text = callHTTPTool(t, clientA2, "mnemos_session_start", map[string]any{"project": "proj", "goal": "second parallel"})
	if res.IsError {
		t.Fatalf("session_start A2: %s", text)
	}
	sessA2 := jsonMap(t, text)["session_id"].(string)
	if sessA2 == sessA {
		t.Fatal("parallel connection reused session id")
	}
	res, text = callHTTPTool(t, clientA2, "mnemos_session_end", map[string]any{"session_id": sessA2, "summary": "done second"})
	if res.IsError {
		t.Fatalf("A2 own session end: %s", text)
	}
	res, text = callHTTPTool(t, clientA, "mnemos_session_end", map[string]any{"session_id": sessA, "summary": "done first"})
	if res.IsError {
		t.Fatalf("A own session end: %s", text)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM sessions WHERE ended_at IS NOT NULL AND agent_id=?`, httpAgentA); n != 2 {
		t.Fatalf("closed A sessions=%d, want 2", n)
	}

	// Restart/reconnect replay of the same event_key returns the original row without duplication.
	clientA3 := env.connect(httpAgentA)
	res, text = callHTTPTool(t, clientA3, "mnemos_save", payload)
	if res.IsError {
		t.Fatalf("reconnect replay: %s", text)
	}
	if got := jsonMap(t, text)["id"]; got != obsA {
		t.Fatalf("reconnect event_key id=%v want %v", got, obsA)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id=?`, httpAgentA); n != 3 {
		t.Fatalf("A observation count after replay=%d, want 3", n)
	}
}

func TestHTTPServerModernDiscoverFallsBackToStatefulLegacy(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA}, time.Minute)
	transport := &mcpsdk.StreamableClientTransport{
		Endpoint:             env.ts.URL + "/mcp/" + httpAgentA,
		DisableStandaloneSSE: true,
	}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "modern-client", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), transport, nil) // default 2026-07-28 discover first
	if err != nil {
		t.Fatalf("modern discover fallback connect: %v", err)
	}
	defer cs.Close()
	if cs.InitializeResult() == nil || cs.InitializeResult().ProtocolVersion != "2025-11-25" {
		t.Fatalf("negotiated protocol = %+v, want 2025-11-25 legacy fallback", cs.InitializeResult())
	}
	if _, err := cs.ListTools(context.Background(), nil); err != nil {
		t.Fatalf("tools/list after fallback: %v", err)
	}
}

func TestHTTPServerSessionTimeoutReclaimsTransportAndAllowsNewSession(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA}, 400*time.Millisecond)
	first := env.connect(httpAgentA)
	res, text := callHTTPTool(t, first, "mnemos_session_start", map[string]any{"project": "proj", "goal": "long work"})
	if res.IsError {
		t.Fatalf("start: %s", text)
	}
	firstID := jsonMap(t, text)["session_id"].(string)
	time.Sleep(900 * time.Millisecond)

	// The idle transport session is gone; the business session stays visible/open.
	if _, err := first.ListTools(context.Background(), nil); err == nil {
		t.Fatal("expired HTTP transport session still answered")
	}
	old, err := env.sessions.Get(context.Background(), firstID)
	if err != nil || old.EndedAt != nil {
		t.Fatalf("business session should remain open after transport timeout: %+v err=%v", old, err)
	}

	// A fresh connection works and opens an independent new business session.
	second := env.connect(httpAgentA)
	res, text = callHTTPTool(t, second, "mnemos_session_start", map[string]any{"project": "proj", "goal": "fresh work"})
	if res.IsError {
		t.Fatalf("start after timeout: %s", text)
	}
	secondID := jsonMap(t, text)["session_id"].(string)
	if secondID == firstID {
		t.Fatal("new connection reused old business session")
	}
	backlog, err := env.sessions.OpenBacklog(context.Background())
	if err != nil || backlog.Count != 2 {
		t.Fatalf("open backlog = %+v err=%v, want 2", backlog, err)
	}
}

func TestHTTPServerRestartKeepsHistoryAndAllowsNewSession(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA}, time.Minute)
	first := env.connect(httpAgentA)
	res, text := callHTTPTool(t, first, "mnemos_session_start", map[string]any{"project": "proj", "goal": "before restart"})
	if res.IsError {
		t.Fatalf("start before restart: %s", text)
	}
	oldID := jsonMap(t, text)["session_id"].(string)

	env.startServer([]string{httpAgentA}) // restart HTTP server on the same DB/services
	second := env.connect(httpAgentA)
	res, text = callHTTPTool(t, second, "mnemos_session_start", map[string]any{"project": "proj", "goal": "after restart"})
	if res.IsError {
		t.Fatalf("start after restart: %s", text)
	}
	newID := jsonMap(t, text)["session_id"].(string)
	if newID == oldID {
		t.Fatal("restart did not create a new business session")
	}
	old, err := env.sessions.Get(context.Background(), oldID)
	if err != nil || old.EndedAt != nil {
		t.Fatalf("old open session not retained after restart: %+v err=%v", old, err)
	}
	backlog, err := env.sessions.OpenBacklog(context.Background())
	if err != nil || backlog.Count != 2 {
		t.Fatalf("backlog after restart = %+v err=%v", backlog, err)
	}
}

func TestHTTPServerConcurrentFixedIdentities(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA, httpAgentB}, time.Minute)
	const perBot = 5
	var wg sync.WaitGroup
	errs := make(chan error, perBot*2)
	for _, agent := range []string{httpAgentA, httpAgentB} {
		for i := 0; i < perBot; i++ {
			wg.Add(1)
			go func(agent string, i int) {
				defer wg.Done()
				transport := &mcpsdk.StreamableClientTransport{
					Endpoint:             env.ts.URL + "/mcp/" + agent,
					DisableStandaloneSSE: true,
				}
				client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "concurrent", Version: "0"}, nil)
				cs, err := client.Connect(context.Background(), transport, &mcpsdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
				if err != nil {
					errs <- fmt.Errorf("connect %s: %w", agent, err)
					return
				}
				defer cs.Close()
				res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{
					Name: "mnemos_save",
					Arguments: map[string]any{
						"title": fmt.Sprintf("concurrent %d", i), "content": fmt.Sprintf("body %s %d", agent, i),
						"type": "pattern", "project": "proj", "event_key": fmt.Sprintf("evt-%s-%d", agent[:8], i),
					},
				})
				if err != nil || res.IsError {
					errs <- fmt.Errorf("save %s/%d: err=%v res=%+v", agent, i, err, res)
				}
			}(agent, i)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id=?`, httpAgentA); n != perBot {
		t.Fatalf("A rows=%d want %d", n, perBot)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id=?`, httpAgentB); n != perBot {
		t.Fatalf("B rows=%d want %d", n, perBot)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id='default'`); n != 0 {
		t.Fatalf("default rows=%d want 0", n)
	}
}
