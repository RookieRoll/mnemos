// Package project resolves a default knowledge label from a working tree.
// This label is not a continuity workspace identity or authorization token.
package project

import (
	"os"
	"path/filepath"
	"strings"
)

// Resolve returns an explicit label unchanged, otherwise the repository's
// main checkout name for a subdirectory or linked worktree. A submodule is
// its own project; a non-Git directory keeps its basename. The home and
// filesystem root do not imply a knowledge project.
func Resolve(explicit, cwd, home string) string {
	if explicit != "" {
		return explicit
	}
	if cwd == "" {
		return ""
	}
	cwd = filepath.Clean(cwd)
	if filepath.Dir(cwd) == cwd || home != "" && cwd == filepath.Clean(home) {
		return ""
	}
	for cur := cwd; ; cur = filepath.Dir(cur) {
		if cur == filepath.Clean(home) || filepath.Dir(cur) == cur {
			return filepath.Base(cwd)
		}
		gitPath := filepath.Join(cur, ".git")
		info, err := os.Lstat(gitPath)
		if err != nil {
			continue
		}
		if info.IsDir() {
			return filepath.Base(cur)
		}
		if main := worktreeMain(gitPath); main != "" {
			return filepath.Base(main)
		}
		return filepath.Base(cur)
	}
}

func worktreeMain(gitFile string) string {
	data, err := os.ReadFile(gitFile)
	if err != nil {
		return ""
	}
	target, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return ""
	}
	target = strings.TrimSpace(target)
	if !filepath.IsAbs(target) {
		target = filepath.Join(filepath.Dir(gitFile), target)
	}
	worktrees := filepath.Dir(filepath.Clean(target))
	gitDir := filepath.Dir(worktrees)
	if filepath.Base(worktrees) != "worktrees" || filepath.Base(gitDir) != ".git" {
		return ""
	}
	return filepath.Dir(gitDir)
}
