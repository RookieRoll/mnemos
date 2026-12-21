package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// runVerifyObservation is the independent, restricted verification entry
// point. Reviewer roles come only from the configured per-project allowlist
// (and bound/fixed host identity when present), never from a self-asserted
// request body. The nine core MCP tools keep their write capabilities.
func runVerifyObservation(ctx context.Context, args []string) error {
	fs := newCommandFlagSet("verify observation")
	observationID := fs.String("observation-id", "", "target observation ID")
	project := fs.String("project", "", "project scope")
	reviewer := fs.String("reviewer", "", "configured reviewer agent id")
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
	d, err := loadDeps(ctx)
	if err != nil {
		return err
	}
	defer d.close()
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
