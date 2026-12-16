package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type accessRepoFixture struct{ policy access.Policy }

func (r accessRepoFixture) Policy(_ context.Context, id string) (access.Policy, error) {
	if id != r.policy.Identity.SessionID {
		return access.Policy{}, sql.ErrNoRows
	}
	return r.policy, nil
}
func (r accessRepoFixture) SavePolicy(context.Context, access.Policy) error { return nil }
func (r accessRepoFixture) RevokePolicy(context.Context, string) error      { return nil }

func trustedFixture(policy access.Policy) func(*http.Request) (access.Identity, bool, error) {
	return func(*http.Request) (access.Identity, bool, error) { return policy.Identity, true, nil }
}

func TestHTTPHostSessionBindsTrustedPolicyAfterAuth(t *testing.T) {
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true, Capture: true, Touch: true}
	s := NewServer(Config{Access: accessRepoFixture{policy}, HostSession: trustedFixture(policy)})
	called := false
	h := s.withAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if err := access.Enforce(r.Context(), "writer", "p", access.Write); err != nil {
			t.Errorf("bound write: %v", err)
		}
		if err := access.Enforce(r.Context(), "other", "p", access.Write); !errors.Is(err, access.ErrDenied) {
			t.Errorf("subject escalation: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if !called || w.Code != http.StatusNoContent {
		t.Fatalf("called=%v status=%d", called, w.Code)
	}
}

func TestHTTPConfiguredHostSessionFailsClosed(t *testing.T) {
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true}
	s := NewServer(Config{Access: accessRepoFixture{policy}, HostSession: func(*http.Request) (access.Identity, bool, error) { return access.Identity{}, false, nil }})
	called := false
	h := s.withAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if called || w.Code != http.StatusUnauthorized {
		t.Fatalf("untrusted resolver called=%v status=%d", called, w.Code)
	}
}

func TestHTTPConfiguredHostSessionDoesNotDowngradeWhenPolicyMissing(t *testing.T) {
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true}
	s := NewServer(Config{Access: accessRepoFixture{}, HostSession: trustedFixture(policy)})
	called := false
	h := s.withAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if called || w.Code != http.StatusForbidden {
		t.Fatalf("missing policy called=%v status=%d", called, w.Code)
	}
}

func TestHTTPWithoutResolverPreservesIndependentLegacyClient(t *testing.T) {
	s := NewServer(Config{})
	h := s.withAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if access.Bound(r.Context()) {
			t.Error("legacy request unexpectedly bound")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("status=%d", w.Code)
	}
}

func TestHTTPAccessRepositoryWithoutResolverCannotDowngrade(t *testing.T) {
	s := NewServer(Config{Access: accessRepoFixture{}})
	called := false
	h := s.withAccess(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { called = true; w.WriteHeader(http.StatusNoContent) }))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
	if called || w.Code != http.StatusUnauthorized {
		t.Fatalf("missing resolver called=%v status=%d", called, w.Code)
	}
}

func TestHTTPObservationCannotUseForgedBodyIdentity(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "access.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true, Capture: true, Touch: true}
	s := NewServer(Config{Memory: memory.NewService(memory.Config{Store: db.Observations()}), Access: db.Access(), HostSession: trustedFixture(policy)})
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('s','writer','p','synthetic host-bound request')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Access().SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	h := s.Handler()
	request := func(body map[string]any) *httptest.ResponseRecorder {
		encoded, _ := json.Marshal(body)
		r := httptest.NewRequest(http.MethodPost, "/v1/observations", bytes.NewReader(encoded))
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	spoof := request(map[string]any{"title": "spoof", "content": "payload subject", "type": "pattern", "agent_id": "attacker", "project": "elsewhere"})
	if spoof.Code < 400 {
		t.Fatalf("forged identity accepted: %d %s", spoof.Code, spoof.Body.String())
	}
	valid := request(map[string]any{"title": "valid", "content": "server scoped", "type": "pattern"})
	if valid.Code != http.StatusCreated {
		t.Fatalf("server scope not applied: %d %s", valid.Code, valid.Body.String())
	}
	rows, err := db.Observations().Export(ctx)
	if err != nil || len(rows) != 1 || rows[0].Title != "valid" {
		t.Fatalf("stored rows=%+v err=%v", rows, err)
	}
}

func TestHTTPTouchDoesNotReuseCaptureCapability(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "touch-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true, Capture: true, Touch: false}
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('s','writer','p','synthetic touch test')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Access().SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	h := NewServer(Config{Memory: memory.NewService(memory.Config{Store: db.Observations()}), Touches: db.Touches(), Access: db.Access(), HostSession: trustedFixture(policy)}).Handler()
	body, _ := json.Marshal(map[string]any{"project": "p", "agent_id": "writer", "path": "synthetic.go"})
	r := httptest.NewRequest(http.MethodPost, "/v1/touch", bytes.NewReader(body))
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("touch status=%d body=%s", w.Code, w.Body.String())
	}
	var count int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM file_touches WHERE path='synthetic.go'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("denied touch wrote %d rows", count)
	}
}

func TestHTTPRevokedPolicyAndStorageFailureFailClosed(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "revoked-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('s','writer','p','synthetic')`); err != nil {
		t.Fatal(err)
	}
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true, Capture: true, Touch: true}
	if err := db.Access().SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	h := NewServer(Config{Memory: memory.NewService(memory.Config{Store: db.Observations()}), Access: db.Access(), HostSession: trustedFixture(policy)}).Handler()
	post := func(handler http.Handler) int {
		body, _ := json.Marshal(map[string]any{"Title": "bound note", "Content": "content", "Type": "pattern"})
		r := httptest.NewRequest(http.MethodPost, "/v1/observations", bytes.NewReader(body))
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		return w.Code
	}
	if code := post(h); code != http.StatusCreated {
		t.Fatalf("bound save status=%d", code)
	}
	if err := db.Access().(access.Revoker).RevokePolicy(ctx, "s"); err != nil {
		t.Fatal(err)
	}
	if code := post(h); code != http.StatusForbidden {
		t.Fatalf("revoked save status=%d", code)
	}
	rows, err := db.Observations().Export(ctx)
	if err != nil || len(rows) != 1 {
		t.Fatalf("revoked save persisted rows=%d err=%v", len(rows), err)
	}
	failing := NewServer(Config{Memory: memory.NewService(memory.Config{Store: db.Observations()}), Access: failingAccessRepo{err: errors.New("synthetic storage outage")}, HostSession: trustedFixture(policy)}).Handler()
	if code := post(failing); code != http.StatusForbidden {
		t.Fatalf("storage failure status=%d", code)
	}
}

type failingAccessRepo struct{ err error }

func (f failingAccessRepo) Policy(context.Context, string) (access.Policy, error) {
	return access.Policy{}, f.err
}
func (f failingAccessRepo) SavePolicy(context.Context, access.Policy) error { return f.err }
func (f failingAccessRepo) RevokePolicy(context.Context, string) error      { return f.err }

func TestHTTPBoundContinuityContextRequiresRecall(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	identity := access.Identity{HostID: "h", SubjectID: "agent", ProjectID: "p", WorkspaceID: workspace.Key, HostInstance: "i", SessionID: "s"}
	effective, err := access.Resolve(access.Policy{Identity: identity, Mode: access.ReadOnly, Recall: false}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	read := &continuity.ContextInput{ProtocolVersion: 1, SessionID: "s", CWD: root, WorkspaceRoot: root}
	if err := validateBoundContinuity(bound, read); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("context without recall error=%v", err)
	}
	checkpoint := &continuity.CheckpointInput{ProtocolVersion: 1, SessionID: "s", CWD: root, WorkspaceRoot: root}
	if err := validateBoundContinuity(bound, checkpoint); err != nil {
		t.Fatalf("own checkpoint denied: %v", err)
	}
	open := &continuity.OpenInput{ProtocolVersion: 1, CWD: root, WorkspaceRoot: root, StartKey: "k", HarnessKind: "test"}
	if err := validateBoundContinuity(bound, open); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("bound open error=%v", err)
	}
}

func TestHTTPBoundSessionCannotCloseOrOpenAnotherScope(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "session-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('bound','writer','p','synthetic bound'),('foreign','writer','p','synthetic foreign')`); err != nil {
		t.Fatal(err)
	}
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "bound"}, Mode: access.ReadOnly, Recall: true, Inject: true}
	if err := db.Access().SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	h := NewServer(Config{Sessions: session.NewService(session.Config{Store: db.Sessions()}), Access: db.Access(), HostSession: trustedFixture(policy)}).Handler()
	closeReq := httptest.NewRequest(http.MethodPost, "/v1/sessions/foreign/close", bytes.NewBufferString(`{"summary":"forged close"}`))
	closeW := httptest.NewRecorder()
	h.ServeHTTP(closeW, closeReq)
	if closeW.Code != http.StatusForbidden {
		t.Fatalf("cross-session close status=%d body=%s", closeW.Code, closeW.Body.String())
	}
	openReq := httptest.NewRequest(http.MethodPost, "/v1/sessions", bytes.NewBufferString(`{"agent_id":"writer","project":"other-project","goal":"forged resume"}`))
	openW := httptest.NewRecorder()
	h.ServeHTTP(openW, openReq)
	if openW.Code != http.StatusForbidden {
		t.Fatalf("cross-project session resume status=%d body=%s", openW.Code, openW.Body.String())
	}
	foreign, err := db.Sessions().Get(ctx, "foreign")
	if err != nil || foreign.EndedAt != nil {
		t.Fatalf("foreign session changed: %+v err=%v", foreign, err)
	}
}
