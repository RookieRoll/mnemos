package storage

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/native"
)

func TestDualNativeSearchStopwordsAndPathTop5Interference(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	root := t.TempDir()
	memDir := filepath.Join(root, "projects", "proj", "memory")
	if err := os.MkdirAll(memDir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(memDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("user.md", "---\nname: Configure account setting\ndescription: How to configure user_name\n---\nconfigure user_name and keep it stable")
	write("path.md", "---\nname: Secret file location\ndescription: Open the referenced file\n---\n"+`how do I open C:\Users\alice\secret.txt`)
	for i := 0; i < 8; i++ {
		write(fmt.Sprintf("noise-%d.md", i), fmt.Sprintf("---\nname: How do I note %d\n---\nhow do I fill i do how", i))
	}
	fixed := time.Date(2026, 12, 19, 15, 0, 0, 0, time.UTC)
	svc := native.NewService(native.Config{Store: db.Native(), Roots: []string{root}, Clock: func() time.Time { return fixed }})
	if stats, err := svc.Sync(ctx); err != nil || stats.Updated == 0 {
		t.Fatalf("sync native docs: stats=%+v err=%v", stats, err)
	}
	for _, tc := range []struct {
		query  string
		target string
	}{
		{"how do I configure user_name", "term-target-user"},
		{`how do I open C:\Users\alice\secret.txt`, "term-target-path"},
	} {
		hits, err := svc.Search(ctx, native.SearchInput{Query: tc.query, Project: "proj", Limit: 5})
		if err != nil {
			t.Fatalf("native search %q: %v", tc.query, err)
		}
		if len(hits) == 0 || hits[0].Name == "" {
			t.Fatalf("backend=%s query %q produced no hits", b.kind, tc.query)
		}
		matched := false
		for _, h := range hits {
			if h.Project != "proj" {
				t.Fatalf("backend=%s query %q leaked project %s", b.kind, tc.query, h.Project)
			}
			if h.Name == "Configure account setting" {
				matched = true
			}
			if len(h.Name) >= 8 && h.Name[:8] == "How do I" {
				t.Fatalf("backend=%s query %q stopword interference hit %q in top5=%v", b.kind, tc.query, h.Name, hitNames(hits))
			}
		}
		if tc.target == "term-target-user" && (len(hits) != 1 || hits[0].Name != "Configure account setting") {
			t.Fatalf("backend=%s query %q top5=%v, want only Configure account setting", b.kind, tc.query, hitNames(hits))
		}
		if tc.target == "term-target-path" && (len(hits) != 1 || hits[0].Name != "Secret file location") {
			t.Fatalf("backend=%s query %q top5=%v, want only Secret file location", b.kind, tc.query, hitNames(hits))
		}
		t.Logf("backend=%s query=%q top5=%v interference=0", b.kind, tc.query, hitNames(hits))
		_ = matched
	}
}

func hitNames(hits []native.Hit) []string {
	names := make([]string, 0, len(hits))
	for _, h := range hits {
		names = append(names, h.Name)
	}
	return names
}
