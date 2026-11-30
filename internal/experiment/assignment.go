// Package experiment provides deterministic, versioned retrieval-arm
// assignments and reproducible offline evaluation.
package experiment

import (
	"context"
	"crypto/sha256"
	"fmt"
	"time"
)

// Assignment is one committed host session arm within a version window.
type Assignment struct {
	HarnessKind   string
	HostSessionID string
	Version       string
	Arm           string
	AssignedAt    time.Time
}

// AssignmentStore consumes one atomic insert-or-read operation.
type AssignmentStore interface {
	Assign(context.Context, Assignment) (string, error)
}

// Assigner selects and persists one stable arm per reliable host identity.
type Assigner struct {
	store      AssignmentStore
	enabled    bool
	version    string
	start      time.Time
	clock      func() time.Time
	defaultArm string
}

// AssignmentConfig supplies the experiment window and default mode.
type AssignmentConfig struct {
	Store      AssignmentStore
	Enabled    bool
	Version    string
	Start      time.Time
	Clock      func() time.Time
	DefaultArm string
}

// NewAssigner validates the versioned window before any assignment occurs.
func NewAssigner(cfg AssignmentConfig) (*Assigner, error) {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	if cfg.DefaultArm == "" {
		cfg.DefaultArm = "push"
	}
	if cfg.DefaultArm != "push" && cfg.DefaultArm != "index" {
		return nil, fmt.Errorf("experiment: invalid default arm %q", cfg.DefaultArm)
	}
	if cfg.Enabled && (cfg.Store == nil || cfg.Version == "" || cfg.Start.IsZero()) {
		return nil, fmt.Errorf("experiment: enabled assignment requires store, version and start")
	}
	return &Assigner{store: cfg.Store, enabled: cfg.Enabled, version: cfg.Version, start: cfg.Start.UTC(), clock: cfg.Clock, defaultArm: cfg.DefaultArm}, nil
}

// AssignInput states whether the caller has a reliable host session ID.
type AssignInput struct {
	HarnessKind, HostSessionID string
	Reliable                   bool
}

// Result reports the selected arm and whether it belongs to the experiment.
type Result struct {
	Arm      string
	Assigned bool
}

// Assign keeps retries and resumed calls with the same host ID in one arm.
func (a *Assigner) Assign(ctx context.Context, in AssignInput) (Result, error) {
	if a == nil {
		return Result{Arm: "push"}, nil
	}
	if !a.enabled || !in.Reliable || in.HarnessKind == "" || in.HostSessionID == "" || a.clock().Before(a.start) {
		return Result{Arm: a.defaultArm}, nil
	}
	hash := sha256.Sum256([]byte(in.HarnessKind + "\x00" + in.HostSessionID + "\x00" + a.version))
	arm := "push"
	if hash[0]&1 == 1 {
		arm = "index"
	}
	stored, err := a.store.Assign(ctx, Assignment{HarnessKind: in.HarnessKind, HostSessionID: in.HostSessionID, Version: a.version, Arm: arm, AssignedAt: a.clock().UTC()})
	if err != nil {
		return Result{}, fmt.Errorf("experiment: assign host session: %w", err)
	}
	return Result{Arm: stored, Assigned: true}, nil
}
