package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestStockHTTPHostEntryGlobalPublicationPositiveAndNegativeHTTP(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "stock-http-global.db")
	db, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg := config.Default()
	cfg.Storage.Path = path
	cfg.Access.Managed = true
	cfg.Access.WriterID = "bot-a"
	mem := memory.NewService(memory.Config{
		Store: db.Observations(),
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{"proj-a": {"reviewer"}},
		},
		GlobalPublication: memory.GlobalPublicationConfig{
			Enabled: true, Approvers: map[string][]string{"proj-a": {"reviewer"}},
		},
	})
	sessions := session.NewService(session.Config{Store: db.Sessions()})
	skl := skills.NewService(skills.Config{Store: db.Skills()})
	pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
	flow := continuityflow.New(continuityflow.Config{Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	identity := func(subject, sessionID string) access.Identity {
		return access.Identity{HostID: "host", SubjectID: subject, ProjectID: "proj-a", WorkspaceID: "workspace", HostInstance: "instance", SessionID: sessionID}
	}
	authorPolicy := access.Policy{Identity: identity("bot-a", "author-session"), Mode: access.ReadWrite, WriterID: "bot-a", Recall: true, Inject: true, Capture: true, Touch: true}
	reviewerPolicy := access.Policy{Identity: identity("reviewer", "reviewer-session"), Mode: access.ReadWrite, WriterID: "reviewer", Recall: true, Inject: true, Capture: true, Touch: true}
	readOnlyPolicy := access.Policy{Identity: identity("bot-a", "readonly-session"), Mode: access.ReadOnly, WriterID: "bot-a", Recall: true, Inject: true, Capture: true, Touch: true}
	for _, sess := range []struct{ id, agent string }{{"author-session", "bot-a"}, {"reviewer-session", "reviewer"}, {"readonly-session", "bot-a"}} {
		if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES(?,?,?,?)`, sess.id, sess.agent, "proj-a", "synthetic host-bound HTTP"); err != nil {
			t.Fatal(err)
		}
	}
	activeSession := "author-session"
	policies := map[string]access.Policy{
		"author-session": authorPolicy, "reviewer-session": reviewerPolicy, "readonly-session": readOnlyPolicy,
	}
	for _, policy := range policies {
		if err := db.Access().SavePolicy(ctx, policy); err != nil {
			t.Fatal(err)
		}
	}
	hostSession := func(*http.Request) (access.Identity, bool, error) {
		// Server-side host adapter chooses the authenticated session; request
		// headers and paths never influence identity.
		policy, ok := policies[activeSession]
		if !ok {
			return access.Identity{}, false, nil
		}
		return policy.Identity, true, nil
	}
	handler := buildAPIServer(cfg, db, mem, sessions, skl, pw, flow, hostSession, logger).Handler()

	source, err := mem.Save(access.WithFixedScope(ctx, "bot-a", "proj-a"), memory.SaveInput{
		Scope: memory.ScopeProject, Project: "proj-a", Title: "http global source", Content: "http global source secret body",
		Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mem.VerifyObservation(access.WithFixedScope(ctx, "reviewer", "proj-a"), memory.VerifyInput{
		ObservationID: source.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
		Decision: memory.VerificationApprove, Reason: "checked", EventKey: "http-verify", ExpectedRevision: 0,
	}); err != nil {
		t.Fatal(err)
	}
	post := func(session, path, body string) (int, map[string]any) {
		activeSession = session
		r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
		r.Header.Set("Content-Type", "application/json")
		// Attempt spoofed identity via arbitrary headers: must be ignored.
		r.Header.Set("X-Subject-ID", "reviewer")
		r.Header.Set("X-Forwarded-User", "reviewer")
		r.Header.Set("Authorization", "Bearer reviewer")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		var out map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out
	}
	until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
	applyBody := func(eventKey, reason string) string {
		return fmt.Sprintf(`{"observation_id":%q,"project":"proj-a","audience_subject":"reader","applicable_project":"proj-a","valid_until":%q,"event_key":%q,"reason":%q}`, source.Observation.ID, until, eventKey, reason)
	}
	code, out := post("readonly-session", "/v1/global/publications", applyBody("http-apply-readonly", "must fail"))
	if code < 400 {
		t.Fatalf("read-only managed HTTP applied publication: status=%d body=%v", code, out)
	}
	code, out = post("author-session", "/v1/global/publications", applyBody("http-apply-1", "http reason"))
	if code != http.StatusCreated {
		t.Fatalf("author HTTP apply status=%d body=%v", code, out)
	}
	grant, ok := out["grant"].(map[string]any)
	if !ok || grant["status"] != "pending" || grant["application_basis"] != "http reason" {
		t.Fatalf("author HTTP apply body wrong: %v", out)
	}
	grantID, _ := grant["id"].(string)
	if grantID == "" {
		t.Fatalf("missing HTTP grant id: %v", out)
	}
	code, out = post("author-session", "/v1/global/publications", applyBody("http-apply-1", "http reason"))
	if code != http.StatusCreated || out["replayed"] != true {
		t.Fatalf("author HTTP apply replay status=%d body=%v", code, out)
	}
	code, out = post("author-session", "/v1/global/publications", applyBody("http-apply-1", "http reason edited"))
	if code != http.StatusConflict {
		t.Fatalf("same-key changed reason HTTP status=%d body=%v", code, out)
	}
	// Author cannot self-approve even with spoofed reviewer headers.
	code, out = post("author-session", "/v1/global/publications/"+grantID+"/approve", `{"basis":"self","event_key":"http-self-approve"}`)
	if code != http.StatusForbidden {
		t.Fatalf("author self-approval over HTTP status=%d body=%v", code, out)
	}
	code, out = post("reviewer-session", "/v1/global/publications/"+grantID+"/approve", `{"basis":"approved via http","event_key":"http-approve"}`)
	if code != http.StatusOK {
		t.Fatalf("reviewer HTTP approve status=%d body=%v", code, out)
	}
	code, out = post("reviewer-session", "/v1/global/publications/"+grantID+"/approve", `{"basis":"approved via http","event_key":"http-approve"}`)
	if code != http.StatusOK || out["replayed"] != true {
		t.Fatalf("reviewer HTTP approve replay status=%d body=%v", code, out)
	}
	code, out = post("author-session", "/v1/global/publications/"+grantID+"/revoke", `{"basis":"revoked via http","event_key":"http-revoke"}`)
	if code != http.StatusOK {
		t.Fatalf("author HTTP revoke status=%d body=%v", code, out)
	}
	grant, _ = out["grant"].(map[string]any)
	if grant["status"] != "revoked" || grant["revoked_by"] != "bot-a" || grant["revocation_basis"] != "revoked via http" {
		t.Fatalf("revoked HTTP grant wrong: %v", out)
	}
	code, _ = post("reviewer-session", "/v1/global/publications/"+grantID+"/approve", `{"basis":"approved via http","event_key":"http-approve-2"}`)
	if code < 400 {
		t.Fatalf("approval after HTTP revocation status=%d", code)
	}
	// Managed HTTP without a trusted host resolver stays closed even with headers.
	noResolver := buildAPIServer(cfg, db, mem, sessions, skl, pw, flow, nil, logger).Handler()
	for _, tc := range []struct{ path, body string }{
		{"/v1/global/publications", applyBody("http-no-resolver", "must fail")},
		{"/v1/global/publications/" + grantID + "/approve", `{"basis":"x","event_key":"no-resolver-approve"}`},
		{"/v1/global/publications/" + grantID + "/revoke", `{"basis":"x","event_key":"no-resolver-revoke"}`},
	} {
		r := httptest.NewRequest(http.MethodPost, tc.path, bytes.NewReader([]byte(tc.body)))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-Subject-ID", "reviewer")
		r.Header.Set("X-MNEMOS-Identity", reviewerPolicy.Identity.SessionID)
		w := httptest.NewRecorder()
		noResolver.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("no-resolver HTTP %s status=%d body=%s", tc.path, w.Code, w.Body.String())
		}
	}
	var grants int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_global_grants`).Scan(&grants); err != nil || grants != 1 {
		t.Fatalf("HTTP global grants=%d err=%v", grants, err)
	}
	var count int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observation_global_grants WHERE application_basis=?`, "http reason").Scan(&count); err != nil || count != 1 {
		t.Fatalf("HTTP application basis rows=%d err=%v", count, err)
	}
}
