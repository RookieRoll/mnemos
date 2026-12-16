package mcp

import (
	"context"
	"errors"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
)

func TestManagedContinuityRejectsCrossSessionAndWrongWorkspace(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	identity := access.Identity{HostID: "host", SubjectID: "agent", ProjectID: "project", WorkspaceID: workspace.Key, HostInstance: "instance", SessionID: "session-a"}
	policy := access.Policy{Identity: identity, Mode: access.ReadOnly, Recall: true}
	effective, err := access.Resolve(policy, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	if err := validateBoundContinuity(bound, "agent", "session-a", root, root); err != nil {
		t.Fatalf("own checkpoint/recovery denied: %v", err)
	}
	if err := validateBoundContinuity(bound, "agent", "session-b", root, root); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("cross-session recovery error=%v", err)
	}
	if err := validateBoundContinuity(bound, "other-agent", "session-a", root, root); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("cross-subject recovery error=%v", err)
	}
	if err := validateBoundContinuity(bound, "agent", "session-a", t.TempDir(), t.TempDir()); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("wrong-workspace recovery error=%v", err)
	}
}
