package mcp_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/mcp"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestMNemosSearchLowConfidenceResponseField(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "mcp-low-confidence.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	off := newHarnessWith(t, func(cfg *mcp.Config) {
		cfg.Memory = memory.NewService(memory.Config{Store: db.Observations()})
	})
	off.call("mnemos_save", map[string]any{
		"title": "database migration", "content": "migrateunique database migration append only scripts",
		"type": "convention", "project": "proj",
	})
	_, offText := off.call("mnemos_search", map[string]any{"query": "migrateunique", "project": "proj"})
	var offResp map[string]any
	if err := json.Unmarshal([]byte(offText), &offResp); err != nil {
		t.Fatal(err)
	}
	if len(offResp["results"].([]any)) == 0 {
		t.Fatalf("default search returned no results: %s", offText)
	}
	if _, present := offResp["low_confidence_reason"]; present || strings.Contains(offText, "low_confidence") {
		t.Fatalf("default disabled search must stay unchanged: %s", offText)
	}

	high := newHarnessWith(t, func(cfg *mcp.Config) {
		cfg.Memory = memory.NewService(memory.Config{Store: db.Observations(), LowConfidenceThreshold: 1.19})
	})
	_, highText := high.call("mnemos_search", map[string]any{"query": "migrateunique", "project": "proj"})
	var highResp map[string]any
	if err := json.Unmarshal([]byte(highText), &highResp); err != nil {
		t.Fatal(err)
	}
	if results, ok := highResp["results"].([]any); !ok || len(results) != 0 {
		t.Fatalf("gated search must return empty results array: %s", highText)
	}
	if highResp["low_confidence"] != true || highResp["low_confidence_reason"] != "below_threshold" {
		t.Fatalf("gated search missing optional low-confidence reason: %s", highText)
	}
}
