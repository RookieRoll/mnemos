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
	"os"
	"path/filepath"
	"strings"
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

type round4HostDB struct {
	db      *storage.DB
	cfg     config.Config
	ctx     context.Context
	backend string
}

func openRound4HostDB(t *testing.T, wantBackend string) *round4HostDB {
	t.Helper()
	body := ""
	backend := "sqlite"
	if base := strings.TrimSpace(os.Getenv("MNEMOS_PG_TEST_DSN")); base != "" && wantBackend == "postgres" {
		name, dsn := createTestPGDatabase(t, base)
		body = fmt.Sprintf("[storage]\ndriver = \"postgres\"\ndsn = %q\n", dsn)
		backend = "postgres"
		verifyTestPGTarget(t, dsn, name, "public")
	} else {
		path := filepath.Join(t.TempDir(), "host-round4.db")
		body = fmt.Sprintf("[storage]\npath = %q\n", path)
	}
	body += `[embedding]
provider = "none"
[access]
managed = true
mode = "read_write"
writer_id = "bot-a"
recall = true
inject = true
capture = true
touch = true
[verification]
enabled = true
[verification.reviewers]
proj-a = ["reviewer"]
[global_publication]
enabled = true
[global_publication.approvers]
proj-a = ["reviewer"]
`
	_, cctx := selectedConfig(t, body)
	t.Setenv("MNEMOS_CONFIG", "")
	cfg, err := loadOperationConfig(cctx)
	if err != nil {
		t.Fatalf("load config: %v", err)
	}
	db, err := openStorageDB(cctx, cfg)
	if err != nil {
		t.Fatalf("open %s: %v", backend, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &round4HostDB{db: db, cfg: cfg, ctx: cctx, backend: backend}
}

func round4SaveSession(t *testing.T, db *storage.DB, id, agent, project string) {
	t.Helper()
	if _, err := db.SQL().ExecContext(context.Background(), `INSERT INTO sessions(id,agent_id,project,goal) VALUES(?,?,?,?)`, id, agent, project, "synthetic host round4"); err != nil {
		t.Fatalf("seed session %s: %v", id, err)
	}
}

func round4Policy(sessionID, subject, project, host, workspace, instance, mode, writer string) access.Policy {
	return access.Policy{
		Identity: access.Identity{HostID: host, SubjectID: subject, ProjectID: project, WorkspaceID: workspace, HostInstance: instance, SessionID: sessionID},
		Mode:     access.Mode(mode), WriterID: writer, Recall: true, Inject: true, Capture: true, Touch: true,
	}
}

func TestHostEntryRound4DualAuthorizationPublicationAndPersonal(t *testing.T) {
	for _, wantBackend := range []string{"sqlite", "postgres"} {
		wantBackend := wantBackend
		if wantBackend == "postgres" && strings.TrimSpace(os.Getenv("MNEMOS_PG_TEST_DSN")) == "" {
			continue
		}
		t.Run(wantBackend, func(t *testing.T) {
			h := openRound4HostDB(t, wantBackend)
			if h.backend != wantBackend {
				t.Fatalf("backend=%s want %s", h.backend, wantBackend)
			}
			ctx := context.Background()
			db := h.db
			identity := func(sessionID, subject, project string) access.Identity {
				return access.Identity{HostID: "host", SubjectID: subject, ProjectID: project, WorkspaceID: "workspace", HostInstance: "instance", SessionID: sessionID}
			}
			policies := map[string]access.Policy{
				"author-session":         round4Policy("author-session", "bot-a", "proj-a", "host", "workspace", "instance", "read_write", "bot-a"),
				"reviewer-session":       round4Policy("reviewer-session", "reviewer", "proj-a", "host", "workspace", "instance", "read_write", "reviewer"),
				"readonly-session":       round4Policy("readonly-session", "bot-a", "proj-a", "host", "workspace", "instance", "read_only", "bot-a"),
				"write-disabled-session": round4Policy("write-disabled-session", "bot-a", "proj-a", "host", "workspace", "instance", "read_write", "other-writer"),
				"reader-session":         round4Policy("reader-session", "bot-b", "proj-a", "host", "workspace", "instance", "read_only", "bot-b"),
				"revoked-session":        round4Policy("revoked-session", "bot-a", "proj-a", "host", "workspace", "instance", "read_write", "bot-a"),
				"ended-session":          round4Policy("ended-session", "bot-a", "proj-a", "host", "workspace", "instance", "read_write", "bot-a"),
			}
			for id, p := range policies {
				subject := p.Identity.SubjectID
				round4SaveSession(t, db, id, subject, "proj-a")
				if err := db.Access().SavePolicy(ctx, p); err != nil {
					t.Fatalf("save policy %s: %v", id, err)
				}
			}
			revoker, ok := db.Access().(access.Revoker)
			if !ok {
				t.Fatal("access repository lacks revocation")
			}
			if err := revoker.RevokePolicy(ctx, "revoked-session"); err != nil {
				t.Fatal(err)
			}
			if _, err := db.SQL().ExecContext(ctx, `UPDATE sessions SET ended_at=CURRENT_TIMESTAMP WHERE id=?`, "ended-session"); err != nil {
				t.Fatal(err)
			}
			mem := memory.NewService(memoryServiceConfigWithPolicies(
				h.cfg.Search, h.cfg.Verification, h.cfg.GlobalPublication,
				memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
				db.Observations(), nil, nil))
			// Seed the publication source as the author with explicit formal provenance.
			ctxAuthor := access.WithFixedScope(ctx, "bot-a", "proj-a")
			source, err := mem.Save(ctxAuthor, memory.SaveInput{
				Scope: memory.ScopeProject, Project: "proj-a", Title: "host round4 source", Content: "host round4 source secret body",
				Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			})
			if err != nil {
				t.Fatal(err)
			}
			target2, err := mem.Save(ctxAuthor, memory.SaveInput{
				Scope: memory.ScopeProject, Project: "proj-a", Title: "host round4 expiry source", Content: "host round4 expiry body",
				Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			})
			if err != nil {
				t.Fatal(err)
			}
			count := func(query string, args ...any) int {
				var n int
				if err := db.SQL().QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
					t.Fatalf("count %q: %v", query, err)
				}
				return n
			}

			// 1. Actual CLI restricted entry through dispatch with a synthetic
			// authenticated host pre-binding a SessionID and LoadEffective.
			var stderr bytes.Buffer
			cliArgs := []string{"verify-obs", "--observation-id", source.Observation.ID, "--project", "proj-a",
				"--reviewer", "reviewer", "--decision", "approve", "--reason", "cli round4 checked",
				"--event-key", "round4-cli-approve", "--expected-revision", "0"}
			boundReviewer := withTrustedHostBinding(h.ctx, trustedHostBinding{SessionID: "reviewer-session"})
			var code int
			var out string
			out = captureStdout(t, func() { code = dispatch(boundReviewer, cliArgs, io.Discard, &stderr) })
			if code != exitSuccess {
				t.Fatalf("CLI verify exit=%d stderr=%s", code, stderr.String())
			}
			var verify memory.VerifyResult
			if err := json.Unmarshal([]byte(out), &verify); err != nil || verify.Event == nil || verify.Event.Revision != 1 || verify.Event.ReviewerID != "reviewer" || !verify.Event.Trusted || verify.VerificationStatus != memory.VerificationStatusApproved {
				t.Fatalf("CLI verify result=%+v err=%v out=%s", verify, err, out)
			}
			if strings.Contains(out, "secret body") || strings.Contains(out, "host round4 source") {
				t.Fatalf("CLI verify leaked observation body: %s", out)
			}
			verifications := count(`SELECT COUNT(*) FROM observation_verifications`)
			// Same key/payload replay stays one event; changed payload conflicts.
			stderr.Reset()
			out = captureStdout(t, func() { code = dispatch(boundReviewer, cliArgs, io.Discard, &stderr) })
			var replay memory.VerifyResult
			if code != exitSuccess || json.Unmarshal([]byte(out), &replay) != nil || !replay.Replayed || replay.Event.ID != verify.Event.ID {
				t.Fatalf("CLI replay exit=%d result=%+v err=%v", code, replay, stderr.String())
			}
			if count(`SELECT COUNT(*) FROM observation_verifications`) != verifications {
				t.Fatal("CLI replay added verification event")
			}
			changed := append([]string{}, cliArgs...)
			changed[len(changed)-1] = "1" // expected revision changed => different payload
			stderr.Reset()
			if code := dispatch(boundReviewer, changed, io.Discard, &stderr); code != exitFailure {
				t.Fatalf("CLI same-key changed payload exit=%d stderr=%s", code, stderr.String())
			}
			if count(`SELECT COUNT(*) FROM observation_verifications`) != verifications {
				t.Fatal("CLI same-key conflict wrote verification event")
			}
			// Denied CLI paths: cross-project, self-review, revoked policy, ended
			// session, wrong reviewer binding all fail closed without side effects.
			deniedCLI := []struct {
				name string
				ctx  context.Context
				args []string
			}{
				{"cross-project", boundReviewer, []string{"verify-obs", "--observation-id", source.Observation.ID, "--project", "proj-b", "--decision", "approve", "--event-key", "round4-cli-xproj"}},
				{"self-review", withTrustedHostBinding(h.ctx, trustedHostBinding{SessionID: "author-session"}), []string{"verify-obs", "--observation-id", source.Observation.ID, "--project", "proj-a", "--decision", "approve", "--event-key", "round4-cli-self"}},
				{"revoked-policy", withTrustedHostBinding(h.ctx, trustedHostBinding{SessionID: "revoked-session"}), []string{"verify-obs", "--observation-id", source.Observation.ID, "--project", "proj-a", "--decision", "approve", "--event-key", "round4-cli-revoked"}},
				{"ended-session", withTrustedHostBinding(h.ctx, trustedHostBinding{SessionID: "ended-session"}), []string{"verify-obs", "--observation-id", source.Observation.ID, "--project", "proj-a", "--decision", "approve", "--event-key", "round4-cli-ended"}},
				{"wrong-reviewer-flag", boundReviewer, []string{"verify-obs", "--observation-id", source.Observation.ID, "--project", "proj-a", "--reviewer", "someone-else", "--decision", "approve", "--event-key", "round4-cli-wrong-reviewer"}},
			}
			for _, tc := range deniedCLI {
				stderr.Reset()
				if code := dispatch(tc.ctx, tc.args, io.Discard, &stderr); code != exitFailure {
					t.Fatalf("denied CLI %s exit=%d stderr=%s", tc.name, code, stderr.String())
				}
				if count(`SELECT COUNT(*) FROM observation_verifications`) != verifications {
					t.Fatalf("denied CLI %s wrote verification event", tc.name)
				}
			}

			// 2. HTTP HostSession per-request full identity tuple + persisted
			// policy, capability checks, independent approval and revocation.
			sessions := session.NewService(session.Config{Store: db.Sessions()})
			skl := skills.NewService(skills.Config{Store: db.Skills()})
			pw := prewarm.NewService(prewarm.Config{Observations: db.Observations(), Sessions: db.Sessions(), Skills: db.Skills(), Touches: db.Touches()})
			flow := continuityflow.New(continuityflow.Config{
				Core: continuity.New(continuity.Config{Store: db.Continuity()}), LegacySessions: sessions, Composer: pw,
			})
			activeIdentity := identity("author-session", "bot-a", "proj-a")
			hostSession := func(*http.Request) (access.Identity, bool, error) {
				return activeIdentity, true, nil
			}
			handler := buildAPIServer(h.cfg, db, mem, sessions, skl, pw, flow, hostSession, slog.New(slog.NewTextHandler(io.Discard, nil))).Handler()
			post := func(id access.Identity, path, body string) (int, map[string]any) {
				activeIdentity = id
				r := httptest.NewRequest(http.MethodPost, path, bytes.NewReader([]byte(body)))
				r.Header.Set("Content-Type", "application/json")
				r.Header.Set("X-Subject-ID", "reviewer")
				r.Header.Set("X-Host-Session", "reviewer-session")
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				var payload map[string]any
				_ = json.Unmarshal(w.Body.Bytes(), &payload)
				return w.Code, payload
			}
			until := time.Now().UTC().Add(time.Hour).Format(time.RFC3339)
			applyBody := func(obsID, eventKey, reason string) string {
				encoded, _ := json.Marshal(map[string]any{
					"observation_id": obsID, "project": "proj-a", "audience_subject": "bot-b",
					"applicable_project": "proj-a", "valid_until": until, "event_key": eventKey, "reason": reason,
				})
				return string(encoded)
			}
			grants := func() int { return count(`SELECT COUNT(*) FROM observation_global_grants`) }
			// Read-only and write-disabled managed sessions cannot apply.
			for name, id := range map[string]access.Identity{
				"read-only":       policies["readonly-session"].Identity,
				"write-disabled":  policies["write-disabled-session"].Identity,
				"cross-project":   identity("author-session", "bot-a", "proj-b"),
				"spoofed-subject": identity("author-session", "reviewer", "proj-a"),
			} {
				if code, _ := post(id, "/v1/global/publications", applyBody(source.Observation.ID, "round4-http-denied-"+name, "must fail")); code < 400 {
					t.Fatalf("HTTP apply denied case %s status=%d", name, code)
				}
			}
			if grants() != 0 {
				t.Fatalf("denied HTTP applications wrote grants=%d", grants())
			}
			// Every persisted identity field mismatch fails closed.
			baseID := policies["author-session"].Identity
			for field, mutated := range map[string]access.Identity{
				"host":      {HostID: "other-host", SubjectID: baseID.SubjectID, ProjectID: baseID.ProjectID, WorkspaceID: baseID.WorkspaceID, HostInstance: baseID.HostInstance, SessionID: baseID.SessionID},
				"subject":   {HostID: baseID.HostID, SubjectID: "other", ProjectID: baseID.ProjectID, WorkspaceID: baseID.WorkspaceID, HostInstance: baseID.HostInstance, SessionID: baseID.SessionID},
				"project":   {HostID: baseID.HostID, SubjectID: baseID.SubjectID, ProjectID: "proj-b", WorkspaceID: baseID.WorkspaceID, HostInstance: baseID.HostInstance, SessionID: baseID.SessionID},
				"workspace": {HostID: baseID.HostID, SubjectID: baseID.SubjectID, ProjectID: baseID.ProjectID, WorkspaceID: "other-workspace", HostInstance: baseID.HostInstance, SessionID: baseID.SessionID},
				"instance":  {HostID: baseID.HostID, SubjectID: baseID.SubjectID, ProjectID: baseID.ProjectID, WorkspaceID: baseID.WorkspaceID, HostInstance: "other-instance", SessionID: baseID.SessionID},
				"session":   {HostID: baseID.HostID, SubjectID: baseID.SubjectID, ProjectID: baseID.ProjectID, WorkspaceID: baseID.WorkspaceID, HostInstance: baseID.HostInstance, SessionID: "other-session"},
			} {
				if code, _ := post(mutated, "/v1/global/publications", applyBody(source.Observation.ID, "round4-http-field-"+field, "must fail")); code != http.StatusForbidden {
					t.Fatalf("HTTP identity %s mismatch status=%d", field, code)
				}
			}
			for name, id := range map[string]access.Identity{
				"revoked-policy": policies["revoked-session"].Identity,
				"ended-session":  policies["ended-session"].Identity,
				"missing-policy": identity("missing-session", "bot-a", "proj-a"),
			} {
				if code, _ := post(id, "/v1/global/publications", applyBody(source.Observation.ID, "round4-http-"+name, "must fail")); code != http.StatusForbidden && code != http.StatusUnauthorized {
					t.Fatalf("HTTP %s status=%d", name, code)
				}
			}
			if grants() != 0 {
				t.Fatalf("identity-mismatch HTTP applications wrote grants=%d", grants())
			}
			// Author (Capture+Write) applies; same-key replay/conflict behave.
			code, payload := post(baseID, "/v1/global/publications", applyBody(source.Observation.ID, "round4-http-apply", "round4 http reason"))
			if code != http.StatusCreated {
				t.Fatalf("HTTP author apply status=%d body=%v", code, payload)
			}
			grant, _ := payload["grant"].(map[string]any)
			grantID, _ := grant["id"].(string)
			if grantID == "" || grant["status"] != "pending" || grant["application_basis"] != "round4 http reason" {
				t.Fatalf("HTTP apply payload wrong: %v", payload)
			}
			code, payload = post(baseID, "/v1/global/publications", applyBody(source.Observation.ID, "round4-http-apply", "round4 http reason"))
			if code != http.StatusCreated || payload["replayed"] != true {
				t.Fatalf("HTTP apply replay status=%d payload=%v", code, payload)
			}
			code, _ = post(baseID, "/v1/global/publications", applyBody(source.Observation.ID, "round4-http-apply", "changed reason"))
			if code != http.StatusConflict {
				t.Fatalf("HTTP same-key changed reason status=%d", code)
			}
			if grants() != 1 || count(`SELECT COUNT(*) FROM observation_global_grants WHERE application_basis=?`, "round4 http reason") != 1 {
				t.Fatalf("HTTP apply conflict side effect grants=%d", grants())
			}
			// Self-approval denied without changing status.
			if code, _ := post(baseID, "/v1/global/publications/"+grantID+"/approve", `{"basis":"self","event_key":"round4-http-self"}`); code < 400 {
				t.Fatalf("HTTP self-approval status=%d", code)
			}
			if got := count(`SELECT COUNT(*) FROM observation_global_grants WHERE id=? AND status='pending'`, grantID); got != 1 {
				t.Fatalf("self-approval mutated grant status=%d", got)
			}
			// Independent approver approves; replay idempotent.
			code, payload = post(policies["reviewer-session"].Identity, "/v1/global/publications/"+grantID+"/approve", `{"basis":"independent","event_key":"round4-http-approve"}`)
			if code != http.StatusOK {
				t.Fatalf("HTTP approve status=%d body=%v", code, payload)
			}
			code, payload = post(policies["reviewer-session"].Identity, "/v1/global/publications/"+grantID+"/approve", `{"basis":"independent","event_key":"round4-http-approve"}`)
			if code != http.StatusOK || payload["replayed"] != true {
				t.Fatalf("HTTP approve replay status=%d body=%v", code, payload)
			}
			// Revocation terminal; subsequent approval/replay cannot restore.
			code, payload = post(baseID, "/v1/global/publications/"+grantID+"/revoke", `{"basis":"round4 revoked","event_key":"round4-http-revoke"}`)
			if code != http.StatusOK {
				t.Fatalf("HTTP revoke status=%d body=%v", code, payload)
			}
			if code, _ := post(policies["reviewer-session"].Identity, "/v1/global/publications/"+grantID+"/approve", `{"basis":"after revoke","event_key":"round4-http-approve-2"}`); code < 400 {
				t.Fatalf("HTTP approval revived revoked grant status=%d", code)
			}
			if got := count(`SELECT COUNT(*) FROM observation_global_grants WHERE id=? AND status='revoked'`, grantID); got != 1 {
				t.Fatal("revoked grant not terminal")
			}
			// Expired grant cannot be approved and leaves no business side effect.
			if _, err := mem.VerifyObservation(access.WithFixedScope(ctxAuthor, "reviewer", "proj-a"), memory.VerifyInput{
				ObservationID: target2.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
				Decision: memory.VerificationApprove, Reason: "checked", EventKey: "round4-verify-expiry", ExpectedRevision: 0,
			}); err != nil {
				t.Fatal(err)
			}
			shortUntil := time.Now().UTC().Add(150 * time.Millisecond).Format(time.RFC3339Nano)
			expBodyEncoded, _ := json.Marshal(map[string]any{
				"observation_id": target2.Observation.ID, "project": "proj-a", "audience_subject": "bot-b",
				"applicable_project": "proj-a", "valid_until": shortUntil, "event_key": "round4-http-expiry", "reason": "expiry test",
			})
			code, payload = post(baseID, "/v1/global/publications", string(expBodyEncoded))
			if code != http.StatusCreated {
				t.Fatalf("HTTP expiry apply status=%d body=%v", code, payload)
			}
			expGrant, _ := payload["grant"].(map[string]any)
			expID, _ := expGrant["id"].(string)
			time.Sleep(250 * time.Millisecond)
			if code, _ := post(policies["reviewer-session"].Identity, "/v1/global/publications/"+expID+"/approve", `{"basis":"late","event_key":"round4-http-expiry-approve"}`); code < 400 {
				t.Fatalf("HTTP expired grant approved status=%d", code)
			}
			if got := count(`SELECT COUNT(*) FROM observation_global_grants WHERE id=? AND status='pending'`, expID); got != 1 {
				t.Fatalf("expired grant approval mutated status")
			}

			// 3. Direct dual-backend explicit no-project personal read/write and
			// negative task states (spoofed/missing/unknown never opens it).
			ctxPersonal := access.WithTrustedPersonalTask(ctx, "bot-a")
			personalSaved, err := mem.Save(ctxPersonal, memory.SaveInput{
				Scope: memory.ScopePersonal, Title: "round4 personal", Content: "round4 personal body", Type: memory.TypePreference,
			})
			if err != nil {
				t.Fatalf("personal save: %v", err)
			}
			gotPersonal, err := mem.GetScoped(ctxPersonal, personalSaved.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopePersonal, AgentID: "bot-a"})
			if err != nil || gotPersonal == nil || gotPersonal.ID != personalSaved.Observation.ID {
				t.Fatalf("personal get scoped=%+v err=%v", gotPersonal, err)
			}
			personalCount := count(`SELECT COUNT(*) FROM personal_observations`)
			for name, bad := range map[string]context.Context{
				"missing-task-state": access.WithTrustedSubject(ctx, "bot-a"),
				"unknown-task-state": access.WithTrustedTask(access.WithTrustedSubject(ctx, "bot-a"), access.TrustedTask{SubjectID: "bot-a"}),
				"project-identity":   access.WithFixedScope(ctx, "bot-a", "proj-a"),
				"wrong-subject":      access.WithTrustedSubject(access.WithTrustedNoProjectTask(ctx, "bot-b"), "bot-a"),
			} {
				if _, err := mem.Save(bad, memory.SaveInput{
					Scope: memory.ScopePersonal, Title: "denied " + name, Content: "must not save", Type: memory.TypePreference,
				}); err == nil {
					t.Fatalf("personal save accepted %s", name)
				}
				if _, err := mem.SearchOutcome(bad, memory.SearchInput{Scope: memory.ScopePersonal, Query: "round4 personal", Limit: 5}); err == nil {
					t.Fatalf("personal read accepted %s", name)
				}
			}
			if count(`SELECT COUNT(*) FROM personal_observations`) != personalCount {
				t.Fatal("denied personal operations wrote personal rows")
			}
			if count(`SELECT COUNT(*) FROM observations`) != 2 {
				t.Fatalf("project observation count changed unexpectedly: %d", count(`SELECT COUNT(*) FROM observations`))
			}
		})
	}
}
