package native_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestConfiguredNativeRootSyncModifyDeleteAndRebuild(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	root, other := filepath.Join(base, "claude-a"), filepath.Join(base, "claude-b")
	write := func(root, repo, name, body string) string {
		t.Helper()
		dir := filepath.Join(root, "projects", repo, "memory")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	note := write(root, "project-a", "rule.md", "---\nname: Database rule\ndescription: Keep migrations safe\n---\nUse transactions for migrations")
	write(other, "project-b", "secret.md", "Other root private note")
	write(root, "project-a", "MEMORY.md", "ignored overview")
	write(root, "project-a", "plain.txt", "ignored nonmarkdown")
	write(root, "-tmp-fixture", "fixture.md", "ignored test fixture")
	write(root, "project-a", "huge.md", strings.Repeat("x", 257<<10))
	before, err := os.ReadFile(note)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(note)
	if err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(ctx, filepath.Join(base, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	index := native.NewService(native.Config{Store: db.Native(), Roots: []string{root}})
	stats, err := index.Sync(ctx)
	if err != nil || stats.Updated != 1 || stats.Scanned != 1 {
		t.Fatalf("initial sync: %+v %v", stats, err)
	}
	count := func() int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRow(`SELECT count(*) FROM native_docs`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 1 {
		t.Fatalf("indexed %d notes", count())
	}
	stats, err = index.Sync(ctx)
	if err != nil || stats.Updated != 0 || stats.Removed != 0 {
		t.Fatalf("unchanged sync: %+v %v", stats, err)
	}
	after, err := os.ReadFile(note)
	if err != nil || string(after) != string(before) {
		t.Fatalf("source modified: %v", err)
	}
	afterInfo, err := os.Stat(note)
	if err != nil || !afterInfo.ModTime().Equal(info.ModTime()) {
		t.Fatalf("source mtime modified: %v", err)
	}
	if err := os.WriteFile(note, []byte("---\nname: Updated rule\n---\nUse savepoints for migrations"), 0o600); err != nil {
		t.Fatal(err)
	}
	next := info.ModTime().Add(2 * time.Second)
	if err := os.Chtimes(note, next, next); err != nil {
		t.Fatal(err)
	}
	stats, err = index.Sync(ctx)
	if err != nil || stats.Updated != 1 {
		t.Fatalf("modified sync: %+v %v", stats, err)
	}
	var body string
	if err := db.SQL().QueryRow(`SELECT body FROM native_docs WHERE path=?`, note).Scan(&body); err != nil || !strings.Contains(body, "savepoints") {
		t.Fatalf("updated body %q: %v", body, err)
	}
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}
	stats, err = index.Sync(ctx)
	if err != nil || stats.Removed != 1 || count() != 0 {
		t.Fatalf("deleted sync: %+v %v", stats, err)
	}
	write(root, "project-a", "new.md", "New indexed note")
	stats, err = index.Rebuild(ctx)
	if err != nil || stats.Updated != 1 || count() != 1 {
		t.Fatalf("rebuild: %+v %v", stats, err)
	}
	var rootInDB string
	if err := db.SQL().QueryRow(`SELECT root FROM native_docs`).Scan(&rootInDB); err != nil || rootInDB != root {
		t.Fatalf("root isolation: %q %v", rootInDB, err)
	}
}
