package main

import (
	"testing"

	"github.com/polyxmedia/mnemos/internal/config"
)

func TestServeContinuityFlowConfigWiresRetrievalIndexMode(t *testing.T) {
	cfg := config.Default()
	cfg.Retrieval.Mode = "index"
	if got := serveContinuityFlowConfig(cfg, nil, nil, nil, nil, nil); !got.ContinuityIndex {
		t.Fatal("retrieval.mode=index must enable ContinuityIndex in serve flow config")
	}
	cfg.Retrieval.Mode = "push"
	if got := serveContinuityFlowConfig(cfg, nil, nil, nil, nil, nil); got.ContinuityIndex {
		t.Fatal("retrieval.mode=push must keep ContinuityIndex disabled")
	}
}
