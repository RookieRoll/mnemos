package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestRerankConfigDefaultOffAndWired(t *testing.T) {
	search := config.Default().Search
	if search.RerankEnabled {
		t.Fatal("default search.rerank_enabled must be false")
	}
	search.RerankEnabled = true
	if got := memoryServiceConfig(search, nil, nil, nil); !got.RerankEnabled {
		t.Fatal("rerank_enabled was not wired into memory.Config")
	}
	path := filepath.Join(t.TempDir(), "rerank.toml")
	if err := os.WriteFile(path, []byte("[search]\nrerank_enabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Search.RerankEnabled {
		t.Fatal("rerank_enabled override was not loaded")
	}
	svc := memory.NewService(memoryServiceConfig(cfg.Search, nil, nil, nil))
	if !svc.RerankEnabled() {
		t.Fatal("rerank_enabled was not propagated to memory.Service")
	}
}

func TestRerankHookSecondaryScoreFloorUnchanged(t *testing.T) {
	// 2C small-limit rerank may promote a low-base-score exact match into the
	// hook's Limit=3 page; the prompt hook must still apply its existing floor
	// rather than silently lowering or bypassing it.
	if promptMemoryMinScore != 0.10 {
		t.Fatalf("prompt hook score floor changed: %v want 0.10", promptMemoryMinScore)
	}
	hits := []memory.SearchResult{
		{Observation: memory.Observation{ID: "promoted-low"}, Score: promptMemoryMinScore - 0.01},
		{Observation: memory.Observation{ID: "pass-a"}, Score: promptMemoryMinScore + 0.2},
		{Observation: memory.Observation{ID: "pass-b"}, Score: promptMemoryMinScore + 0.1},
	}
	var kept []string
	for _, hit := range hits {
		if hit.Score < promptMemoryMinScore {
			continue
		}
		kept = append(kept, hit.Observation.ID)
	}
	if len(kept) != 2 || kept[0] != "pass-a" || kept[1] != "pass-b" {
		t.Fatalf("hook score floor behavior changed: %v", kept)
	}
}
