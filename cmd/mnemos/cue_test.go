package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestLogicalExportWarnsAboutCueBindings(t *testing.T) {
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(t.TempDir(), "export.db"))+"\"\n")
	export := func() (snapshot, string) {
		t.Helper()
		var dump string
		warning := continuityStderr(t, func() {
			dump = captureStdout(t, func() {
				if err := runExport(ctx, nil); err != nil {
					t.Fatal(err)
				}
			})
		})
		var snap snapshot
		if err := json.Unmarshal([]byte(dump), &snap); err != nil {
			t.Fatalf("export stdout must be JSON: %v", err)
		}
		return snap, warning
	}
	if _, warning := export(); strings.Contains(warning, "action cue bindings") {
		t.Fatalf("empty store produced a cue warning: %s", warning)
	}
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	saved, err := d.mem.Save(ctx, memory.SaveInput{
		Project: "p", Title: "Review migration", Content: "Review migration before committing",
		Type: memory.TypeConvention, Cues: []string{"cmd:git commit"},
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, warning := export()
	if !strings.Contains(warning, "omits action cue bindings") || !strings.Contains(warning, "mnemos backup") {
		t.Fatalf("export missed the cue backup warning: %s", warning)
	}
	if len(snap.Observations) != 1 || snap.Observations[0].ID != saved.Observation.ID {
		t.Fatalf("export did not preserve the observation: %+v", snap.Observations)
	}
}

func TestCueCLIImportAndPreviewHasNoDeliveryEffect(t *testing.T) {
	root := t.TempDir()
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(root, "cue.db"))+"\"\n")
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	result, err := d.mem.Save(ctx, memory.SaveInput{AgentID: "default", Project: "p", Title: "Review migrations", Content: "Review migration changes before commit", Type: memory.TypeConvention})
	if err != nil {
		t.Fatal(err)
	}
	before := func(table string) int {
		t.Helper()
		var n int
		if err := d.db.SQL().QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	bindings := filepath.Join(root, "cues.txt")
	if err := os.WriteFile(bindings, []byte("# cues\n"+result.Observation.ID+" path:**/migrations/*.sql\n"+result.Observation.ID+" cmd:git commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runCue(ctx, []string{"import", bindings, "--project", "p"}); err != nil {
		t.Fatal(err)
	}
	if got := before("observation_cues"); got != 2 {
		t.Fatalf("imported %d cues", got)
	}
	baselineInjections, baselineEvents := before("injections"), before("delivery_events")
	for _, args := range [][]string{{"test", "--project", "p", "--cmd", "git commit -m test"}, {"test", "--project", "p", "--path", "src/migrations/001.sql"}} {
		out := captureStdout(t, func() {
			if err := runCue(ctx, args); err != nil {
				t.Fatal(err)
			}
		})
		if !strings.Contains(out, result.Observation.ID) {
			t.Fatalf("preview %v: %q", args, out)
		}
	}
	if got := before("injections"); got != baselineInjections {
		t.Fatalf("preview recorded injection: %d", got)
	}
	if got := before("delivery_events"); got != baselineEvents {
		t.Fatalf("preview recorded delivery: %d", got)
	}
	if err := runCue(ctx, []string{"rm", result.Observation.ID, "cmd:git commit", "--project", "p"}); err != nil {
		t.Fatal(err)
	}
	if got := before("observation_cues"); got != 1 {
		t.Fatalf("removal left %d cues", got)
	}
	if err := d.db.Close(); err != nil {
		t.Fatal(err)
	}
}
