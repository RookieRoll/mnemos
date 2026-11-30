package experiment_test

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/experiment"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestVersionedHostAssignmentRetryRecoveryAndBalance(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "experiment.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
	newAssigner := func(version string, enabled bool, start time.Time) *experiment.Assigner {
		t.Helper()
		one, err := experiment.NewAssigner(experiment.AssignmentConfig{Store: db.Experiments(), Enabled: enabled, Version: version, Start: start, Clock: func() time.Time { return now }, DefaultArm: "push"})
		if err != nil {
			t.Fatal(err)
		}
		return one
	}
	a := newAssigner("policy-v1", true, now.Add(-time.Hour))
	count := func() int {
		t.Helper()
		var n int
		if err := db.SQL().QueryRow(`SELECT count(*) FROM experiment_assignments`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, in := range []experiment.AssignInput{{HarnessKind: "claude", HostSessionID: "", Reliable: true}, {HarnessKind: "claude", HostSessionID: "host", Reliable: false}, {HarnessKind: "", HostSessionID: "host", Reliable: true}} {
		got, err := a.Assign(ctx, in)
		if err != nil || got.Arm != "push" || got.Assigned || count() != 0 {
			t.Fatalf("unreliable identity assigned: %+v %v", got, err)
		}
	}
	first, err := a.Assign(ctx, experiment.AssignInput{HarnessKind: "claude", HostSessionID: "host", Reliable: true})
	if err != nil || !first.Assigned || count() != 1 {
		t.Fatalf("first assignment: %+v %v", first, err)
	}
	resumed := newAssigner("policy-v1", true, now.Add(-time.Hour))
	for i := 0; i < 3; i++ {
		got, err := resumed.Assign(ctx, experiment.AssignInput{HarnessKind: "claude", HostSessionID: "host", Reliable: true})
		if err != nil || got != first || count() != 1 {
			t.Fatalf("retry %d: %+v %v", i, got, err)
		}
	}
	before := newAssigner("policy-v2", true, now.Add(time.Hour))
	if got, err := before.Assign(ctx, experiment.AssignInput{HarnessKind: "claude", HostSessionID: "host", Reliable: true}); err != nil || got.Assigned || count() != 1 {
		t.Fatalf("pre-window assignment: %+v %v", got, err)
	}
	if got, err := newAssigner("policy-v2", false, now.Add(-time.Hour)).Assign(ctx, experiment.AssignInput{HarnessKind: "claude", HostSessionID: "host", Reliable: true}); err != nil || got.Assigned || count() != 1 {
		t.Fatalf("disabled assignment: %+v %v", got, err)
	}
	index := 0
	for i := 0; i < 1000; i++ {
		got, err := a.Assign(ctx, experiment.AssignInput{HarnessKind: "claude", HostSessionID: fmt.Sprintf("host-%04d", i), Reliable: true})
		if err != nil {
			t.Fatal(err)
		}
		if got.Arm == "index" {
			index++
		}
	}
	if index < 450 || index > 550 || count() != 1001 {
		t.Fatalf("isolated assignment split index=%d count=%d", index, count())
	}
}
