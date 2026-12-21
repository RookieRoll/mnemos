package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func mustHTTPToolJSON(t *testing.T, cs *mcpsdk.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	res, text := callHTTPTool(t, cs, name, args)
	if res.IsError {
		t.Fatalf("%s failed: %s", name, text)
	}
	return jsonMap(t, text)
}

func mustHTTPToolError(t *testing.T, cs *mcpsdk.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, text := callHTTPTool(t, cs, name, args)
	if !res.IsError {
		t.Fatalf("%s unexpectedly succeeded: %s", name, text)
	}
	return text
}

func httpHealthz(t *testing.T, baseURL string) map[string]any {
	t.Helper()
	resp, err := http.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", resp.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode healthz %s: %v", raw, err)
	}
	return body
}

func TestHTTPServerSharedProjectReadsAndIsolation(t *testing.T) {
	env := newHTTPTestEnvWithProfile(t, "maintenance", []string{httpAgentA, httpAgentB}, time.Minute)
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)

	save := func(client *mcpsdk.ClientSession, args map[string]any) string {
		out := mustHTTPToolJSON(t, client, "mnemos_save", args)
		id, _ := out["id"].(string)
		if id == "" {
			t.Fatalf("save returned no id: %v", out)
		}
		return id
	}
	sharedPattern := save(clientA, map[string]any{
		"title": "SHAREMARK_PATTERN", "content": "SHAREMARK pattern body",
		"type": "pattern", "project": "proj", "event_key": "share-pattern-key",
		"source_kind": "user", "trust_tier": "curated",
	})
	sharedCorrection := mustHTTPToolJSON(t, clientA, "mnemos_correct", map[string]any{
		"title": "SHAREMARK_CORRECTION", "tried": "SHAREMARK old", "wrong_because": "SHAREMARK broken",
		"fix": "SHAREMARK new", "project": "proj", "event_key": "share-correct-key",
		"source_kind": "user", "trust_tier": "curated",
	})["id"].(string)
	ownB := save(clientB, map[string]any{
		"title": "SHAREMARK_OWN_B", "content": "SHAREMARK own B body",
		"type": "decision", "project": "proj",
	})
	private := map[string]string{}
	private["preference"] = save(clientA, map[string]any{"title": "SHAREMARK_PREFERENCE", "content": "SHAREMARK preference body", "type": "preference", "project": "proj"})
	private["episodic"] = save(clientA, map[string]any{"title": "SHAREMARK_EPISODIC", "content": "SHAREMARK episodic body", "type": "episodic", "project": "proj"})
	private["context"] = save(clientA, map[string]any{"title": "SHAREMARK_CONTEXT", "content": "SHAREMARK context body", "type": "context", "project": "proj"})
	private["dream"] = save(clientA, map[string]any{"title": "SHAREMARK_DREAM", "content": "SHAREMARK dream body", "type": "dream", "project": "proj"})
	private["raw"] = save(clientA, map[string]any{"title": "SHAREMARK_RAW", "content": "SHAREMARK raw body", "type": "pattern", "project": "proj", "trust_tier": "raw"})
	private["skill"] = save(clientA, map[string]any{"title": "SHAREMARK_SKILL", "content": "SHAREMARK skill body", "type": "pattern", "project": "proj", "trust_tier": "skill"})
	past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	private["stale"] = save(clientA, map[string]any{"title": "SHAREMARK_STALE", "content": "SHAREMARK stale body", "type": "pattern", "project": "proj", "valid_until": past})
	private["other-project"] = save(clientA, map[string]any{"title": "SHAREMARK_OTHERPROJECT", "content": "SHAREMARK other project body", "type": "pattern", "project": "otherproj"})
	private["non-user"] = save(clientA, map[string]any{"title": "SHAREMARK_NONUSER", "content": "SHAREMARK non-user body", "type": "pattern", "project": "proj", "source_kind": "tool"})
	now := time.Now().UTC()
	imported := &memory.Observation{
		ID: "imported-restored-id", AgentID: httpAgentA, Project: "proj",
		Title: "SHAREMARK_IMPORT", Content: "SHAREMARK restored import body",
		Type: memory.TypePattern, Importance: 5, CreatedAt: now.Add(-time.Hour), ValidFrom: now.Add(-time.Hour),
		TrustTier: memory.TrustCurated, SourceKind: memory.SourceImport,
	}
	if _, err := env.db.Observations().Restore(context.Background(), imported); err != nil {
		t.Fatal(err)
	}
	private["import"] = imported.ID

	search := mustHTTPToolJSON(t, clientB, "mnemos_search", map[string]any{"query": "SHAREMARK", "project": "proj"})
	results, _ := search["results"].([]any)
	wantIDs := map[string]bool{sharedPattern: true, sharedCorrection: true, ownB: true}
	gotIDs := map[string]bool{}
	for _, raw := range results {
		hit := raw.(map[string]any)
		id, _ := hit["id"].(string)
		gotIDs[id] = true
		if id == sharedPattern || id == sharedCorrection {
			if hit["agent_id"] != httpAgentA {
				t.Fatalf("shared search hit %s agent_id=%v want %s", id, hit["agent_id"], httpAgentA)
			}
		}
	}
	if len(gotIDs) != len(wantIDs) {
		t.Fatalf("B search got %v want %v (%v)", gotIDs, wantIDs, search)
	}
	for id := range wantIDs {
		if !gotIDs[id] {
			t.Fatalf("B search missed %s: %v", id, search)
		}
	}

	// Same-project shared details and short-ID resolution return the original author.
	shortID := sharedPattern[:10]
	shortOut := mustHTTPToolJSON(t, clientB, "mnemos_get_many", map[string]any{"project": "proj", "ids": []string{shortID}})
	shortItems := shortOut["items"].([]any)
	if len(shortItems) != 1 {
		t.Fatalf("short get_many items=%v", shortItems)
	}
	shortItem := shortItems[0].(map[string]any)
	if shortItem["id"] != sharedPattern || shortItem["status"] != "ok" || shortItem["agent_id"] != httpAgentA {
		t.Fatalf("short shared item=%v want id=%s agent=%s", shortItem, sharedPattern, httpAgentA)
	}
	if shortItem["source_kind"] != "user" || shortItem["trust_tier"] != "curated" {
		t.Fatalf("shared get_many item missing provenance: %v", shortItem)
	}
	var accessBefore int
	if err := env.db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, sharedPattern).Scan(&accessBefore); err != nil {
		t.Fatal(err)
	}
	ids := []string{sharedPattern, sharedCorrection, ownB}
	for _, id := range private {
		ids = append(ids, id)
	}
	batch := mustHTTPToolJSON(t, clientB, "mnemos_get_many", map[string]any{"project": "proj", "ids": ids})
	items := batch["items"].([]any)
	if len(items) != len(ids) {
		t.Fatalf("get_many items=%d want=%d", len(items), len(ids))
	}
	for i, raw := range items {
		item := raw.(map[string]any)
		if item["id"] != ids[i] {
			t.Fatalf("get_many order changed at %d: %v", i, item["id"])
		}
		sharedOK := ids[i] == sharedPattern || ids[i] == sharedCorrection || ids[i] == ownB
		if sharedOK {
			if item["status"] != "ok" || item["agent_id"] == "" {
				t.Fatalf("allowed detail %s unavailable or missing author: %v", ids[i], item)
			}
		} else if item["status"] != "unavailable" || item["observation"] != nil {
			t.Fatalf("private/foreign detail %s leaked: %v", ids[i], item)
		}
	}
	if strings.Contains(fmt.Sprint(batch), "SHAREMARK raw body") || strings.Contains(fmt.Sprint(batch), "SHAREMARK preference body") {
		t.Fatalf("private body leaked in batch: %v", batch)
	}
	var accessAfter int
	if err := env.db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, sharedPattern).Scan(&accessAfter); err != nil {
		t.Fatal(err)
	}
	if accessAfter != accessBefore {
		t.Fatalf("shared read mutated access_count %d -> %d", accessBefore, accessAfter)
	}

	// Explicit raw/stale/history reads never expose another Bot's records.
	for _, tc := range []struct {
		query string
		args  map[string]any
	}{
		{"SHAREMARK_RAW", map[string]any{"query": "SHAREMARK_RAW", "project": "proj", "include_raw": true}},
		{"SHAREMARK_STALE", map[string]any{"query": "SHAREMARK_STALE", "project": "proj", "include_stale": true}},
		{"SHAREMARK shared history", map[string]any{"query": "SHAREMARK", "project": "proj", "as_of": now.Add(-2 * time.Hour).Format(time.RFC3339)}},
	} {
		out := mustHTTPToolJSON(t, clientB, "mnemos_search", tc.args)
		if rows, _ := out["results"].([]any); len(rows) != 0 {
			t.Fatalf("explicit scope %s exposed foreign data: %v", tc.query, out)
		}
	}
	rawBatch := mustHTTPToolJSON(t, clientB, "mnemos_get_many", map[string]any{"project": "proj", "ids": []string{private["raw"], sharedPattern}, "include_raw": true})
	for _, raw := range rawBatch["items"].([]any) {
		if item := raw.(map[string]any); item["status"] != "unavailable" || item["observation"] != nil {
			t.Fatalf("include_raw exposed foreign detail: %v", rawBatch)
		}
	}
	staleBatch := mustHTTPToolJSON(t, clientB, "mnemos_get_many", map[string]any{"project": "proj", "ids": []string{private["stale"], sharedPattern}, "include_stale": true})
	for _, raw := range staleBatch["items"].([]any) {
		if item := raw.(map[string]any); item["status"] != "unavailable" || item["observation"] != nil {
			t.Fatalf("include_stale exposed foreign detail: %v", staleBatch)
		}
	}

	// Cross-author mutations are rejected and leave A's row untouched.
	linkBefore := countSQL(t, env.db, `SELECT COUNT(*) FROM observation_links`)
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemos_delete", map[string]any{"id": sharedPattern}},
		{"mnemos_pin", map[string]any{"id": sharedPattern, "pinned": true}},
		{"mnemos_promote", map[string]any{"id": sharedPattern, "to_tier": "skill", "why_better": "concrete signal over sixteen chars"}},
		{"mnemos_link", map[string]any{"source_id": sharedPattern, "target_id": ownB, "link_type": "related"}},
		{"mnemos_evidence_check", map[string]any{"observation_id": sharedPattern, "evidence_key": strings.Repeat("a", 64), "status": "unverified"}},
		{"mnemos_save", map[string]any{"title": "SHAREMARK replace", "content": "replace body", "type": "pattern", "project": "proj", "replaces_id": sharedPattern}},
	} {
		res, text := callHTTPTool(t, clientB, tc.tool, tc.args)
		if !res.IsError {
			t.Fatalf("cross-author %s succeeded: %s", tc.tool, text)
		}
	}
	if countSQL(t, env.db, `SELECT COUNT(*) FROM observation_links`) != linkBefore {
		t.Fatal("rejected cross-author link wrote an edge")
	}
	var rowAgent, rowTitle, rowTier string
	var rowPinned int
	if err := env.db.SQL().QueryRow(`SELECT agent_id, title, trust_tier, pinned FROM observations WHERE id=?`, sharedPattern).Scan(&rowAgent, &rowTitle, &rowTier, &rowPinned); err != nil || rowAgent != httpAgentA || rowTitle != "SHAREMARK_PATTERN" || rowTier != string(memory.TrustCurated) || rowPinned != 0 {
		t.Fatalf("A's shared row changed: agent=%s title=%s tier=%s pinned=%d err=%v", rowAgent, rowTitle, rowTier, rowPinned, err)
	}

	// Event-key receipts are per author: the same key on B never replays A's row.
	crossA := mustHTTPToolJSON(t, clientA, "mnemos_save", map[string]any{"title": "same key A", "content": "same key body A", "type": "pattern", "project": "proj", "event_key": "cross-bot-event"})
	crossB := mustHTTPToolJSON(t, clientB, "mnemos_save", map[string]any{"title": "same key A", "content": "same key body A", "type": "pattern", "project": "proj", "event_key": "cross-bot-event"})
	if crossA["id"] == crossB["id"] || crossA["replayed"] != false || crossB["replayed"] != false {
		t.Fatalf("cross-bot event keys collapsed: A=%v B=%v", crossA, crossB)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(DISTINCT subject_id) FROM scoped_event_receipts WHERE event_key='cross-bot-event'`); n != 2 {
		t.Fatalf("cross-bot receipt subjects=%d want 2", n)
	}

	// Business sessions stay owner-scoped; same-Bot reconnect can close by session_id.
	sessA := mustHTTPToolJSON(t, clientA, "mnemos_session_start", map[string]any{"project": "proj", "goal": "A work"})["session_id"].(string)
	res, text := callHTTPTool(t, clientB, "mnemos_session_end", map[string]any{"session_id": sessA, "summary": "stolen"})
	if !res.IsError || !strings.Contains(text, "session_not_owned") {
		t.Fatalf("B closed A session: %v %s", res.IsError, text)
	}
	root := t.TempDir()
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemos_checkpoint", map[string]any{"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": sessA, "action": "save", "expected_revision": 0, "request_id": "cross-bot-cp", "payload": map[string]any{"task": "x", "state": "active", "summary": "x"}}},
		{"mnemos_resume_context", map[string]any{"protocol_version": 1, "cwd": root, "workspace_root": root, "session_id": sessA}},
	} {
		if out, err := clientB.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: tc.tool, Arguments: tc.args}); err != nil || !out.IsError {
			t.Fatalf("B %s on A session not rejected: out=%+v err=%v", tc.tool, out, err)
		}
	}
	if open, err := env.sessions.Get(context.Background(), sessA); err != nil || open.EndedAt != nil {
		t.Fatalf("A session mutated by B: %+v err=%v", open, err)
	}
	clientAReconnect := env.connect(httpAgentA)
	mismatch := mustHTTPToolError(t, clientAReconnect, "mnemos_session_end", map[string]any{"session_id": sessA, "project": "wrong-proj", "summary": "wrong"})
	if !strings.Contains(mismatch, "session_not_owned") {
		t.Fatalf("mismatched explicit project error=%s", mismatch)
	}
	if open, _ := env.sessions.Get(context.Background(), sessA); open.EndedAt != nil {
		t.Fatal("mismatched project closed A session")
	}
	if res, text := callHTTPTool(t, clientAReconnect, "mnemos_session_end", map[string]any{"session_id": sessA, "summary": "reconnected close"}); res.IsError {
		t.Fatalf("reconnect close failed: %s", text)
	}
	closed, err := env.sessions.Get(context.Background(), sessA)
	if err != nil || closed.EndedAt == nil || closed.Summary != "reconnected close" {
		t.Fatalf("reconnect close failed: %+v err=%v", closed, err)
	}
}

func TestHTTPServerReplayedReceiptsAndEventKeyConflicts(t *testing.T) {
	env := newHTTPTestEnv(t, []string{httpAgentA, httpAgentB}, time.Minute)
	clientA := env.connect(httpAgentA)
	clientB := env.connect(httpAgentB)

	saveArgs := map[string]any{"title": "replay save", "content": "replay save body", "type": "pattern", "project": "proj", "event_key": "evt-replay-save"}
	first := mustHTTPToolJSON(t, clientA, "mnemos_save", saveArgs)
	replay := mustHTTPToolJSON(t, clientA, "mnemos_save", saveArgs)
	if first["replayed"] != false || first["deduped"] != false || replay["replayed"] != true || replay["deduped"] != false || replay["id"] != first["id"] {
		t.Fatalf("save replay semantics wrong: first=%v replay=%v", first, replay)
	}
	dedupArgs := map[string]any{"title": "replay save", "content": "replay save body", "type": "pattern", "project": "proj", "event_key": "evt-replay-dedup"}
	dedupFirst := mustHTTPToolJSON(t, clientA, "mnemos_save", dedupArgs)
	dedupReplay := mustHTTPToolJSON(t, clientA, "mnemos_save", dedupArgs)
	if dedupFirst["replayed"] != false || dedupFirst["deduped"] != true || dedupReplay["replayed"] != true || dedupReplay["deduped"] != true || dedupReplay["id"] != first["id"] {
		t.Fatalf("content dedup replay semantics wrong: first=%v replay=%v", dedupFirst, dedupReplay)
	}

	obsBefore := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`)
	receiptsBefore := countSQL(t, env.db, `SELECT COUNT(*) FROM scoped_event_receipts`)
	conflict := map[string]any{"title": "replay save", "content": "changed payload body", "type": "pattern", "project": "proj", "event_key": "evt-replay-save"}
	if res, text := callHTTPTool(t, clientA, "mnemos_save", conflict); !res.IsError {
		t.Fatalf("same event_key changed payload accepted: %s", text)
	}
	if countSQL(t, env.db, `SELECT COUNT(*) FROM observations`) != obsBefore || countSQL(t, env.db, `SELECT COUNT(*) FROM scoped_event_receipts`) != receiptsBefore {
		t.Fatal("event_key conflict changed stored rows or receipts")
	}

	correctArgs := map[string]any{"title": "replay correction", "tried": "old", "wrong_because": "broken", "fix": "new", "project": "proj", "event_key": "evt-replay-correct"}
	corrFirst := mustHTTPToolJSON(t, clientA, "mnemos_correct", correctArgs)
	corrReplay := mustHTTPToolJSON(t, clientA, "mnemos_correct", correctArgs)
	if corrFirst["replayed"] != false || corrFirst["deduped"] != false || corrReplay["replayed"] != true || corrReplay["deduped"] != false || corrReplay["id"] != corrFirst["id"] {
		t.Fatalf("correct replay semantics wrong: first=%v replay=%v", corrFirst, corrReplay)
	}
	convArgs := map[string]any{"title": "replay convention", "rule": "always replay twice", "project": "proj", "event_key": "evt-replay-conv"}
	convFirst := mustHTTPToolJSON(t, clientA, "mnemos_convention", convArgs)
	convReplay := mustHTTPToolJSON(t, clientA, "mnemos_convention", convArgs)
	if convFirst["replayed"] != false || convFirst["deduped"] != false || convReplay["replayed"] != true || convReplay["deduped"] != false || convReplay["id"] != convFirst["id"] {
		t.Fatalf("convention replay semantics wrong: first=%v replay=%v", convFirst, convReplay)
	}

	// Receipt uniqueness stays per fixed Bot subject.
	sharedKeyArgs := map[string]any{"title": "cross bot key", "content": "cross bot key body", "type": "pattern", "project": "proj", "event_key": "evt-cross-bot-key"}
	a := mustHTTPToolJSON(t, clientA, "mnemos_save", sharedKeyArgs)
	b := mustHTTPToolJSON(t, clientB, "mnemos_save", sharedKeyArgs)
	if a["id"] == b["id"] || a["replayed"] != false || b["replayed"] != false {
		t.Fatalf("cross-bot event key not isolated: A=%v B=%v", a, b)
	}
	if aRetry := mustHTTPToolJSON(t, clientA, "mnemos_save", sharedKeyArgs); aRetry["id"] != a["id"] || aRetry["replayed"] != true {
		t.Fatalf("A retry wrong: %v", aRetry)
	}
	if bRetry := mustHTTPToolJSON(t, clientB, "mnemos_save", sharedKeyArgs); bRetry["id"] != b["id"] || bRetry["replayed"] != true {
		t.Fatalf("B retry wrong: %v", bRetry)
	}
}

func TestHTTPServerDynamicAgentRoutingAndAllowlistCompatibility(t *testing.T) {
	dynamic := newHTTPTestEnv(t, nil, time.Minute)
	health := httpHealthz(t, dynamic.ts.URL)
	if health["status"] != "ok" || health["database"] != "ok" || health["routing_mode"] != "dynamic" || health["registered_identities"] != float64(0) {
		t.Fatalf("dynamic healthz=%v", health)
	}

	newBot := dynamic.connect("new-bot-18")
	if _, err := newBot.ListTools(context.Background(), nil); err != nil {
		t.Fatalf("dynamic tools/list: %v", err)
	}
	saved := mustHTTPToolJSON(t, newBot, "mnemos_save", map[string]any{"title": "dynamic bot save", "content": "dynamic bot body", "type": "pattern", "project": "proj"})
	if saved["replayed"] != false {
		t.Fatalf("dynamic save=%v", saved)
	}
	if n := countSQL(t, dynamic.db, `SELECT COUNT(*) FROM observations WHERE agent_id='new-bot-18'`); n != 1 {
		t.Fatalf("dynamic identity rows=%d want 1", n)
	}
	health = httpHealthz(t, dynamic.ts.URL)
	if health["routing_mode"] != "dynamic" || health["registered_identities"] != float64(1) {
		t.Fatalf("dynamic healthz after load=%v", health)
	}

	// Concurrent first requests for one new identity share one lazily loaded handler.
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			transport := &mcpsdk.StreamableClientTransport{Endpoint: dynamic.ts.URL + "/mcp/concurrent-new-bot", DisableStandaloneSSE: true}
			client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "dynamic-concurrent", Version: "0"}, nil)
			cs, err := client.Connect(context.Background(), transport, &mcpsdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
			if err != nil {
				errs <- err
				return
			}
			defer cs.Close()
			res, callErr := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: map[string]any{
				"title": fmt.Sprintf("concurrent new %d", i), "content": fmt.Sprintf("concurrent body %d", i),
				"type": "pattern", "project": "proj", "event_key": fmt.Sprintf("evt-dyn-%d", i),
			}})
			if callErr != nil || res.IsError {
				errs <- fmt.Errorf("save %d err=%v res=%+v", i, callErr, res)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	health = httpHealthz(t, dynamic.ts.URL)
	if health["registered_identities"] != float64(2) {
		t.Fatalf("dynamic identities after concurrent load=%v", health)
	}

	invalidPaths := []string{
		"/mcp", "/mcp/", "/mcp/default", "/mcp/New-Bot-18", "/mcp/new/bot", "/mcp/new.bot",
		"/mcp/new-bot-18/extra", "/mcp/-bad", "/mcp/_bad", "/other",
	}
	for _, path := range invalidPaths {
		req, err := http.NewRequest(http.MethodPost, dynamic.ts.URL+path, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Errorf("dynamic invalid path %q status=%d want 404", path, resp.StatusCode)
		}
	}

	allow := newHTTPTestEnv(t, []string{httpAgentA}, time.Minute)
	allowHealth := httpHealthz(t, allow.ts.URL)
	if allowHealth["routing_mode"] != "allowlist" || allowHealth["registered_identities"] != float64(1) {
		t.Fatalf("allowlist healthz=%v", allowHealth)
	}
	req, err := http.NewRequest(http.MethodPost, allow.ts.URL+"/mcp/new-bot-18", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("allowlist accepted unlisted identity: status=%d", resp.StatusCode)
	}
	// An allowlisted identity still works.
	allowClient := allow.connect(httpAgentA)
	if _, err := allowClient.ListTools(context.Background(), nil); err != nil {
		t.Fatalf("allowlisted tools/list: %v", err)
	}
}

func TestHTTPServerFixedModeRequiresExplicitProjectAndWorkspaceException(t *testing.T) {
	env := newHTTPTestEnvWithProfile(t, "maintenance", []string{httpAgentA}, time.Minute)
	env.base.DefaultProject = "server-start-dir"
	env.startServer([]string{httpAgentA})
	client := env.connect(httpAgentA)

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"mnemos_save", map[string]any{"title": "no project", "content": "x", "type": "pattern"}},
		{"mnemos_correct", map[string]any{"title": "no project", "tried": "a", "wrong_because": "b", "fix": "c"}},
		{"mnemos_convention", map[string]any{"title": "no project", "rule": "r"}},
		{"mnemos_search", map[string]any{"query": "x"}},
		{"mnemos_context", map[string]any{"query": "x"}},
		{"mnemos_premortem", map[string]any{"plan": "x"}},
		{"mnemos_touch", map[string]any{"path": "main.go"}},
		{"mnemos_session_start", map[string]any{"goal": "g"}},
		{"mnemos_get_many", map[string]any{"ids": []string{"missing"}}},
		{"mnemos_neighborhood", map[string]any{"id": "missing"}},
	} {
		res, text := callHTTPTool(t, client, tc.tool, tc.args)
		if !res.IsError {
			t.Fatalf("%s without explicit project accepted in HTTP mode: %s", tc.tool, text)
		}
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`); n != 0 {
		t.Fatalf("omitted-project HTTP calls wrote observations: %d", n)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("omitted-project HTTP calls wrote sessions: %d", n)
	}

	saved := mustHTTPToolJSON(t, client, "mnemos_save", map[string]any{
		"title": "explicit project", "content": "explicit body", "type": "pattern", "project": "explicit-proj",
	})
	if saved["id"] == "" {
		t.Fatal("explicit-project save returned no id")
	}

	// Existing continuity workspace binding remains the allowed project source.
	root := t.TempDir()
	started := mustHTTPToolJSON(t, client, "mnemos_session_start", map[string]any{
		"continuity": map[string]any{
			"protocol_version": 1, "cwd": root, "workspace_root": root,
			"harness_kind": "test", "start_key": "workspace-project-exception",
		},
	})
	if started["project"] != filepath.Base(root) || started["agent_id"] != httpAgentA {
		t.Fatalf("continuity workspace project resolution wrong: %v root=%s", started, root)
	}

	// Reconnect can close its own session by verified session_id, but an
	// explicit mismatched project is rejected.
	sessID := started["session_id"].(string)
	reconnect := env.connect(httpAgentA)
	mismatch := mustHTTPToolError(t, reconnect, "mnemos_session_end", map[string]any{
		"session_id": sessID, "project": "not-" + filepath.Base(root), "summary": "wrong",
	})
	if !strings.Contains(mismatch, "session_not_owned") {
		t.Fatalf("mismatched session_end error=%s", mismatch)
	}
	if open, err := env.sessions.Get(context.Background(), sessID); err != nil || open.EndedAt != nil {
		t.Fatalf("mismatched session_end mutated session: %+v err=%v", open, err)
	}
	if res, text := callHTTPTool(t, reconnect, "mnemos_session_end", map[string]any{"session_id": sessID, "project": filepath.Base(root), "summary": "reconnected"}); res.IsError {
		t.Fatalf("reconnect explicit-project close failed: %s", text)
	}
	closed, err := env.sessions.Get(context.Background(), sessID)
	if err != nil || closed.EndedAt == nil {
		t.Fatalf("reconnect explicit-project close failed: %+v err=%v", closed, err)
	}
}
