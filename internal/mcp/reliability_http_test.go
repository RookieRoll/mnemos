package mcp_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

// openReliabilityDB opens an isolated SQLite temp DB, or a random schema on the
// authorized PG 16 temp database when MNEMOS_PG_TEST_DSN is set. Every schema
// is dropped in cleanup so no state survives the test.
func openReliabilityDB(t *testing.T) (*storage.DB, string) {
	t.Helper()
	ctx := context.Background()
	dsn := strings.TrimSpace(os.Getenv("MNEMOS_PG_TEST_DSN"))
	if dsn == "" {
		db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "reliability-http.db"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db, "sqlite"
	}
	buf := make([]byte, 6)
	_, _ = rand.Read(buf)
	schema := "mcp_rel_" + hex.EncodeToString(buf)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open pg admin: %v", err)
	}
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatalf("create pg schema: %v", err)
	}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_ = admin.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil || u.Scheme == "" {
		t.Fatalf("parse pg dsn: %v", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := storage.OpenConfigured(ctx, storage.Options{
		Driver: "postgres", DSN: u.String(),
		MaxOpenConns: 8, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("open pg schema %s: %v", schema, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db, "postgres"
}

func newReliabilityHTTPEnv(t *testing.T, allowed []string) (*httpTestEnv, string) {
	t.Helper()
	return newReliabilityHTTPEnvWithVerification(t, allowed, memory.VerificationConfig{})
}

func newReliabilityHTTPEnvWithVerification(t *testing.T, allowed []string, ver memory.VerificationConfig) (*httpTestEnv, string) {
	t.Helper()
	db, backend := openReliabilityDB(t)
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{
		Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches(),
	})
	flow := continuityflow.New(continuityflow.Config{
		Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
	})
	e := &httpTestEnv{
		t: t, db: db, sessions: sessions, timeout: time.Minute,
		base: mcp.Config{
			Flow: flow, Name: "mnemos", Profile: "core", Version: "test-http",
			Memory: memory.NewService(memory.Config{Store: db.Observations(), Verification: ver}), Sessions: sessions,
			Skills: skl, Touches: db.Touches(), Prewarm: pw,
			Cues:   memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
	e.startServer(allowed)
	t.Cleanup(func() {
		if e.ts != nil {
			e.ts.Close()
		}
	})
	return e, backend
}

func toolJSON(t *testing.T, cs *mcpsdk.ClientSession, name string, args map[string]any) map[string]any {
	t.Helper()
	return mustHTTPToolJSON(t, cs, name, args)
}

func toolErrorText(t *testing.T, cs *mcpsdk.ClientSession, name string, args map[string]any) string {
	t.Helper()
	return mustHTTPToolError(t, cs, name, args)
}

func fixedHealthzWriteStats(t *testing.T, env *httpTestEnv) (map[string]any, string) {
	t.Helper()
	resp, err := http.Get(env.ts.URL + "/healthz")
	if err != nil {
		t.Fatalf("healthz: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read healthz: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", resp.StatusCode, raw)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode healthz %s: %v", raw, err)
	}
	ws, ok := body["write_stats"].(map[string]any)
	if !ok {
		t.Fatalf("healthz missing write_stats: %s", raw)
	}
	return ws, string(raw)
}

func assertReceipt(t *testing.T, got map[string]any, wantID, wantProject, wantAgent, wantResult string, wantDedup, wantReplay bool) {
	t.Helper()
	if got["id"] != wantID || got["effective_id"] != wantID {
		t.Fatalf("receipt identity=%v want id=%s", got, wantID)
	}
	if got["project"] != wantProject || got["agent_id"] != wantAgent {
		t.Fatalf("receipt scope project=%v agent=%v want %s/%s", got["project"], got["agent_id"], wantProject, wantAgent)
	}
	if got["result"] != wantResult || got["deduped"] != wantDedup || got["replayed"] != wantReplay {
		t.Fatalf("receipt outcome=%v want result=%s dedup=%v replay=%v", got, wantResult, wantDedup, wantReplay)
	}
}

func TestHTTPWriteReliabilityThreeEntriesReceiptsReplayConflictAndStats(t *testing.T) {
	env, backend := newReliabilityHTTPEnv(t, []string{httpAgentA, httpAgentB})
	t.Logf("backend=%s", backend)
	a := env.connect(httpAgentA)
	b := env.connect(httpAgentB)
	const secret = "SECRET-CONTENT-4d83-never-in-stats"
	const saveKey = "evt-secret-raw-key-7a0b"

	// 1. New save, same-key replay, same-key changed payload conflict.
	s1 := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "write reliability save", "content": secret, "type": "pattern",
		"project": "proj", "importance": 7, "event_key": saveKey,
	})
	savedID, _ := s1["id"].(string)
	if savedID == "" {
		t.Fatalf("save missing id: %v", s1)
	}
	assertReceipt(t, s1, savedID, "proj", httpAgentA, "new", false, false)

	s2 := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "write reliability save", "content": secret, "type": "pattern",
		"project": "proj", "importance": 7, "event_key": saveKey,
	})
	assertReceipt(t, s2, savedID, "proj", httpAgentA, "replayed", false, true)

	conflictText := toolErrorText(t, a, "mnemos_save", map[string]any{
		"title": "write reliability save", "content": secret + "-changed", "type": "pattern",
		"project": "proj", "importance": 7, "event_key": saveKey,
	})
	if !strings.Contains(strings.ToLower(conflictText), "conflict") {
		t.Fatalf("same-key changed payload did not conflict: %s", conflictText)
	}

	// 2. Exact dedup with a different key keeps the original effective id.
	s3 := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "write reliability save", "content": secret, "type": "pattern",
		"project": "proj", "importance": 7, "event_key": "evt-save-dedup",
	})
	assertReceipt(t, s3, savedID, "proj", httpAgentA, "deduped", true, false)

	// 3. Event keys are scoped by project and subject: same key/content in
	// another project or another Bot creates an independent row and identity.
	other := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "write reliability save", "content": secret, "type": "pattern",
		"project": "other-proj", "importance": 7, "event_key": saveKey,
	})
	otherID, _ := other["id"].(string)
	if otherID == "" || otherID == savedID {
		t.Fatalf("project-scoped event key reused identity: %v", other)
	}
	assertReceipt(t, other, otherID, "other-proj", httpAgentA, "new", false, false)

	otherBot := toolJSON(t, b, "mnemos_save", map[string]any{
		"title": "write reliability bot b", "content": "SECRET-B-CONTENT-91aa", "type": "pattern",
		"project": "proj", "importance": 7, "event_key": saveKey,
	})
	otherBotID, _ := otherBot["id"].(string)
	if otherBotID == "" || otherBotID == savedID {
		t.Fatalf("subject-scoped event key reused identity: %v", otherBot)
	}
	assertReceipt(t, otherBot, otherBotID, "proj", httpAgentB, "new", false, false)

	// 4. correct: new -> replay -> same-key conflict.
	c1 := toolJSON(t, a, "mnemos_correct", map[string]any{
		"title": "write reliability correct", "tried": "retry", "wrong_because": "stale lock",
		"fix": "reload lock", "project": "proj", "event_key": "evt-correct-key",
	})
	correctID, _ := c1["id"].(string)
	assertReceipt(t, c1, correctID, "proj", httpAgentA, "new", false, false)
	c2 := toolJSON(t, a, "mnemos_correct", map[string]any{
		"title": "write reliability correct", "tried": "retry", "wrong_because": "stale lock",
		"fix": "reload lock", "project": "proj", "event_key": "evt-correct-key",
	})
	assertReceipt(t, c2, correctID, "proj", httpAgentA, "replayed", false, true)
	cErr := toolErrorText(t, a, "mnemos_correct", map[string]any{
		"title": "write reliability correct", "tried": "retry", "wrong_because": "stale lock",
		"fix": "different fix", "project": "proj", "event_key": "evt-correct-key",
	})
	if !strings.Contains(strings.ToLower(cErr), "conflict") {
		t.Fatalf("correct same-key changed payload did not conflict: %s", cErr)
	}

	// 5. convention: new -> replay.
	v1 := toolJSON(t, a, "mnemos_convention", map[string]any{
		"title": "write reliability convention", "rule": "always wrap errors with %w",
		"rationale": "preserve chain", "project": "proj", "event_key": "evt-conv-key",
	})
	convID, _ := v1["id"].(string)
	assertReceipt(t, v1, convID, "proj", httpAgentA, "new", false, false)
	v2 := toolJSON(t, a, "mnemos_convention", map[string]any{
		"title": "write reliability convention", "rule": "always wrap errors with %w",
		"rationale": "preserve chain", "project": "proj", "event_key": "evt-conv-key",
	})
	assertReceipt(t, v2, convID, "proj", httpAgentA, "replayed", false, true)

	// 6. Sanitized low-cardinality stats: exact outcome counts, no content or
	// raw event keys anywhere in the serialized stats document.
	ws, statsText := fixedHealthzWriteStats(t, env)
	if strings.Contains(statsText, secret) || strings.Contains(statsText, saveKey) ||
		strings.Contains(statsText, "evt-correct-key") || strings.Contains(statsText, "evt-conv-key") ||
		strings.Contains(statsText, "SECRET-B-CONTENT") {
		t.Fatalf("stats leaked content or raw event keys: %s", statsText)
	}
	nums := map[string]float64{}
	for k, v := range ws {
		if f, ok := v.(float64); ok {
			nums[k] = f
		}
	}
	want := map[string]float64{
		"requests": 11, "new": 5, "deduped": 1, "replayed": 3,
		"rejected": 0, "conflict": 2, "commit_unknown": 0,
		"commit_succeeded": 9, "response_serialized": 9, "response_serialize_failed": 0,
		"response_send_ok": 0, "response_send_failed": 0, "response_send_unknown": 9,
		"response_host_confirmed": 0, "response_host_unknown": 9,
		"response_ok": 0, "response_failed": 0,
		"publication_requests": 0, "publication_submitted": 0, "publication_rejected": 0,
		"publication_replayed": 0, "publication_unknown": 0,
	}
	for k, w := range want {
		if nums[k] != w {
			t.Fatalf("write_stats[%s]=%v want %v (all=%v)", k, nums[k], w, ws)
		}
	}
	if len(nums) != len(want)+1 || ws["latency_micros"] == nil {
		t.Fatalf("write_stats has unexpected numeric dimensions: %v", ws)
	}
	buckets, ok := ws["latency_buckets"].(map[string]any)
	if !ok || len(buckets) != 5 {
		t.Fatalf("write_stats latency_buckets low-cardinality shape wrong: %v", ws["latency_buckets"])
	}
	for _, key := range []string{"project", "agent_id", "event_key", "content", "action_context", "session_id"} {
		if _, exists := ws[key]; exists {
			t.Fatalf("write_stats must not expose %s: %v", key, ws)
		}
	}
}

func TestHTTPWriteReliabilityIsolationSessionPrecommitAndLostResponseRetry(t *testing.T) {
	env, backend := newReliabilityHTTPEnv(t, []string{httpAgentA, httpAgentB})
	t.Logf("backend=%s", backend)
	a := env.connect(httpAgentA)
	b := env.connect(httpAgentB)

	// Session consistency for fixed identity + project.
	startA := toolJSON(t, a, "mnemos_session_start", map[string]any{"project": "proj", "goal": "reliability session"})
	sessA, _ := startA["session_id"].(string)
	if sessA == "" {
		t.Fatalf("session_start missing session_id: %v", startA)
	}
	withSess := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "session bound write", "content": "session bound content", "type": "pattern",
		"project": "proj", "session_id": sessA, "event_key": "evt-session-bound",
	})
	if withSess["project"] != "proj" || withSess["agent_id"] != httpAgentA || withSess["result"] != "new" {
		t.Fatalf("valid session write receipt=%v", withSess)
	}
	startB := toolJSON(t, b, "mnemos_session_start", map[string]any{"project": "proj", "goal": "other bot session"})
	sessB, _ := startB["session_id"].(string)
	if sessB == "" {
		t.Fatalf("session_start B missing session_id: %v", startB)
	}
	// A cannot use B's session or its own session with a different project.
	for _, args := range []map[string]any{
		{"title": "cross session", "content": "cross session content", "type": "pattern", "project": "proj", "session_id": sessB, "event_key": "evt-cross-session"},
		{"title": "cross project session", "content": "cross project session", "type": "pattern", "project": "other", "session_id": sessA, "event_key": "evt-cross-project"},
		{"title": "wrong identity", "content": "wrong identity content", "type": "pattern", "project": "proj", "agent_id": httpAgentB, "event_key": "evt-wrong-identity"},
		{"title": "missing project", "content": "missing project content", "type": "pattern", "event_key": "evt-missing-project"},
	} {
		text := toolErrorText(t, a, "mnemos_save", args)
		if text == "" {
			t.Fatalf("isolation case unexpectedly succeeded: %v", args)
		}
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE agent_id=? AND (title LIKE 'cross%' OR title IN ('wrong identity','missing project'))`, httpAgentB); n != 0 {
		t.Fatalf("cross-agent isolation wrote %d rows", n)
	}

	// Pre-commit validation failure: rejected, no row and no receipt left.
	before := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='precommit reject'`)
	if text := toolErrorText(t, a, "mnemos_save", map[string]any{
		"title": "precommit reject", "content": "precommit rejection body", "type": "pattern",
		"project": "proj", "importance": 11, "event_key": "evt-precommit",
	}); !strings.Contains(text, "importance") {
		t.Fatalf("pre-commit rejection error unexpected: %s", text)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='precommit reject'`); n != before {
		t.Fatalf("pre-commit failure wrote row: before=%d after=%d", before, n)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM scoped_event_receipts WHERE event_key='evt-precommit'`); n != 0 {
		t.Fatalf("pre-commit failure left receipt: %d", n)
	}
	// Retry of an uncommitted request is a first write (not a replay).
	first := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "precommit reject", "content": "precommit rejection body", "type": "pattern",
		"project": "proj", "importance": 5, "event_key": "evt-precommit",
	})
	if first["result"] != "new" || first["replayed"] != false {
		t.Fatalf("uncommitted retry was not a first write: %v", first)
	}

	// Committed-then-lost-response: commit through the shared service without
	// assembling an HTTP response, then retry over fixed HTTP with same key and
	// payload; it must replay the original effective id, never duplicate.
	lostCtx := access.WithFixedScope(context.Background(), httpAgentA, "proj")
	lostRes, err := env.base.Memory.Save(lostCtx, memory.SaveInput{
		Title: "lost response write", Content: "lost response body", Type: memory.TypePattern,
		Project: "proj", Importance: 6, EventKey: "evt-lost-response",
		Evidence: []memory.EvidenceReference{},
	})
	if err != nil {
		t.Fatalf("simulate committed lost response: %v", err)
	}
	lostID := lostRes.Observation.ID
	retry := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "lost response write", "content": "lost response body", "type": "pattern",
		"project": "proj", "importance": 6, "event_key": "evt-lost-response",
	})
	assertReceipt(t, retry, lostID, "proj", httpAgentA, "replayed", false, true)
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='lost response write'`); n != 1 {
		t.Fatalf("lost-response retry duplicated rows: %d", n)
	}

	// The response counters distinguish response handling from transaction
	// commit: the direct service save above committed but never delivered an
	// HTTP response.
	ws, _ := fixedHealthzWriteStats(t, env)
	if ws["commit_succeeded"].(float64) != 4 || ws["response_serialized"].(float64) != 3 ||
		ws["response_send_unknown"].(float64) != 3 || ws["response_host_unknown"].(float64) != 3 ||
		ws["response_ok"].(float64) != 0 {
		t.Fatalf("commit vs response counters not distinct: %v", ws)
	}
	if ws["requests"].(float64) != 9 || ws["rejected"].(float64) != 5 || ws["conflict"].(float64) != 0 {
		t.Fatalf("pre-commit rejection counters wrong: %v", ws)
	}
}

func TestHTTPWriteReliabilityConcurrentSameKeyReplayAndConflict(t *testing.T) {
	env, backend := newReliabilityHTTPEnv(t, []string{httpAgentA})
	t.Logf("backend=%s", backend)
	const workers = 6
	clients := make([]*mcpsdk.ClientSession, workers)
	for i := range clients {
		clients[i] = env.connect(httpAgentA)
	}
	args := map[string]any{
		"title": "concurrent same key", "content": "concurrent same key body", "type": "pattern",
		"project": "proj", "importance": 6, "event_key": "evt-concurrent-same",
	}
	type outcome struct {
		res map[string]any
		err string
	}
	results := make(chan outcome, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(cs *mcpsdk.ClientSession) {
			defer wg.Done()
			res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: args})
			if err != nil {
				results <- outcome{err: err.Error()}
				return
			}
			text := ""
			if len(res.Content) > 0 {
				if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
					text = tc.Text
				}
			}
			if res.IsError {
				results <- outcome{err: text}
				return
			}
			var out map[string]any
			if err := json.Unmarshal([]byte(text), &out); err != nil {
				results <- outcome{err: "decode: " + err.Error()}
				return
			}
			results <- outcome{res: out}
		}(clients[i])
	}
	wg.Wait()
	close(results)
	var id string
	newCount, replayCount := 0, 0
	for o := range results {
		if o.err != "" || o.res == nil {
			t.Fatalf("concurrent same-key call failed: %s", o.err)
		}
		if id == "" {
			id, _ = o.res["id"].(string)
		}
		if o.res["id"] != id || o.res["effective_id"] != id {
			t.Fatalf("concurrent replay returned different id: %v want %s", o.res, id)
		}
		switch o.res["result"] {
		case "new":
			newCount++
		case "replayed":
			replayCount++
		default:
			t.Fatalf("unexpected concurrent result: %v", o.res)
		}
	}
	if newCount != 1 || replayCount != workers-1 {
		t.Fatalf("concurrent same-key outcomes new=%d replay=%d", newCount, replayCount)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='concurrent same key'`); n != 1 {
		t.Fatalf("concurrent same-key wrote %d rows", n)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM scoped_event_receipts WHERE event_key='evt-concurrent-same'`); n != 1 {
		t.Fatalf("concurrent same-key receipts=%d", n)
	}

	// Concurrent same key with different payloads: exactly one commits and the
	// other conflicts; never two rows.
	argsConflictA := map[string]any{
		"title": "concurrent conflict", "content": "concurrent conflict body A", "type": "pattern",
		"project": "proj", "importance": 6, "event_key": "evt-concurrent-conflict",
	}
	argsConflictB := map[string]any{
		"title": "concurrent conflict", "content": "concurrent conflict body B", "type": "pattern",
		"project": "proj", "importance": 6, "event_key": "evt-concurrent-conflict",
	}
	conflictResults := make(chan outcome, 2)
	for i, payload := range []map[string]any{argsConflictA, argsConflictB} {
		wg.Add(1)
		go func(cs *mcpsdk.ClientSession, p map[string]any) {
			defer wg.Done()
			res, err := cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: p})
			if err != nil {
				conflictResults <- outcome{err: err.Error()}
				return
			}
			text := ""
			if len(res.Content) > 0 {
				if tc, ok := res.Content[0].(*mcpsdk.TextContent); ok {
					text = tc.Text
				}
			}
			if res.IsError {
				conflictResults <- outcome{err: text}
				return
			}
			var out map[string]any
			_ = json.Unmarshal([]byte(text), &out)
			conflictResults <- outcome{res: out}
		}(clients[i], payload)
	}
	wg.Wait()
	close(conflictResults)
	success, conflict := 0, 0
	for o := range conflictResults {
		if o.res != nil {
			success++
		} else if strings.Contains(strings.ToLower(o.err), "conflict") {
			conflict++
		} else {
			t.Fatalf("unexpected concurrent conflict outcome: %+v", o)
		}
	}
	if success != 1 || conflict != 1 {
		t.Fatalf("concurrent different payload success=%d conflict=%d", success, conflict)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='concurrent conflict'`); n != 1 {
		t.Fatalf("concurrent conflict wrote %d rows", n)
	}

	ws, _ := fixedHealthzWriteStats(t, env)
	if ws["new"].(float64) != 2 || ws["replayed"].(float64) != workers-1 || ws["conflict"].(float64) != 1 {
		t.Fatalf("concurrent stats wrong: %v", ws)
	}
	if ws["commit_succeeded"].(float64) != workers+1 || ws["response_serialized"].(float64) != workers+1 ||
		ws["response_send_unknown"].(float64) != workers+1 || ws["response_ok"].(float64) != 0 {
		t.Fatalf("concurrent commit/response stats wrong: %v", ws)
	}
}

func TestHTTPWriteReliabilitySkillContractProvenanceAndWriteVsSharing(t *testing.T) {
	ver := memory.VerificationConfig{
		Enabled: true, RequireForNewSharing: true,
		Reviewers: map[string][]string{"proj": {"reviewer-1"}},
	}
	env, backend := newReliabilityHTTPEnvWithVerification(t, []string{httpAgentA, httpAgentB}, ver)
	t.Logf("backend=%s", backend)
	a := env.connect(httpAgentA)
	b := env.connect(httpAgentB)

	// Omitted provenance must be author-private agent_inference/curated; a
	// successful write receipt is not sharing.
	saved := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "skill contract private inference", "content": "skillcontracttoken private body",
		"type": "pattern", "project": "proj", "importance": 7, "event_key": "evt-skill-contract",
	})
	id, _ := saved["id"].(string)
	assertReceipt(t, saved, id, "proj", httpAgentA, "new", false, false)
	if saved["source_kind"] != "agent_inference" || saved["trust_tier"] != "curated" {
		t.Fatalf("omitted provenance receipt=%v want agent_inference/curated", saved)
	}
	sharedSearch := toolJSON(t, b, "mnemos_search", map[string]any{"query": "skillcontracttoken", "project": "proj", "limit": 10})
	if hits, _ := sharedSearch["results"].([]any); len(hits) != 0 {
		t.Fatalf("unverified write was already shared: %v", sharedSearch)
	}

	// Only a trusted same-project independent approve with a matching content
	// hash promotes shared visibility; write success still only means stored.
	reviewCtx := access.WithFixedScope(context.Background(), "reviewer-1", "proj")
	approved, err := env.base.Memory.VerifyObservation(reviewCtx, memory.VerifyInput{
		ObservationID: id, Project: "proj", ReviewerID: "reviewer-1",
		Decision: memory.VerificationApprove, EventKey: "evt-skill-contract-approve", ExpectedRevision: 0,
	})
	if err != nil || approved.Event == nil || !approved.Event.Trusted {
		t.Fatalf("trusted approve failed: %+v err=%v", approved, err)
	}
	sharedSearch = toolJSON(t, b, "mnemos_search", map[string]any{"query": "skillcontracttoken", "project": "proj", "limit": 10})
	hits, _ := sharedSearch["results"].([]any)
	if len(hits) != 1 {
		t.Fatalf("approved inference not shared: %v", sharedSearch)
	}
	hit := hits[0].(map[string]any)
	if hit["id"] != id || hit["agent_id"] != httpAgentA || hit["source_kind"] != "agent_inference" ||
		hit["trust_tier"] != "curated" || hit["verification_status"] != "approved" || hit["verified_by"] != "reviewer-1" {
		t.Fatalf("shared hit metadata=%v", hit)
	}
	// Revoke blocks sharing immediately; replay of the original write remains a
	// deterministic replay receipt, never a re-share.
	if _, err := env.base.Memory.VerifyObservation(reviewCtx, memory.VerifyInput{
		ObservationID: id, Project: "proj", ReviewerID: "reviewer-1",
		Decision: memory.VerificationRevoke, EventKey: "evt-skill-contract-revoke",
		ExpectedRevision: approved.Event.Revision,
	}); err != nil {
		t.Fatal(err)
	}
	sharedSearch = toolJSON(t, b, "mnemos_search", map[string]any{"query": "skillcontracttoken", "project": "proj", "limit": 10})
	if revHits, _ := sharedSearch["results"].([]any); len(revHits) != 0 {
		t.Fatalf("revoked approval still shared: %v", sharedSearch)
	}
	replay := toolJSON(t, a, "mnemos_save", map[string]any{
		"title": "skill contract private inference", "content": "skillcontracttoken private body",
		"type": "pattern", "project": "proj", "importance": 7, "event_key": "evt-skill-contract",
	})
	assertReceipt(t, replay, id, "proj", httpAgentA, "replayed", false, true)
	if replay["source_kind"] != "agent_inference" || replay["trust_tier"] != "curated" {
		t.Fatalf("replay rewrote provenance: %v", replay)
	}
}

// dropWriteResponseTransport lets one matching tools/call reach the server
// (and commit) but drops the response before the client can read it.
type dropWriteResponseTransport struct {
	base interface {
		RoundTrip(*http.Request) (*http.Response, error)
	}
	mu      sync.Mutex
	dropped bool
}

func (d *dropWriteResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.Body != nil {
		body, err := io.ReadAll(req.Body)
		_ = req.Body.Close()
		if err == nil {
			req.Body = io.NopCloser(bytes.NewReader(body))
			d.mu.Lock()
			match := !d.dropped && bytes.Contains(body, []byte("mnemos_save")) && bytes.Contains(body, []byte("evt-disconnect-drop"))
			if match {
				d.dropped = true
			}
			d.mu.Unlock()
			if match {
				resp, err := d.base.RoundTrip(req)
				if err != nil {
					return nil, err
				}
				if resp.Body != nil {
					_ = resp.Body.Close()
				}
				return nil, io.ErrUnexpectedEOF
			}
		}
	}
	return d.base.RoundTrip(req)
}

func TestHTTPWriteDisconnectAfterCommitAndSameKeyRecovery(t *testing.T) {
	env, backend := newReliabilityHTTPEnv(t, []string{httpAgentA})
	t.Logf("backend=%s", backend)
	args := map[string]any{
		"title": "disconnect after commit", "content": "disconnect after commit body", "type": "pattern",
		"project": "proj", "importance": 6, "event_key": "evt-disconnect-drop",
	}
	dropper := &dropWriteResponseTransport{base: http.DefaultTransport}
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "drop-client", Version: "0"}, nil)
	cs, err := client.Connect(context.Background(), &mcpsdk.StreamableClientTransport{
		Endpoint:             env.ts.URL + "/mcp/" + httpAgentA,
		HTTPClient:           &http.Client{Transport: dropper},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, &mcpsdk.ClientSessionOptions{ProtocolVersion: "2025-11-25"})
	if err != nil {
		t.Fatalf("connect drop client: %v", err)
	}
	_, _ = cs.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: "mnemos_save", Arguments: args})
	_ = cs.Close()
	dropper.mu.Lock()
	dropped := dropper.dropped
	dropper.mu.Unlock()
	if !dropped {
		t.Fatal("disconnect test never dropped the write response")
	}
	// The server may still have committed the dropped request; retrying with
	// the same key/payload on a fresh connection must recover that exact ID
	// without duplicating the row or reporting transport/host success.
	var storedID string
	if err := env.db.SQL().QueryRowContext(context.Background(), `SELECT id FROM observations WHERE title='disconnect after commit'`).Scan(&storedID); err != nil || storedID == "" {
		t.Fatalf("dropped write did not commit for recovery: id=%q err=%v", storedID, err)
	}
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='disconnect after commit'`); n != 1 {
		t.Fatalf("dropped write created %d rows", n)
	}
	recovered := env.connect(httpAgentA)
	retry := toolJSON(t, recovered, "mnemos_save", args)
	assertReceipt(t, retry, storedID, "proj", httpAgentA, "replayed", false, true)
	if n := countSQL(t, env.db, `SELECT COUNT(*) FROM observations WHERE title='disconnect after commit'`); n != 1 {
		t.Fatalf("same-key recovery duplicated rows: %d", n)
	}
	ws, _ := fixedHealthzWriteStats(t, env)
	if ws["response_ok"].(float64) != 0 || ws["response_send_ok"].(float64) != 0 ||
		ws["response_host_confirmed"].(float64) != 0 || ws["response_serialized"].(float64) < 2 ||
		ws["response_send_unknown"].(float64) < 2 || ws["response_host_unknown"].(float64) < 2 {
		t.Fatalf("disconnect response accounting claimed success: %v", ws)
	}
}
