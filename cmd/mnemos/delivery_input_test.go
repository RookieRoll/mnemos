package main

import (
	"strings"
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
)

func TestRawInputSelectionRequiresExplicitExperimentAndKind(t *testing.T) {
	cfg := config.Default().Experiment
	if got := optedInput(cfg, "prompt", "secret"); got != nil {
		t.Fatalf("default captured prompt: %+v", got)
	}
	cfg.Enabled, cfg.CollectPrompts, cfg.ExportPath = true, true, "isolated-export"
	if got := optedInput(cfg, "prompt", "secret"); got == nil || got.Content != "secret" {
		t.Fatalf("opted prompt missing: %+v", got)
	}
	if got := optedInput(cfg, "command", "secret command"); got != nil {
		t.Fatalf("command collected without flag: %+v", got)
	}
	cfg.CollectCommands, cfg.CollectPaths = true, true
	for _, kind := range []string{"command", "path"} {
		if got := optedInput(cfg, kind, "secret"); got == nil || got.Kind != kind {
			t.Fatalf("%s not collected: %+v", kind, got)
		}
	}
	if got := optedInput(cfg, "prompt", strings.Repeat("x", 32<<10+1)); got != nil {
		t.Fatal("oversized input was stored")
	}
}
