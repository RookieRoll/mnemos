package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestMaintenanceEvidenceReviewIsScopedAndReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data", "memory.db")
	_, ctx := selectedConfig(t, "[storage]\npath = \""+filepath.ToSlash(path)+"\"\n")
	_ = captureStdout(t, func() {
		if err := runMaintenance(ctx, []string{"review-evidence", "--project", "p"}); err == nil {
			t.Fatal("review of a missing database succeeded")
		}
	})
	if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("review created the missing database directory: %v", err)
	}

	db, err := storage.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service := memory.NewService(memory.Config{Store: db.Observations()})
	future := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		project, agent, status string
		validFrom              *time.Time
	}{
		{"p", "default", "changed", nil},
		{"p", "default", "unavailable", nil},
		{"p", "default", "unverified", nil},
		{"other", "default", "changed", nil},
		{"p", "other", "changed", nil},
		{"p", "default", "changed", &future},
	} {
		m, err := service.Save(ctx, memory.SaveInput{
			Project: tc.project, AgentID: tc.agent, Title: "deployment guidance " + tc.status,
			Content: "deployment guidance " + tc.status, Type: memory.TypeConvention, ValidFrom: tc.validFrom,
			Evidence: []memory.EvidenceReference{{Locator: "https://example.invalid/deploy", Relation: "supports"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if tc.status == "unverified" {
			continue
		}
		if _, err := service.CheckEvidence(ctx, memory.EvidenceCheckInput{
			ObservationID: m.Observation.ID, EvidenceKey: m.Observation.Evidence[0].Key, Status: tc.status,
		}); err != nil {
			t.Fatal(err)
		}
	}
	dump := func() ([]storage.EvidenceReviewItem, bool) {
		t.Helper()
		raw := captureStdout(t, func() {
			if err := runMaintenance(ctx, []string{"review-evidence", "--project", "p"}); err != nil {
				t.Fatal(err)
			}
		})
		var out struct {
			Items     []storage.EvidenceReviewItem
			Truncated bool
		}
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
		return out.Items, out.Truncated
	}
	got, truncated := dump()
	if len(got) != 2 || truncated {
		t.Fatalf("review rows=%+v, truncated=%t", got, truncated)
	}
	statuses := map[string]bool{}
	for _, item := range got {
		statuses[item.Status] = true
		if item.CheckedAt == nil || item.Key == "" {
			t.Fatalf("review missing stored evidence metadata: %+v", item)
		}
	}
	if !statuses["changed"] || !statuses["unavailable"] {
		t.Fatalf("unexpected review statuses: %v", statuses)
	}
	var reads int
	if err := db.SQL().QueryRow("SELECT COALESCE(SUM(access_count),0) FROM observations").Scan(&reads); err != nil || reads != 0 {
		t.Fatalf("read counters mutated: %d, %v", reads, err)
	}
}
