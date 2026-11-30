package continuity_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/continuity"
)

func TestContinuityOpenDefaultsKnowledgeProjectWithoutChangingWorkspaceKey(t *testing.T) {
	h := newHarness(t)
	base := t.TempDir()
	main := filepath.Join(base, "main-project")
	gitdir := filepath.Join(main, ".git", "worktrees", "feature")
	if err := os.MkdirAll(gitdir, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(base, "different-worktree-name")
	if err := os.MkdirAll(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+gitdir), 0o600); err != nil {
		t.Fatal(err)
	}
	h.resolver.workspace = continuity.Workspace{Key: "linked-workspace-key", Root: linked}
	opened, err := h.svc.Open(context.Background(), continuity.OpenInput{ProtocolVersion: 1, HarnessKind: "test", StartKey: "linked-default"})
	if err != nil || opened.Project != "main-project" || opened.WorkspaceRoot != linked {
		t.Fatalf("linked default: %+v %v", opened, err)
	}
	explicit, err := h.svc.Open(context.Background(), continuity.OpenInput{ProtocolVersion: 1, HarnessKind: "test", StartKey: "linked-explicit", Project: "custom"})
	if err != nil || explicit.Project != "custom" || explicit.WorkspaceRoot != linked {
		t.Fatalf("explicit project: %+v %v", explicit, err)
	}
}
