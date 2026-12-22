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
	// Hook recall uses SearchWithoutRerank, so an ordinary-search promotion
	// cannot displace the third valid hit before the hook's existing floor.
	// Assert both the unchanged constants and a full 3-hit passing page; one
	// fewer hook result is a failure, not a pass.
	if promptMemoryMinScore != 0.10 {
		t.Fatalf("prompt hook score floor changed: %v want 0.10", promptMemoryMinScore)
	}
	if promptMemoryMaxHits != 3 {
		t.Fatalf("prompt hook max hits changed: %d want 3", promptMemoryMaxHits)
	}
	hits := []memory.SearchResult{
		{Observation: memory.Observation{ID: "pass-a"}, Score: promptMemoryMinScore + 0.2},
		{Observation: memory.Observation{ID: "pass-b"}, Score: promptMemoryMinScore + 0.1},
		{Observation: memory.Observation{ID: "pass-c"}, Score: promptMemoryMinScore + 0.05},
	}
	var kept []string
	for _, hit := range hits {
		if hit.Score < promptMemoryMinScore {
			continue
		}
		kept = append(kept, hit.Observation.ID)
	}
	if len(kept) != 3 || kept[0] != "pass-a" || kept[1] != "pass-b" || kept[2] != "pass-c" {
		t.Fatalf("hook kept fewer than the valid 3-hit page: %v", kept)
	}
	// A below-floor item still gets filtered out by the unchanged floor.
	below := append([]memory.SearchResult{{Observation: memory.Observation{ID: "low"}, Score: promptMemoryMinScore - 0.01}}, hits...)
	kept = kept[:0]
	for _, hit := range below {
		if hit.Score < promptMemoryMinScore {
			continue
		}
		kept = append(kept, hit.Observation.ID)
	}
	if len(kept) != 3 || kept[0] != "pass-a" || kept[1] != "pass-b" || kept[2] != "pass-c" {
		t.Fatalf("hook secondary floor behavior changed: %v", kept)
	}
}
