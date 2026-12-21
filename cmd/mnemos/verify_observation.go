package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// runVerifyObservation is the independent, restricted verification entry
// point. Reviewer roles come only from the configured per-project allowlist
// and a trusted host-bound identity (managed/prebound session or fixed host
// scope); --reviewer is an optional consistency check, never identity input.
// The nine core MCP tools keep their write capabilities.
func runVerifyObservation(ctx context.Context, args []string) error {
	fs := newCommandFlagSet("verify observation")
	observationID := fs.String("observation-id", "", "target observation ID")
	project := fs.String("project", "", "project scope")
	reviewer := fs.String("reviewer", "", "optional consistency check for trusted host reviewer id")
	decision := fs.String("decision", "", "approve|reject|revoke")
	reason := fs.String("reason", "", "review reason")
	evidenceRef := fs.String("evidence-ref", "", "bounded external evidence locator")
	eventKey := fs.String("event-key", "", "stable idempotency key")
	expectedRevision := fs.Int("expected-revision", 0, "expected current verification revision")
	if err := parseFlags(fs, args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return usageErrorf("unexpected positional arguments")
	}
	// Fail closed before opening storage when managed mode or restricted entry
	// has no trusted host binding. An in-process caller may already have a
	// trusted effective/fixed identity attached.
	var binding trustedHostBinding
	needBinding := !access.Bound(ctx) && !access.HasFixedScope(ctx)
	if needBinding {
		cfg, err := loadOperationConfig(ctx)
		if err != nil {
			return fmt.Errorf("verify observation: load config: %w", err)
		}
		var managed bool
		var bindErr error
		binding, managed, bindErr = managedHostBinding(ctx, cfg)
		if bindErr != nil {
			return fmt.Errorf("verify observation: %w", bindErr)
		}
		if !managed || binding.SessionID == "" {
			return fmt.Errorf("verify observation: trusted host binding required: %w", access.ErrDenied)
		}
	}
	d, err := loadDeps(ctx)
	if err != nil {
		return err
	}
	defer d.close()
	if needBinding {
		boundCtx, _, scopeErr := loadBoundSessionScope(ctx, d.db, d.sess, binding, "", *project)
		if scopeErr != nil {
			return fmt.Errorf("verify observation: %w", scopeErr)
		}
		ctx = boundCtx
	}
	res, err := d.mem.VerifyObservation(ctx, memory.VerifyInput{
		ObservationID: *observationID, Project: *project, ReviewerID: *reviewer,
		Decision: memory.VerificationDecision(*decision), Reason: *reason,
		EvidenceRef: *evidenceRef, EventKey: *eventKey, ExpectedRevision: *expectedRevision,
	})
	if err != nil {
		return fmt.Errorf("verify observation: %w", err)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(res); err != nil {
		return fmt.Errorf("encode verification result: %w", err)
	}
	return nil
}
