package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/continuityflow"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestManagedResumeContextRequiresRecall(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "mcp-recall.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	flow := continuityflow.New(continuityflow.Config{Core: continuity.New(continuity.Config{Store: db.Continuity()})})
	s := &Server{cfg: Config{Continuity: flow}}
	root := t.TempDir()
	workspace, err := (continuity.LocalResolver{}).Resolve(ctx, root, root)
	if err != nil {
		t.Fatal(err)
	}
	identity := access.Identity{HostID: "host", SubjectID: "agent", ProjectID: "project", WorkspaceID: workspace.Key, HostInstance: "instance", SessionID: "session-a"}
	effective, err := access.Resolve(access.Policy{Identity: identity, Mode: access.ReadOnly, Recall: false}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	result, _, err := s.handleResumeContext(bound, nil, continuity.ContextInput{ProtocolVersion: 1, AgentID: "agent", SessionID: "session-a", CWD: root, WorkspaceRoot: root})
	if err != nil || result == nil || !result.IsError || len(result.Content) == 0 {
		t.Fatalf("resume context result=%+v err=%v", result, err)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(result.Content[0].(*mcpsdk.TextContent).Text), &body); err != nil || body["code"] != "denied" {
		t.Fatalf("resume context body=%v err=%v", body, err)
	}
}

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
