package mcp_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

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

func newFixedScopeHTTPEnv(t *testing.T) (*httpTestEnv, *memory.Service) {
	t.Helper()
	db, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "fixed-scope.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	mem := memory.NewService(memory.Config{
		Store: db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{
			Enabled: true, Approvers: map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}},
		},
	})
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
			Flow: flow, Name: "mnemos", Profile: "maintenance", Version: "test-scope",
			FixedAgentID: "dev-pi", FixedHTTP: true, DefaultProject: "proj-a",
			Memory: mem, Sessions: sessions, Skills: skl, Touches: db.Touches(), Prewarm: pw,
			Cues:   memory.NewCueService(memory.CueConfig{Store: db.Cues()}),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		},
	}
	e.startServer([]string{"dev-pi", "reviewer"})
	t.Cleanup(func() {
		if e.ts != nil {
			e.ts.Close()
		}
	})
	return e, mem
}

func mustToolError(t *testing.T, res *toolResultLike) {
	t.Helper()
}

type toolResultLike struct{}

func TestFixedHTTPOldAndNewScopePaths(t *testing.T) {
	env, mem := newFixedScopeHTTPEnv(t)
	client := env.connect("dev-pi")
	ctx := context.Background()
	// Prepare a verified formal project record and approved global grant for audience dev-pi on proj-a.
	ctxA := access.WithFixedScope(ctx, "dev-pi", "proj-a")
	projectRec, err := mem.Save(ctxA, memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "global formal", Content: "scopeword global formal", Type: memory.TypeConvention,
		SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
	if _, err := mem.VerifyObservation(ctxReview, memory.VerifyInput{
		ObservationID: projectRec.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "v1", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	grant, _, err := mem.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
		ObservationID: projectRec.Observation.ID, Project: "proj-a", AudienceSubject: "dev-pi",
		ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "g1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := mem.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewed", EventKey: "a1"}); err != nil {
		t.Fatal(err)
	}

	// The three write tools with scope=global only apply to publish an
	// existing eligible record (no implicit row creation/self-approval), and
	// replay returns the same pending grant while invalid sources are rejected.
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	personalIllegal, err := mem.Save(access.WithTrustedPersonalTask(ctx, "dev-pi"), memory.SaveInput{
		Scope: memory.ScopePersonal, Title: "seeded personal source", Content: "scopeword personal body", Type: memory.TypePreference,
	})
	if err != nil {
		t.Fatal(err)
	}
	obsBefore := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`)
	makeArgs := func(tool, audience, eventKey, observationID string) map[string]any {
		args := map[string]any{
			"title": "global apply via " + tool, "scope": "global", "project": "proj-a",
			"observation_id": observationID, "audience_subject": audience,
			"valid_until": until, "event_key": eventKey,
		}
		switch tool {
		case "mnemos_save":
			args["content"], args["type"] = "must not create row", "pattern"
		case "mnemos_correct":
			args["tried"], args["wrong_because"], args["fix"] = "x", "y", "z"
		case "mnemos_convention":
			args["rule"] = "must not create rule"
		}
		return args
	}
	for _, tool := range []string{"mnemos_save", "mnemos_correct", "mnemos_convention"} {
		args := makeArgs(tool, "audience-"+tool, "tool-pub-"+tool, projectRec.Observation.ID)
		args["applicable_project"] = "proj-a"
		first, text := callHTTPTool(t, client, tool, args)
		if first.IsError {
			t.Fatalf("%s global apply failed: %s", tool, text)
		}
		var receipt map[string]any
		if err := json.Unmarshal([]byte(text), &receipt); err != nil {
			t.Fatalf("decode %s global apply: %v (%s)", tool, err, text)
		}
		if receipt["result"] != "applied" || receipt["status"] != "pending" || receipt["grant_id"] == nil || receipt["author_id"] != "dev-pi" {
			t.Fatalf("%s global apply receipt wrong: %v", tool, receipt)
		}
		gid, _ := receipt["grant_id"].(string)
		replayRes, replayText := callHTTPTool(t, client, tool, args)
		if replayRes.IsError {
			t.Fatalf("%s global apply replay failed: %s", tool, replayText)
		}
		var replay map[string]any
		if err := json.Unmarshal([]byte(replayText), &replay); err != nil || replay["result"] != "replayed" || replay["grant_id"] != gid {
			t.Fatalf("%s global apply replay wrong: %v err=%v", tool, replay, err)
		}
		bad := makeArgs(tool, "audience-bad", "tool-pub-bad-"+tool, projectRec.Observation.ID)
		if res, text := callHTTPTool(t, client, tool, bad); !res.IsError {
			t.Fatalf("%s global apply missing applicable_project succeeded: %s", tool, text)
		}
		bad["applicable_project"] = "proj-a"
		bad["observation_id"] = personalIllegal.Observation.ID
		bad["event_key"] = "tool-pub-personal-" + tool
		if res, text := callHTTPTool(t, client, tool, bad); !res.IsError {
			t.Fatalf("%s global apply personal source succeeded: %s", tool, text)
		}
	}
	if after := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`); after != obsBefore {
		t.Fatalf("global publication tool apply inserted observations: before=%d after=%d", obsBefore, after)
	}

	// Old client (no scope): missing project fails; explicit project works and sees only project data.
	res, text := callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "old no project", "content": "old no project body", "type": "pattern",
	})
	if !res.IsError {
		t.Fatalf("old client save without project should fail: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "old project", "content": "scopeword old project", "type": "pattern", "project": "proj-a",
	})
	if res.IsError {
		t.Fatalf("old client project save failed: %s", text)
	}
	oldOut := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "project": "proj-a"})
	if oldOut["results"] == nil {
		t.Fatalf("old search unexpected: %v", oldOut)
	}

	obsBeforeRejected := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`)
	// Fixed HTTP proves only a server-side subject, not an explicit per-task
	// no-project state: direct personal writes/reads and personal continuity
	// stay closed over HTTP instead of inferring no-project from missing fields.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"save", map[string]any{"title": "personal note", "content": "scopeword personal note", "type": "preference", "scope": "personal"}},
		{"correct", map[string]any{"title": "personal correction", "tried": "x", "wrong_because": "y", "fix": "z", "scope": "personal", "event_key": "corr-personal"}},
		{"convention", map[string]any{"title": "personal convention", "rule": "do personal thing", "scope": "personal"}},
		{"save with project", map[string]any{"title": "personal bad", "content": "bad", "type": "pattern", "scope": "personal", "project": "proj-a"}},
		{"search", map[string]any{"query": "scopeword", "scope": "personal"}},
		{"get_many", map[string]any{"ids": []string{personalIllegal.Observation.ID}, "scope": "personal", "project": ""}},
		{"context", map[string]any{"query": "scopeword", "scope": "personal"}},
		{"session_start", map[string]any{"scope": "personal", "goal": "personal work"}},
		{"session_end", map[string]any{"session_id": personalIllegal.Observation.ID, "summary": "done", "scope": "personal"}},
		{"checkpoint", map[string]any{"protocol_version": 1, "session_id": "missing", "action": "save", "expected_revision": 0, "request_id": "req-1", "scope": "personal", "payload": map[string]any{"task": "t", "state": "active", "summary": "s"}}},
		{"resume_context", map[string]any{"protocol_version": 1, "session_id": "missing", "scope": "personal"}},
		{"get", map[string]any{"id": personalIllegal.Observation.ID, "scope": "personal"}},
	} {
		tool := map[string]string{"save": "mnemos_save", "save with project": "mnemos_save", "correct": "mnemos_correct", "convention": "mnemos_convention", "search": "mnemos_search", "get_many": "mnemos_get_many", "context": "mnemos_context", "session_start": "mnemos_session_start", "session_end": "mnemos_session_end", "checkpoint": "mnemos_checkpoint", "resume_context": "mnemos_resume_context", "get": "mnemos_get"}[tc.name]
		res, text := callHTTPTool(t, client, tool, tc.args)
		if !res.IsError {
			t.Fatalf("fixed HTTP %s over direct personal scope succeeded without explicit host no-project task state: %s", tc.name, text)
		}
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "wild", "content": "bad", "type": "pattern", "scope": "project", "project": "*",
	})
	if !res.IsError {
		t.Fatalf("project wildcard should fail: %s", text)
	}
	res, text = callHTTPTool(t, client, "mnemos_save", map[string]any{
		"title": "direct global", "content": "bad", "type": "pattern", "scope": "global", "project": "proj-a",
	})
	if !res.IsError {
		t.Fatalf("direct global save should fail: %s", text)
	}
	obsAfterRejected := countSQL(t, env.db, `SELECT COUNT(*) FROM observations`)
	if obsAfterRejected != obsBeforeRejected {
		t.Fatalf("rejected personal writes created project observations: before=%d after=%d", obsBeforeRejected, obsAfterRejected)
	}
	if personalCount := countSQL(t, env.db, `SELECT COUNT(*) FROM personal_observations`); personalCount != 1 {
		t.Fatalf("rejected personal writes changed personal rows: %d", personalCount)
	}

	// Explicit no-project personal path is positive at the service/scope layer
	// (covered by scope_rework_test); here verify in-project combined retrieval
	// of the caller's own seeded personal row plus current project/global rows.
	res, text = callHTTPTool(t, client, "mnemos_get", map[string]any{"id": personalIllegal.Observation.ID})
	if !res.IsError {
		t.Fatalf("old get should not read personal by id: %s", text)
	}

	// Combined read sees own personal + current project + approved global.
	comb := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "scope": "combined", "project": "proj-a"})
	foundPersonal, foundGlobal := false, false
	for _, r := range comb["results"].([]any) {
		m := r.(map[string]any)
		if m["id"] == personalIllegal.Observation.ID {
			foundPersonal = true
		}
		if m["id"] == projectRec.Observation.ID {
			foundGlobal = true
		}
	}
	if !foundPersonal || !foundGlobal {
		t.Fatalf("combined search missing personal/global: %v", comb)
	}
	glob := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "scope": "global", "project": "proj-a"})
	foundG := false
	for _, r := range glob["results"].([]any) {
		if r.(map[string]any)["id"] == projectRec.Observation.ID {
			foundG = true
		}
	}
	if !foundG {
		t.Fatalf("global search missing grant: %v", glob)
	}

	// Context query mode honours combined scope and old search stays project-only.
	cctx := mustHTTPToolJSON(t, client, "mnemos_context", map[string]any{"query": "scopeword", "scope": "combined", "project": "proj-a"})
	if text, _ := cctx["text"].(string); !strings.Contains(text, "personal body") || !strings.Contains(text, "global formal") {
		t.Fatalf("combined context missing scope content: %v", cctx)
	}
	oldOut2 := mustHTTPToolJSON(t, client, "mnemos_search", map[string]any{"query": "scopeword", "project": "proj-a"})
	for _, r := range oldOut2["results"].([]any) {
		if r.(map[string]any)["id"] == personalIllegal.Observation.ID {
			t.Fatalf("old project search leaked seeded personal: %v", oldOut2)
		}
	}

	// Global session start remains rejected; personal session endpoints are
	// covered by the direct-personal denial table above.
	res, text = callHTTPTool(t, client, "mnemos_session_start", map[string]any{"scope": "global", "project": "proj-a"})
	if !res.IsError {
		t.Fatalf("global session start should fail: %s", text)
	}
	// Invalid scope rejected.
	res, text = callHTTPTool(t, client, "mnemos_search", map[string]any{"query": "x", "scope": "bogus", "project": "proj-a"})
	if !res.IsError {
		t.Fatalf("invalid scope should fail: %s", text)
	}
}
