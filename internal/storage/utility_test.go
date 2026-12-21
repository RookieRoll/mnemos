package storage

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestUtilityEvidenceAggregatesExistingRowsAcrossBackends(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 8, 0, 0, 0, time.UTC)
	insert := func(id string) {
		t.Helper()
		o := &memory.Observation{
			ID: id, AgentID: "bot-a", Project: "proj", Title: "utility " + id, Content: "utility body " + id,
			Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	insert("util-old")
	insert("util-new")
	events := make([]injection.Event, 0, 3)
	for i := 0; i < 3; i++ {
		events = append(events, injection.Event{
			ID: "util-inj-" + string(rune('a'+i)), Kind: injection.KindObservation, RefID: "util-old",
			Channel: injection.ChannelContext, AgentID: "bot-a", Project: "proj", CreatedAt: now,
		})
	}
	if err := db.Injections().Record(ctx, events); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := db.Deliveries().RecordDecision(ctx, delivery.Decision{
			ID: "util-dec-" + string(rune('a'+i)), CreatedAt: now, Channel: "prompt_hook",
			AgentID: "bot-a", Project: "proj", Arm: "push", PolicyVersion: "v1",
			CandidateIDs: []string{"util-old"}, SelectedIDs: []string{"util-old"}, Chars: 1,
		}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 5; i++ {
		if err := db.Observations().BumpAccess(ctx, "util-old"); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Observations().Link(ctx, "util-new", "util-old", memory.LinkSupersedes); err != nil {
		t.Fatal(err)
	}
	reader, ok := db.Observations().(memory.UtilityReader)
	if !ok {
		t.Fatal("observations store does not implement memory.UtilityReader")
	}
	got, err := reader.UtilityEvidence(ctx, "bot-a", "proj", []string{"util-old", "util-new"})
	if err != nil {
		t.Fatal(err)
	}
	old := got["util-old"]
	if old.Exposures != 3 || old.Selections != 2 || old.DetailReads != 2 || !old.Superseded {
		t.Fatalf("old evidence=%+v want exposures=3 selections=2 detail=2 superseded=true", old)
	}
	if memory.UtilityMultiplier(old) != 1.0 {
		t.Fatalf("superseded old version must be neutral, got %v", memory.UtilityMultiplier(old))
	}
	newEv := got["util-new"]
	if newEv != (memory.UtilityEvidence{}) {
		t.Fatalf("new evidence=%+v want zero", newEv)
	}
	var access int
	if err := db.SQL().QueryRow(`SELECT access_count FROM observations WHERE id=?`, "util-old").Scan(&access); err != nil {
		t.Fatal(err)
	}
	if access != 5 {
		t.Fatalf("UtilityEvidence mutated access_count=%d", access)
	}
}

func TestUtilityEvidenceScopesAuthorProjectAndMalformedHistoryAcrossBackends(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	now := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	insertObs := func(id, agent, project, title string) {
		t.Helper()
		o := &memory.Observation{
			ID: id, AgentID: agent, Project: project, Title: title, Content: title + " utilityfeedback",
			Type: memory.TypePattern, Importance: 5, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	const target = "util-own-target"
	insertObs(target, "bot-a", "proj", "own target")
	insertObs("util-foreign-target", "bot-b", "proj", "foreign target")

	// Exposures: 3 own; other author and other project must be excluded.
	var inj []injection.Event
	for i := 0; i < 3; i++ {
		inj = append(inj, injection.Event{ID: fmt.Sprintf("own-exp-%d", i), Kind: injection.KindObservation, RefID: target, Channel: injection.ChannelContext, AgentID: "bot-a", Project: "proj", CreatedAt: now})
	}
	for i := 0; i < 4; i++ {
		inj = append(inj, injection.Event{ID: fmt.Sprintf("other-bot-exp-%d", i), Kind: injection.KindObservation, RefID: target, Channel: injection.ChannelContext, AgentID: "bot-b", Project: "proj", CreatedAt: now})
	}
	for i := 0; i < 2; i++ {
		inj = append(inj, injection.Event{ID: fmt.Sprintf("other-proj-exp-%d", i), Kind: injection.KindObservation, RefID: target, Channel: injection.ChannelContext, AgentID: "bot-a", Project: "otherproj", CreatedAt: now})
	}
	if err := db.Injections().Record(ctx, inj); err != nil {
		t.Fatal(err)
	}

	tx, err := db.sql.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	insertEv := func(id, agent, project, selectedJSON string) {
		t.Helper()
		q := `INSERT INTO delivery_events(id,created_at,channel,agent_id,project,policy_version,selected_ids) VALUES(?,?,?,?,?,?,?)`
		if b.kind == driverPostgres {
			q = `INSERT INTO delivery_events(id,created_at,channel,agent_id,project,policy_version,selected_ids) VALUES(?,?,?,?,?,?,?::jsonb)`
		}
		if _, err := tx.ExecContext(ctx, q, id, now, "prompt_hook", agent, project, "v1", selectedJSON); err != nil {
			t.Fatalf("insert delivery %s: %v", id, err)
		}
	}
	// Own events: duplicate same ID inside one event counts once; total 3.
	insertEv("own-ev-1", "bot-a", "proj", `["`+target+`","`+target+`","someone-else"]`)
	insertEv("own-ev-2", "bot-a", "proj", `["`+target+`"]`)
	insertEv("own-ev-3", "bot-a", "proj", `["`+target+`"]`)
	insertEv("own-ev-4", "bot-a", "proj", `[]`)
	// Large unrelated history selecting the same target ID: other author,
	// other project, and same project/author selecting unrelated IDs.
	for i := 0; i < 180; i++ {
		insertEv(fmt.Sprintf("history-other-bot-%d", i), "bot-b", "proj", `["`+target+`"]`)
	}
	for i := 0; i < 80; i++ {
		insertEv(fmt.Sprintf("history-other-project-%d", i), "bot-a", "otherproj", `["`+target+`"]`)
	}
	for i := 0; i < 60; i++ {
		insertEv(fmt.Sprintf("history-other-id-%d", i), "bot-a", "proj", `["unrelated-id"]`)
	}
	// Dirty historical selected_ids in unrelated scopes must not break the
	// current aggregation: SQLite malformed JSON text; PG non-array JSONB.
	dirty := `not-json`
	if b.kind == driverPostgres {
		dirty = `"not-an-array"`
	}
	insertEv("history-dirty-other-project", "bot-a", "otherproj", dirty)
	insertEv("history-dirty-other-bot", "bot-b", "proj", dirty)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := db.Observations().BumpAccess(ctx, target); err != nil {
			t.Fatal(err)
		}
	}
	reader := db.Observations().(memory.UtilityReader)
	got, err := reader.UtilityEvidence(ctx, "bot-a", "proj", []string{target})
	if err != nil {
		t.Fatalf("UtilityEvidence on %s: %v", b.name(), err)
	}
	ev, ok := got[target]
	if !ok {
		t.Fatalf("missing target evidence: %+v", got)
	}
	if ev.Exposures != 3 || ev.Selections != 3 || ev.DetailReads != 1 || ev.Superseded {
		t.Fatalf("evidence=%+v want exposures=3 selections=3 detail_reads=1 superseded=false on %s", ev, b.name())
	}
	// Foreign/shared candidate IDs return no evidence for this caller.
	foreign, err := reader.UtilityEvidence(ctx, "bot-a", "proj", []string{"util-foreign-target"})
	if err != nil || len(foreign) != 0 {
		t.Fatalf("foreign evidence=%+v err=%v want empty", foreign, err)
	}
	var access int
	if err := db.SQL().QueryRowContext(ctx, `SELECT access_count FROM observations WHERE id=?`, target).Scan(&access); err != nil {
		t.Fatal(err)
	}
	if access != 4 {
		t.Fatalf("UtilityEvidence mutated access_count=%d want 4", access)
	}
}
