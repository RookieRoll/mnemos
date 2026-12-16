package continuity_test

import (
	"context"
	"errors"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/continuity"
)

func managedContinuityContext(t *testing.T, sessionID, subject, project, workspaceKey string) context.Context {
	t.Helper()
	effective, err := access.Resolve(access.Policy{
		Identity: access.Identity{HostID: "host", SubjectID: subject, ProjectID: project, WorkspaceID: workspaceKey, HostInstance: "instance", SessionID: sessionID},
		Mode:     access.ReadOnly, Recall: true,
	}, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	return access.WithEffective(context.Background(), effective)
}

func TestManagedContinuityVisibilityUsesTrustedBindingAndExplicitSharing(t *testing.T) {
	h := newHarness(t)
	open := func(agent, project, key string) *continuity.OpenResult {
		t.Helper()
		out, err := h.svc.Open(context.Background(), continuity.OpenInput{ProtocolVersion: 1, AgentID: agent, Project: project, HarnessKind: "test", HostSessionID: "host", StartKey: key})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	a := open("default", "P", "managed-a")
	in := checkpoint(a.SessionID, "managed-a-save", 0)
	in.AgentID, in.Visibility, in.Payload.Summary = "default", "owner", "private-managed-A"
	if _, err := h.svc.Checkpoint(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	b := open("default", "P", "managed-b")
	q := open("default", "Q", "managed-q")
	c := open("delegate", "P", "managed-c")
	bCtx := managedContinuityContext(t, b.SessionID, "default", "P", h.resolver.workspace.Key)
	qCtx := managedContinuityContext(t, q.SessionID, "default", "Q", h.resolver.workspace.Key)
	cCtx := managedContinuityContext(t, c.SessionID, "delegate", "P", h.resolver.workspace.Key)

	read := func(ctx context.Context, in continuity.ContextInput) (*continuity.ContextResult, error) {
		t.Helper()
		return h.svc.Context(ctx, in)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		id   string
	}{
		{"same-project new task", bCtx, b.SessionID},
		{"same-root other project", qCtx, q.SessionID},
		{"same-project delegate", cCtx, c.SessionID},
	} {
		out, err := read(tc.ctx, continuity.ContextInput{ProtocolVersion: 1, SessionID: tc.id, CWD: "test-root"})
		if err != nil || out.Status != "none" || len(out.Candidates) != 0 || out.Source != nil {
			t.Fatalf("%s default read=%+v err=%v", tc.name, out, err)
		}
		if _, err := read(tc.ctx, continuity.ContextInput{ProtocolVersion: 1, SessionID: tc.id, SourceSessionID: a.SessionID, CWD: "test-root"}); !errors.Is(err, continuity.ErrUnavailable) {
			t.Fatalf("%s explicit source err=%v", tc.name, err)
		}
	}
	if _, err := read(bCtx, continuity.ContextInput{ProtocolVersion: 1, SessionID: b.SessionID, AgentID: "other", CWD: "test-root"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("conflicting subject label err=%v", err)
	}
	if _, err := read(bCtx, continuity.ContextInput{ProtocolVersion: 1, SessionID: a.SessionID, CWD: "test-root"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("bound session mismatch err=%v", err)
	}
	ownIn := checkpoint(b.SessionID, "managed-b-save", 0)
	ownIn.AgentID, ownIn.Payload.Summary = "default", "own-managed-B"
	saved, err := h.svc.Checkpoint(bCtx, ownIn)
	if err != nil || saved.Status != "applied" {
		t.Fatalf("own checkpoint save=%+v err=%v", saved, err)
	}
	own, err := read(bCtx, continuity.ContextInput{ProtocolVersion: 1, SessionID: b.SessionID, SourceSessionID: b.SessionID, CWD: "test-root"})
	if err != nil || own.Status != "selected" || own.Source == nil || own.Source.Payload == nil || own.Source.Payload.Summary != "own-managed-B" {
		t.Fatalf("own explicit source=%+v err=%v", own, err)
	}
	if _, err := h.svc.Checkpoint(bCtx, checkpoint(a.SessionID, "managed-b-takeover", 1)); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("bound session mutation err=%v", err)
	}

	in = checkpoint(a.SessionID, "managed-a-share", 1)
	in.AgentID, in.Visibility, in.Payload.Task, in.Payload.Summary = "default", "workspace", "shared", "shared-managed-A"
	if _, err := h.svc.Checkpoint(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		id   string
	}{
		{"same-project same-subject", bCtx, b.SessionID},
		{"same-project cross-subject", cCtx, c.SessionID},
	} {
		out, err := read(tc.ctx, continuity.ContextInput{ProtocolVersion: 1, SessionID: tc.id, SourceSessionID: a.SessionID, CWD: "test-root"})
		if err != nil || out.Status != "selected" || out.Source == nil || out.Source.Payload == nil || out.Source.Payload.Summary != "shared-managed-A" {
			t.Fatalf("%s shared source=%+v err=%v", tc.name, out, err)
		}
	}
	if _, err := read(qCtx, continuity.ContextInput{ProtocolVersion: 1, SessionID: q.SessionID, SourceSessionID: a.SessionID, CWD: "test-root"}); !errors.Is(err, continuity.ErrUnavailable) {
		t.Fatalf("shared source crossed project: %v", err)
	}

	in = checkpoint(a.SessionID, "managed-a-revoke", 2)
	in.AgentID, in.Visibility, in.Payload.Summary = "default", "owner", "private-again"
	if _, err := h.svc.Checkpoint(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		id   string
	}{
		{"same-project same-subject after revoke", bCtx, b.SessionID},
		{"same-project cross-subject after revoke", cCtx, c.SessionID},
		{"same-root other project after revoke", qCtx, q.SessionID},
	} {
		if _, err := read(tc.ctx, continuity.ContextInput{ProtocolVersion: 1, SessionID: tc.id, SourceSessionID: a.SessionID, CWD: "test-root"}); !errors.Is(err, continuity.ErrUnavailable) {
			t.Fatalf("%s explicit source err=%v", tc.name, err)
		}
	}
}
