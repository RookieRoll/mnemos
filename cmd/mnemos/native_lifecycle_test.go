package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestNativeProjectionStaysOutsideObservationLifecycleAndExport(t *testing.T) {
	root := t.TempDir()
	notes := filepath.Join(root, "claude", "projects", "app", "memory")
	if err := os.MkdirAll(notes, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notes, "rule.md"), []byte("Native-only lifecycle marker"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(root, "native.db"))+"\"\n[native_memory]\nenabled=true\nroot=\""+filepath.ToSlash(filepath.Join(root, "claude"))+"\"\n")
	if err := runNative(ctx, []string{"sync"}); err != nil {
		t.Fatal(err)
	}
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"normal observation", "normal observation revised"} {
		if _, err := d.mem.Save(ctx, memory.SaveInput{Project: "app", Title: title, Content: "normal content", Type: memory.TypeConvention}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := d.mem.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	d.close()
	if err := runDream(ctx, nil); err != nil {
		t.Fatal(err)
	}
	d, err = loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var nativeCount, observationCount int
	if err := d.db.SQL().QueryRow(`SELECT count(*) FROM native_docs`).Scan(&nativeCount); err != nil {
		t.Fatal(err)
	}
	if err := d.db.SQL().QueryRow(`SELECT count(*) FROM observations WHERE content LIKE '%Native-only lifecycle marker%'`).Scan(&observationCount); err != nil {
		t.Fatal(err)
	}
	d.close()
	if nativeCount != 1 || observationCount != 0 {
		t.Fatalf("native=%d observation=%d", nativeCount, observationCount)
	}
	export := captureStdout(t, func() {
		if err := runExport(ctx, nil); err != nil {
			t.Fatal(err)
		}
	})
	if strings.Contains(export, "Native-only lifecycle marker") || strings.Contains(export, "native_docs") {
		t.Fatalf("native projection entered logical export: %s", export)
	}
}
