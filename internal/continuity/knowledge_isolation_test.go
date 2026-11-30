package continuity_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/continuity"
	"github.com/polyxmedia/mnemos/internal/session"
)

func TestSharedKnowledgeLabelDoesNotAuthorizeOtherWorktreeOrLegacySession(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	base := t.TempDir()
	main := filepath.Join(base, "shared-repo")
	gitdir := filepath.Join(main, ".git", "worktrees", "feature")
	if err := os.MkdirAll(gitdir, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(base, "feature-name")
	if err := os.MkdirAll(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+gitdir), 0o600); err != nil {
		t.Fatal(err)
	}
	h.resolver.workspace = continuity.Workspace{Key: "root-main", Root: main}
	a, err := h.svc.Open(ctx, continuity.OpenInput{ProtocolVersion: 1, AgentID: "alice", HarnessKind: "test", StartKey: "main"})
	if err != nil {
		t.Fatal(err)
	}
	saved := checkpoint(a.SessionID, "main-checkpoint", 0)
	saved.AgentID, saved.Visibility = "alice", "workspace"
	if _, err := h.svc.Checkpoint(ctx, saved); err != nil {
		t.Fatal(err)
	}
	legacy, err := session.NewService(session.Config{Store: h.db.Sessions()}).Open(ctx, session.OpenInput{AgentID: "alice", Project: a.Project, HostSessionID: "old-unbound"})
	if err != nil {
		t.Fatal(err)
	}
	h.resolver.workspace = continuity.Workspace{Key: "root-linked", Root: linked}
	b, err := h.svc.Open(ctx, continuity.OpenInput{ProtocolVersion: 1, AgentID: "alice", HarnessKind: "test", StartKey: "linked"})
	if err != nil {
		t.Fatal(err)
	}
	if a.Project != "shared-repo" || b.Project != a.Project || a.WorkspaceKey == b.WorkspaceKey {
		t.Fatalf("knowledge/workspace identities: main=%+v linked=%+v", a, b)
	}
	out, err := h.svc.Context(ctx, continuity.ContextInput{ProtocolVersion: 1, AgentID: "alice", SessionID: b.SessionID, ResumeIntent: true})
	if err != nil || out.Status != "none" {
		t.Fatalf("other workspace offered checkpoint: %+v %v", out, err)
	}
	for _, sourceID := range []string{a.SessionID, legacy.ID} {
		if _, err := h.svc.Context(ctx, continuity.ContextInput{ProtocolVersion: 1, AgentID: "alice", SessionID: b.SessionID, SourceSessionID: sourceID}); !errors.Is(err, continuity.ErrUnavailable) {
			t.Fatalf("source %s accessible: %v", sourceID, err)
		}
	}
	stolen := checkpoint(a.SessionID, "linked-hijack", 1)
	stolen.AgentID = "alice"
	if _, err := h.svc.Checkpoint(ctx, stolen); !errors.Is(err, continuity.ErrUnavailable) {
		t.Fatalf("cross-worktree checkpoint accepted: %v", err)
	}
}
