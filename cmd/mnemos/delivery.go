package main

import (
	"context"
	"time"

	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/experiment"
)

// optedInput attaches only one explicitly configured raw input kind.
// Oversized inputs are omitted rather than silently truncated in a dataset
// meant for blind review.
func optedInput(cfg config.ExperimentConfig, kind, content string) *delivery.RawInput {
	if !cfg.Enabled || content == "" || len(content) > 32<<10 {
		return nil
	}
	allowed := kind == "prompt" && cfg.CollectPrompts || kind == "command" && cfg.CollectCommands || kind == "path" && cfg.CollectPaths
	if !allowed {
		return nil
	}
	retention, err := time.ParseDuration(cfg.Retention)
	if err != nil || retention <= 0 {
		return nil
	}
	return &delivery.RawInput{Kind: kind, Content: content, Retention: retention}
}

func retrievalFor(ctx context.Context, d *deps, harness, hostID string) (string, bool) {
	mode := d.cfg.Retrieval.Mode
	if !d.cfg.Experiment.Enabled {
		return mode, false
	}
	start, err := time.Parse(time.RFC3339, d.cfg.Experiment.Start)
	if err != nil {
		return mode, false
	}
	assigner, err := experiment.NewAssigner(experiment.AssignmentConfig{Store: d.db.Experiments(), Enabled: true, Version: d.cfg.Experiment.Version, Start: start, DefaultArm: mode})
	if err != nil {
		return mode, false
	}
	result, err := assigner.Assign(ctx, experiment.AssignInput{HarnessKind: harness, HostSessionID: hostID, Reliable: hostID != ""})
	if err != nil {
		return mode, false
	}
	return result.Arm, result.Assigned
}
