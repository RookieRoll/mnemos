package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/continuity"
)

func exactBudgetPayload(t *testing.T, target int) *continuity.Payload {
	t.Helper()
	p := &continuity.Payload{Task: "budget", State: "active"}
	p.NextSteps = make([]string, 8)
	p.Blockers = make([]string, 8)
	for i := range p.NextSteps {
		p.NextSteps[i] = strings.Repeat("n", 512)
		p.Blockers[i] = strings.Repeat("b", 512)
	}
	p.References = make([]continuity.Reference, 16)
	for i := range p.References {
		p.References[i] = continuity.Reference{Kind: "observation", ID: fmt.Sprintf("%0256d", i)}
	}
	data, err := marshalCompact(p)
	if err != nil {
		t.Fatal(err)
	}
	remaining := target - len(data)
	if remaining < 1 || remaining > 4096 {
		t.Fatalf("payload base leaves summary budget %d", remaining)
	}
	p.Summary = strings.Repeat("s", remaining)
	data, err = marshalCompact(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) != target {
		t.Fatalf("payload compact bytes=%d want %d", len(data), target)
	}
	return p
}

func marshalCompact(v any) ([]byte, error) {
	return json.Marshal(v)
}

func TestDualContinuityCompactJSONBudgetBoundary(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Date(2026, 12, 19, 16, 0, 0, 123456000, time.UTC)
	exact := exactBudgetPayload(t, continuity.MaxPayloadBytes)
	exactBytes := 0
	if data, err := marshalCompact(exact); err == nil {
		exactBytes = len(data)
	}
	if exactBytes != continuity.MaxPayloadBytes {
		t.Fatalf("compact payload bytes=%d", exactBytes)
	}
	over := *exact
	over.Summary += "x"
	if data, err := marshalCompact(&over); err != nil || len(data) != continuity.MaxPayloadBytes+1 {
		t.Fatalf("oversize compact payload bytes=%d err=%v", len(data), err)
	}

	if _, err := db.sql.ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,started_at) VALUES('budget-sess','alice','p',?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO session_continuity_bindings(session_id,agent_id,workspace_key,workspace_root,harness_kind,start_key,start_request_hash) VALUES('budget-sess','alice','wk','root','pi','start','hash')`); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	mut := func(p *continuity.Payload, requestID string, expected int64) continuity.Mutation {
		return continuity.Mutation{
			Input: continuity.CheckpointInput{
				ProtocolVersion: 1, AgentID: "alice", SessionID: "budget-sess", Action: "save",
				ExpectedRevision: &expected, RequestID: requestID, Visibility: "owner", Payload: p,
			},
			Workspace:   continuity.Workspace{Key: "wk", Root: "root"},
			RequestHash: "hash-" + requestID, Now: now,
			Sample: func(context.Context) continuity.WorkspaceState { return continuity.WorkspaceState{} },
		}
	}
	store := db.Continuity()
	if res, err := store.Checkpoint(ctx, mut(exact, "exact-req", zero)); err != nil || res.Revision != 1 {
		t.Fatalf("backend=%s exact 16KiB checkpoint rejected: %+v %v", b.kind, res, err)
	}
	one := int64(1)
	if res, err := store.Checkpoint(ctx, mut(&over, "over-req", one)); !errors.Is(err, continuity.ErrValidation) || res != nil {
		t.Fatalf("backend=%s oversize checkpoint accepted: %+v %v", b.kind, res, err)
	}
	var storedLen int
	if err := db.sql.QueryRowContext(ctx, `SELECT `+storedByteLenExpr(b.kind)+` FROM session_checkpoints WHERE session_id='budget-sess'`).Scan(&storedLen); err != nil || storedLen != continuity.MaxPayloadBytes {
		t.Fatalf("backend=%s stored payload bytes=%d err=%v", b.kind, storedLen, err)
	}
	data, _ := marshalCompact(exact)
	if _, err := db.sql.ExecContext(ctx, `UPDATE session_checkpoints SET payload=? WHERE session_id='budget-sess'`, string(data)); err != nil {
		t.Fatalf("backend=%s DB rejected exact compact 16384-byte payload: %v", b.kind, err)
	}
	overData, _ := marshalCompact(&over)
	if _, err := db.sql.ExecContext(ctx, `UPDATE session_checkpoints SET payload=? WHERE session_id='budget-sess'`, string(overData)); err == nil {
		t.Fatalf("backend=%s DB accepted compact 16385-byte payload", b.kind)
	}
	t.Logf("backend=%s compact_exact_bytes=%d store_exact=applied store_over=validation_error db_exact=accepted db_over=rejected stored_bytes=%d", b.kind, exactBytes, storedLen)
}

func storedByteLenExpr(kind driverKind) string {
	if kind == driverPostgres {
		return "octet_length(payload)"
	}
	return "length(CAST(payload AS BLOB))"
}
