package project_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/project"
)

func TestResolveKnowledgeProjectAcrossRepositoryShapes(t *testing.T) {
	base := t.TempDir()
	main := filepath.Join(base, "main-repo")
	if err := os.MkdirAll(filepath.Join(main, ".git", "worktrees", "feature"), 0o700); err != nil {
		t.Fatal(err)
	}
	subdir := filepath.Join(main, "internal", "storage")
	if err := os.MkdirAll(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(base, "feature-worktree")
	if err := os.MkdirAll(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "worktrees", "feature")), 0o600); err != nil {
		t.Fatal(err)
	}
	clone := filepath.Join(base, "independent-clone")
	if err := os.MkdirAll(filepath.Join(clone, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	sameNameClone := filepath.Join(base, "other-location", "main-repo")
	if err := os.MkdirAll(filepath.Join(sameNameClone, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	submodule := filepath.Join(main, "vendor", "submodule")
	if err := os.MkdirAll(submodule, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(submodule, ".git"), []byte("gitdir: "+filepath.Join(main, ".git", "modules", "submodule")), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(base, "plain")
	if err := os.MkdirAll(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, explicit, cwd, want string }{
		{"root", "", main, "main-repo"},
		{"subdirectory", "", subdir, "main-repo"},
		{"linked worktree", "", linked, "main-repo"},
		{"independent clone", "", clone, "independent-clone"},
		{"independent clone with same label", "", sameNameClone, "main-repo"},
		{"submodule", "", submodule, "submodule"},
		{"non git", "", plain, "plain"},
		{"explicit project", "chosen", linked, "chosen"},
		{"home", "", base, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := project.Resolve(tc.explicit, tc.cwd, base); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
