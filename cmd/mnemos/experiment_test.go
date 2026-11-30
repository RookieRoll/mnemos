package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/experiment"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestExperimentBlindExportAndRepeatableScore(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "blind.json")
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(filepath.Join(root, "lab.db"))+"\"\n[experiment]\nenabled = true\nversion = \"v1\"\nstart = \"2026-01-01T00:00:00Z\"\ncollect_prompts = true\nretention = \"24h\"\nexport_path = \""+filepath.ToSlash(path)+"\"\n")
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	obs, err := d.mem.Save(ctx, memory.SaveInput{Project: "lab", Title: "Lab memory", Content: "Useful facts", Type: memory.TypeConvention, Importance: 8})
	if err != nil {
		t.Fatal(err)
	}
	if err := delivery.NewRecorder(d.db.Deliveries(), nil).Record(ctx, delivery.Decision{
		Channel: "prompt_hook", HostSessionID: "host1", Project: "lab", Arm: "push", PolicyVersion: "v1",
		CandidateIDs: []string{obs.Observation.ID}, DisplayedIDs: []string{obs.Observation.ID},
		Input: &delivery.RawInput{Kind: "prompt", Content: "How does the lab work?", Retention: time.Hour},
	}, "Lab memory"); err != nil {
		t.Fatal(err)
	}
	d.close()
	captureStdout(t, func() {
		if err := runExperiment(ctx, []string{"sample", "--seed", "42"}); err != nil {
			t.Fatal(err)
		}
	})
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(first), "push") || strings.Contains(string(first), "Injected") || strings.Contains(string(first), "Score") {
		t.Fatalf("blind sample leaked scoring state: %s", first)
	}
	captureStdout(t, func() {
		if err := runExperiment(ctx, []string{"sample", "--seed", "42"}); err != nil {
			t.Fatal(err)
		}
	})
	second, err := os.ReadFile(path)
	if err != nil || string(first) != string(second) {
		t.Fatalf("sample changed: %v", err)
	}
	var pairs []experiment.Pair
	if err := json.Unmarshal(first, &pairs); err != nil || len(pairs) != 1 {
		t.Fatalf("pairs=%v err=%v", pairs, err)
	}
	label := true
	pairs[0].Relevant = &label
	labelPath := filepath.Join(root, "labels.json")
	if err := writeJSONFile(labelPath, pairs); err != nil {
		t.Fatal(err)
	}
	score := func() string {
		return captureStdout(t, func() {
			if err := runExperiment(ctx, []string{"score", "--labels", labelPath}); err != nil {
				t.Fatal(err)
			}
		})
	}
	if a, b := score(), score(); a != b || !strings.Contains(a, "\"Labelled\":1") {
		t.Fatalf("score mismatch: %q %q", a, b)
	}
}
