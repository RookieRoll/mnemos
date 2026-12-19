package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
)

func TestDualAccessPolicyConflictUpdateColumns(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Now().UTC()
	if _, err := db.sql.ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,started_at) VALUES('access-sess-a','agent-a','project-a',?)`, now); err != nil {
		t.Fatal(err)
	}
	store := db.Access()
	id := access.Identity{HostID: "host-a", SubjectID: "agent-a", ProjectID: "project-a", WorkspaceID: "ws-a", HostInstance: "inst-a", SessionID: "access-sess-a"}
	policy := access.Policy{Identity: id, Mode: access.ReadOnly, WriterID: "agent-a", Recall: true, Inject: false, Capture: true, Touch: true}
	if err := store.SavePolicy(ctx, policy); err != nil {
		t.Fatalf("backend=%s insert policy: %v", b.kind, err)
	}
	// Same values hit ON CONFLICT and must resolve target columns unambiguously.
	if err := store.SavePolicy(ctx, policy); err != nil {
		t.Fatalf("backend=%s conflict update same policy: %v", b.kind, err)
	}
	changed := policy
	changed.Mode = access.ReadWrite
	changed.WriterID = "other-agent"
	if err := store.SavePolicy(ctx, changed); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("backend=%s conflicting policy replacement err=%v, want denied", b.kind, err)
	}
	loaded, err := store.Policy(ctx, id.SessionID)
	if err != nil || loaded != policy {
		t.Fatalf("backend=%s policy after conflict update=%+v want=%+v err=%v", b.kind, loaded, policy, err)
	}
	t.Logf("backend=%s conflict_same_policy=ok conflict_changed_fields=denied policy_unchanged=true", b.kind)
}
