package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func TestSessionAccessPolicyMigrationAndRoundTrip(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "synthetic-access.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('session-a','agent-a','project-a','fixture')`); err != nil {
		t.Fatal(err)
	}
	store := db.Access()
	legacy, err := store.Policy(ctx, "legacy-session")
	if err == nil {
		t.Fatalf("legacy session unexpectedly has policy: %+v", legacy)
	}
	id := access.Identity{HostID: "host-a", SubjectID: "agent-a", ProjectID: "project-a", WorkspaceID: "workspace-a", HostInstance: "instance-a", SessionID: "session-a"}
	policy := access.Policy{Identity: id, Mode: access.ReadWrite, WriterID: "agent-a", Recall: true, Inject: false, Capture: true}
	if err := store.SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	got, err := store.Policy(ctx, id.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	if got != policy {
		t.Fatalf("policy round trip = %+v, want %+v", got, policy)
	}
	effective, err := access.Resolve(got, access.RequestScope{ProjectID: "project-a"})
	if err != nil || !effective.Write || !effective.Recall || effective.Inject || !effective.Capture {
		t.Fatalf("effective = %+v, err=%v", effective, err)
	}
	if _, err := access.Resolve(got, access.RequestScope{ProjectID: "project-b"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("scope widening error = %v", err)
	}
}

func TestScopedEventReplayConflictRollbackAndConcurrency(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "synthetic-events.db")
	db, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.SQL().ExecContext(ctx, `CREATE TABLE fixture_mutations(id INTEGER PRIMARY KEY, value TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	event := ScopedEvent{Domain: "observation.save", SubjectID: "agent-a", ProjectID: "project-a", Key: "event-1", PayloadHash: "hash-a"}
	var calls int
	apply := func(tx *sql.Tx) (string, error) {
		calls++
		if _, err := tx.ExecContext(ctx, `INSERT INTO fixture_mutations(value) VALUES('saved')`); err != nil {
			return "", err
		}
		return `{"id":"fixture-1"}`, nil
	}
	result, replayed, err := db.ApplyScopedEvent(ctx, event, apply)
	if err != nil || replayed || result != `{"id":"fixture-1"}` {
		t.Fatalf("first result=%q replayed=%v err=%v", result, replayed, err)
	}
	result, replayed, err = db.ApplyScopedEvent(ctx, event, apply)
	if err != nil || !replayed || result != `{"id":"fixture-1"}` || calls != 1 {
		t.Fatalf("replay result=%q replayed=%v calls=%d err=%v", result, replayed, calls, err)
	}
	conflict := event
	conflict.PayloadHash = "hash-b"
	if _, _, err := db.ApplyScopedEvent(ctx, conflict, apply); !errors.Is(err, ErrScopedEventConflict) {
		t.Fatalf("conflict error=%v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if result, replayed, err = db.ApplyScopedEvent(ctx, event, apply); err != nil || !replayed || calls != 1 {
		t.Fatalf("restart replay result=%q replayed=%v calls=%d err=%v", result, replayed, calls, err)
	}

	concurrent := ScopedEvent{Domain: "observation.save", SubjectID: "agent-a", ProjectID: "project-a", Key: "event-concurrent", PayloadHash: "hash-c"}
	db2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	var wg sync.WaitGroup
	results := make(chan bool, 2)
	errs := make(chan error, 2)
	for n := range 2 {
		wg.Add(1)
		go func(store *DB) {
			defer wg.Done()
			_, wasReplay, callErr := store.ApplyScopedEvent(ctx, concurrent, func(tx *sql.Tx) (string, error) {
				if _, err := tx.ExecContext(ctx, `INSERT INTO fixture_mutations(value) VALUES('concurrent')`); err != nil {
					return "", err
				}
				return `{"id":"concurrent-1"}`, nil
			})
			results <- wasReplay
			errs <- callErr
		}([]*DB{db, db2}[n])
	}
	wg.Wait()
	close(results)
	close(errs)
	var replayCount int
	for wasReplay := range results {
		if wasReplay {
			replayCount++
		}
	}
	for callErr := range errs {
		if callErr != nil {
			t.Fatal(callErr)
		}
	}
	if replayCount != 1 {
		t.Fatalf("replay count=%d, want one first write and one replay", replayCount)
	}
	var count int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_mutations WHERE value='concurrent'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("concurrent mutation count=%d", count)
	}

	rollback := ScopedEvent{Domain: "observation.save", SubjectID: "agent-a", ProjectID: "project-a", Key: "event-rollback", PayloadHash: "hash-r"}
	if _, _, err := db.ApplyScopedEvent(ctx, rollback, func(tx *sql.Tx) (string, error) {
		_, _ = tx.ExecContext(ctx, `INSERT INTO fixture_mutations(value) VALUES('rollback')`)
		return "", errors.New("injected failure")
	}); err == nil {
		t.Fatal("expected apply failure")
	}
	var rolled int
	if err := db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM fixture_mutations WHERE value='rollback'`).Scan(&rolled); err != nil {
		t.Fatal(err)
	}
	if rolled != 0 {
		t.Fatalf("failed mutation persisted: %d", rolled)
	}
}

func TestSessionPolicyEnforcesMemoryReadsWritesAndTouchSideEffects(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "synthetic-memory-policy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	service := memory.NewService(memory.Config{Store: db.Observations()})
	_, err = service.Save(ctx, memory.SaveInput{AgentID: "agent-a", Project: "project-a", Title: "visible rule", Content: "synthetic visible detail", Type: memory.TypePattern, Importance: 5})
	if err != nil {
		t.Fatal(err)
	}
	other, err := service.Save(ctx, memory.SaveInput{AgentID: "agent-a", Project: "project-b", Title: "isolated rule", Content: "synthetic isolated detail", Type: memory.TypePattern, Importance: 5})
	if err != nil {
		t.Fatal(err)
	}
	id := access.Identity{HostID: "host-a", SubjectID: "agent-a", ProjectID: "project-a", WorkspaceID: "workspace-a", HostInstance: "instance-a", SessionID: "session-a"}
	if _, err := db.SQL().ExecContext(ctx, `INSERT INTO sessions(id,agent_id,project,goal) VALUES('session-a','agent-a','project-a','fixture')`); err != nil {
		t.Fatal(err)
	}
	policy := access.Policy{Identity: id, Mode: access.ReadOnly, WriterID: "agent-a", Recall: true, Inject: false, Capture: true, Touch: true}
	if err := db.Access().SavePolicy(ctx, policy); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.Access().Policy(ctx, id.SessionID)
	if err != nil || !loaded.Touch {
		t.Fatalf("touch capability did not round-trip: policy=%+v err=%v", loaded, err)
	}
	changed := policy
	changed.Mode, changed.WriterID = access.ReadWrite, "other-agent"
	if err := db.Access().SavePolicy(ctx, changed); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("same-session policy replacement error=%v", err)
	}
	loaded, err = db.Access().Policy(ctx, id.SessionID)
	if err != nil || loaded.Mode != access.ReadOnly || loaded.WriterID != "agent-a" {
		t.Fatalf("same-session policy changed after rejected replacement: policy=%+v err=%v", loaded, err)
	}
	effective, err := access.Resolve(policy, access.RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	bound := access.WithEffective(ctx, effective)
	if _, err := service.Search(bound, memory.SearchInput{Query: "visible", Limit: 5}); err != nil {
		t.Fatalf("authorized recall: %v", err)
	}
	if _, err := service.Search(bound, memory.SearchInput{Query: "isolated", Project: "project-b", Limit: 5}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("cross-project recall error: %v", err)
	}
	if _, err := service.Save(bound, memory.SaveInput{Title: "blocked", Content: "must not be captured", Type: memory.TypePattern, Importance: 5}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("read-only save error: %v", err)
	}
	if _, err := service.Get(bound, other.Observation.ID); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("cross-project ID error: %v", err)
	}
	var count int
	if err := db.SQL().QueryRowContext(ctx, `SELECT access_count FROM observations WHERE id=?`, other.Observation.ID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("denied ID read recorded touch count %d", count)
	}
	if _, err := service.Context(bound, memory.ContextInput{Query: "visible"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("disabled injection error: %v", err)
	}
	skillService := skills.NewService(skills.Config{Store: db.Skills()})
	for _, project := range []string{"project-a", "project-b"} {
		if _, err := skillService.Save(ctx, skills.SaveInput{AgentID: "agent-a", Name: "synthetic procedure " + project, Description: "shared procedure", Procedure: "synthetic scoped steps", Tags: []string{"project:" + project}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := skillService.Save(bound, skills.SaveInput{Name: "blocked procedure", Description: "blocked", Procedure: "blocked"}); !errors.Is(err, access.ErrDenied) {
		t.Fatalf("read-only skill save error: %v", err)
	}
	rows, err := skillService.List(bound, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || skillProjectForTest(rows[0]) != "project-a" {
		t.Fatalf("scoped skills = %+v", rows)
	}
}

func skillProjectForTest(sk skills.Skill) string {
	for _, tag := range sk.Tags {
		if len(tag) > 8 && tag[:8] == "project:" {
			return tag[8:]
		}
	}
	return ""
}
