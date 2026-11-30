package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNativeCLISyncUsesOnlySelectedTOMLRoot(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "claude")
	dir := filepath.Join(root, "projects", "app", "memory")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rule.md"), []byte("Selected root note"), 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(base, "other", "projects", "app", "memory")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "secret.md"), []byte("Other root secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, disabled := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(base, "index.db"))+"\"\n")
	if err := runNative(disabled, []string{"sync"}); err == nil {
		t.Fatal("disabled index accepted sync")
	}
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(base, "index.db"))+"\"\n[native_memory]\nenabled = true\nroot = \""+filepath.ToSlash(root)+"\"\n")
	out := captureStdout(t, func() {
		if err := runNative(ctx, []string{"sync"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(out, "updated=1") {
		t.Fatalf("sync output: %s", out)
	}
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	var count int
	if err := d.db.SQL().QueryRow(`SELECT count(*) FROM native_docs`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("indexed %d notes: %v", count, err)
	}
	search := captureStdout(t, func() {
		if err := runNative(ctx, []string{"search", "Selected", "--project", "app"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(search, "Selected root note") || strings.Contains(search, "Other root secret") {
		t.Fatalf("scoped CLI search: %s", search)
	}
	var id string
	if err := d.db.SQL().QueryRow(`SELECT id FROM native_docs`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	read := captureStdout(t, func() {
		if err := runNative(ctx, []string{"get", id, "--project", "app"}); err != nil {
			t.Fatal(err)
		}
	})
	if !strings.Contains(read, "Selected root note") || !strings.Contains(read, "status=ok") {
		t.Fatalf("CLI native read: %s", read)
	}
	if err := runNative(ctx, []string{"rebuild"}); err != nil {
		t.Fatal(err)
	}
}
