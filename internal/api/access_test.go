package api

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
)

type accessRepoFixture struct{ policy access.Policy }

func (r accessRepoFixture) Policy(_ context.Context, id string) (access.Policy, error) {
	if id != r.policy.Identity.SessionID {
		return access.Policy{}, sql.ErrNoRows
	}
	return r.policy, nil
}
func (r accessRepoFixture) SavePolicy(context.Context, access.Policy) error { return nil }

func TestHTTPHostSessionBindsTrustedPolicyAfterAuth(t *testing.T) {
	policy := access.Policy{Identity: access.Identity{HostID: "h", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "i", SessionID: "s"}, Mode: access.ReadWrite, WriterID: "writer", Recall: true, Capture: true}
	s := NewServer(Config{Access: accessRepoFixture{policy}, HostSession: func(*http.Request) (string, string, string, bool, error) { return "s", "writer", "p", true, nil }})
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

func TestHTTPHostSessionCanPreserveLegacyUnboundRequest(t *testing.T) {
	s := NewServer(Config{HostSession: func(*http.Request) (string, string, string, bool, error) { return "", "", "", false, nil }})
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
