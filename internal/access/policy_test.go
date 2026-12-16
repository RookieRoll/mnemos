package access

import (
	"errors"
	"testing"
)

func TestResolveIntersectsTrustedIdentityAndPolicy(t *testing.T) {
	id := Identity{HostID: "host", SubjectID: "writer", ProjectID: "p", WorkspaceID: "w", HostInstance: "h1", SessionID: "s1"}
	tests := []struct {
		name    string
		policy  Policy
		request RequestScope
		write   bool
		read    bool
		denied  bool
	}{
		{"writer enabled", Policy{Identity: id, Mode: ReadWrite, WriterID: "writer", Recall: true}, RequestScope{}, true, true, false},
		{"read only", Policy{Identity: id, Mode: ReadOnly, WriterID: "writer", Recall: true}, RequestScope{}, false, true, false},
		{"wrong designated writer", Policy{Identity: id, Mode: ReadWrite, WriterID: "other", Recall: true}, RequestScope{}, false, true, false},
		{"closed", Policy{Identity: id, Mode: Closed, Recall: true}, RequestScope{}, false, false, false},
		{"model cannot switch project", Policy{Identity: id, Mode: ReadWrite, WriterID: "writer"}, RequestScope{ProjectID: "other"}, false, false, true},
		{"model cannot switch subject", Policy{Identity: id, Mode: ReadWrite, WriterID: "writer"}, RequestScope{SubjectID: "other"}, false, false, true},
		{"unbound identity", Policy{Mode: ReadWrite}, RequestScope{}, false, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.policy.Identity = id
			if tt.name == "unbound identity" {
				tt.policy.Identity = Identity{}
			}
			got, err := Resolve(tt.policy, tt.request)
			if tt.denied {
				if !errors.Is(err, ErrDenied) {
					t.Fatalf("error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Write != tt.write || got.Recall != tt.read {
				t.Fatalf("effective scope = %+v", got)
			}
		})
	}
}

func TestResolveSeparatesStableSessionIdentities(t *testing.T) {
	base := Identity{HostID: "host", SubjectID: "a", ProjectID: "p", WorkspaceID: "w", HostInstance: "instance", SessionID: "session-a"}
	other := base
	other.SessionID = "session-b"
	a, err := Resolve(Policy{Identity: base, Mode: ReadOnly, Recall: true}, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	b, err := Resolve(Policy{Identity: other, Mode: ReadOnly, Recall: true}, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Identity.SessionID == b.Identity.SessionID {
		t.Fatal("session scopes collapsed")
	}
}
