package storage

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/experiment"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/maintenance"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/native"
	"github.com/polyxmedia/mnemos/internal/rumination"
	"github.com/polyxmedia/mnemos/internal/session"
	"github.com/polyxmedia/mnemos/internal/skills"
)

func TestDualCoreStores(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 19, 10, 0, 0, 987654000, time.UTC)

	// --- Sessions ---
	ss := db.Sessions()
	sess := &session.Session{
		ID: "sess-1", AgentID: "agent-a", Project: "proj", Goal: "ship",
		Status: session.StatusOK, OutcomeTags: []string{"go"}, StartedAt: t0,
	}
	if err := ss.Insert(ctx, sess); err != nil {
		t.Fatalf("session insert: %v", err)
	}
	gotSess, err := ss.Get(ctx, "sess-1")
	if err != nil || gotSess.Goal != "ship" || !gotSess.StartedAt.Equal(t0) || gotSess.ContinuityBound {
		t.Fatalf("session get: %+v %v", gotSess, err)
	}
	if err := ss.SetGoalIfEmpty(ctx, "sess-1", "ignored"); err != nil {
		t.Fatal(err)
	}
	if err := ss.Close(ctx, session.CloseInput{ID: "sess-1", Status: session.StatusFailed, OutcomeTags: []string{"failed"}, Summary: "sum", Reflection: "refl"}); err != nil {
		t.Fatalf("session close: %v", err)
	}
	closed, err := ss.Get(ctx, "sess-1")
	if err != nil || closed.Status != session.StatusFailed || closed.EndedAt == nil || len(closed.OutcomeTags) != 1 {
		t.Fatalf("closed session: %+v %v", closed, err)
	}
	restoredSess := &session.Session{ID: "sess-restore", AgentID: "a", Status: session.StatusOK, OutcomeTags: nil, StartedAt: t0}
	if added, err := ss.Restore(ctx, restoredSess); err != nil || !added {
		t.Fatalf("session restore: %v %v", added, err)
	}
	if added, err := ss.Restore(ctx, restoredSess); err != nil || added {
		t.Fatalf("session restore duplicate: %v %v", added, err)
	}
	recent, err := ss.Recent(ctx, "", 10)
	if err != nil || len(recent) != 2 {
		t.Fatalf("recent sessions: %d %v", len(recent), err)
	}

	// --- Observations + evolution/evidence/near-dup ---
	os := db.Observations()
	now := time.Now().UTC()
	baseObs := func(id, agent, project, title, content string, typ memory.ObsType) *memory.Observation {
		return &memory.Observation{
			ID: id, SessionID: "sess-1", AgentID: agent, Project: project, Title: title, Content: content,
			Type: typ, Tags: []string{"go", "pg"}, Importance: 7, CreatedAt: now, ValidFrom: now,
			TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser,
		}
	}
	o1 := baseObs("obs-1", "agent-a", "proj", "数据库检索", "PostgreSQL 全文检索 与 中文短词 100%_literal\\escape", memory.TypePattern)
	o1.Embedding = []float32{1, 0, 0}
	o1.DerivedFrom = []string{"obs-parent"}
	if err := os.Insert(ctx, o1); err != nil {
		t.Fatalf("obs insert: %v", err)
	}
	if err := os.Insert(ctx, baseObs("obs-parent", "agent-a", "proj", "parent", "parent body", memory.TypePattern)); err != nil {
		t.Fatal(err)
	}
	gotObs, err := os.Get(ctx, "obs-1")
	if err != nil || gotObs.Title != o1.Title || len(gotObs.Embedding) != 3 || gotObs.Pinned {
		t.Fatalf("obs get: %+v %v", gotObs, err)
	}
	if err := os.SetPinned(ctx, "obs-1", true); err != nil {
		t.Fatal(err)
	}
	if err := os.SetTrustTier(ctx, "obs-1", memory.TrustRaw); err != nil {
		t.Fatal(err)
	}
	rawHidden, err := os.Search(ctx, memory.SearchInput{Query: "PostgreSQL", AgentID: "agent-a", Project: "proj"})
	if err != nil || len(rawHidden) != 0 {
		t.Fatalf("raw should be hidden: %v %v", rawHidden, err)
	}
	rawShown, err := os.Search(ctx, memory.SearchInput{Query: "PostgreSQL", AgentID: "agent-a", Project: "proj", IncludeRaw: true})
	if err != nil || len(rawShown) != 1 || rawShown[0].Observation.ID != "obs-1" {
		t.Fatalf("raw opt-in search: %v %v", rawShown, err)
	}
	if err := os.SetTrustTier(ctx, "obs-1", memory.TrustCurated); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(ctx, "obs-1", "obs-parent", memory.LinkRefines); err != nil {
		t.Fatal(err)
	}
	neighbors, err := os.ListNeighborsFor(ctx, []string{"obs-1"}, 5)
	if err != nil || len(neighbors) == 0 || neighbors[0].Observation.ID != "obs-parent" {
		t.Fatalf("neighbors: %+v %v", neighbors, err)
	}
	vec, err := os.ListEmbeddings(ctx, memory.SearchInput{AgentID: "agent-a", Project: "proj", Tags: []string{"pg"}})
	if err != nil || len(vec) != 1 {
		t.Fatalf("list embeddings: %v %v", vec, err)
	}
	if err := os.UpdateEmbedding(ctx, "obs-parent", "m", []float32{0, 1}); err != nil {
		t.Fatal(err)
	}
	missing, err := os.ListMissingEmbeddings(ctx, 10)
	if err != nil || len(missing) != 0 {
		t.Fatalf("missing embeddings: %v %v", missing, err)
	}
	titleHits, err := os.ListByTitleSimilarity(ctx, "agent-a", "数据库", 5)
	if err != nil || len(titleHits) != 1 {
		t.Fatalf("title similarity: %v %v", titleHits, err)
	}
	// Retire and historical visibility.
	retired, err := os.(interface {
		RetireObservations(context.Context, []string, time.Time) (int64, error)
	}).RetireObservations(ctx, []string{"obs-parent"}, now.Add(time.Hour))
	if err != nil || retired != 1 {
		t.Fatalf("retire: %d %v", retired, err)
	}
	if _, err := os.(interface {
		GetUntracked(context.Context, string) (*memory.Observation, error)
	}).GetUntracked(ctx, "obs-1"); err != nil {
		t.Fatal(err)
	}
	// Evidence + evolution save + exact/near dedup + supersession via service.
	ev, err := memory.NormalizeEvidence([]memory.EvidenceReference{{Locator: "file:///a", Relation: "supports"}}, false)
	_ = ev
	if err != nil {
		t.Fatal(err)
	}
	msvc := memory.NewService(memory.Config{Store: os, Clock: func() time.Time { return t0 }})
	save1, err := msvc.Save(ctx, memory.SaveInput{
		AgentID: "agent-a", Project: "proj", Title: "事件保存", Content: "event save body", Type: memory.TypeDecision,
		EventKey: "evt-1",
	})
	if err != nil || save1.Observation == nil {
		t.Fatalf("event save: %+v %v", save1, err)
	}
	saveReplay, err := msvc.Save(ctx, memory.SaveInput{
		AgentID: "agent-a", Project: "proj", Title: "事件保存", Content: "event save body", Type: memory.TypeDecision,
		EventKey: "evt-1",
	})
	if err != nil || !saveReplay.Replayed || saveReplay.Observation.ID != save1.Observation.ID {
		t.Fatalf("event replay: %+v %v", saveReplay, err)
	}
	if _, err := msvc.Save(ctx, memory.SaveInput{
		AgentID: "agent-a", Project: "proj", Title: "changed", Content: "different body", Type: memory.TypeDecision,
		EventKey: "evt-1",
	}); !errors.Is(err, ErrScopedEventConflict) {
		t.Fatalf("event conflict err=%v", err)
	}
	// Export/Restore snapshot fidelity.
	exported, links, err := os.(interface {
		ExportEvolutionSnapshot(context.Context) ([]memory.Observation, []memory.LinkEdge, error)
	}).ExportEvolutionSnapshot(ctx)
	if err != nil || len(exported) < 3 || links == nil {
		t.Fatalf("export snapshot: %d %v", len(exported), err)
	}
	snapStore := db
	_ = snapStore

	// --- Skills ---
	sk := db.Skills()
	sk1, err := sk.Upsert(ctx, skills.SaveInput{AgentID: "agent-a", Name: "deploy", Description: "deploy app", Procedure: "数据库迁移 deploy steps", Tags: []string{"project:proj", "ops"}})
	if err != nil || sk1.Version != 1 {
		t.Fatalf("skill upsert: %+v %v", sk1, err)
	}
	sk1b, err := sk.Upsert(ctx, skills.SaveInput{AgentID: "agent-a", Name: "deploy", Description: "deploy app v2", Procedure: "数据库迁移 deploy steps v2", Tags: []string{"project:proj", "ops"}})
	if err != nil || sk1b.Version != 2 || sk1b.ID != sk1.ID {
		t.Fatalf("skill update: %+v %v", sk1b, err)
	}
	matches, err := sk.Match(ctx, skills.MatchInput{AgentID: "agent-a", Project: "proj", Query: "数据库", Limit: 5})
	if err != nil || len(matches) != 1 || matches[0].Skill.ID != sk1.ID || matches[0].Score <= 0 {
		t.Fatalf("skill match: %+v %v", matches, err)
	}
	if err := sk.RecordUse(ctx, skills.FeedbackInput{ID: sk1.ID, Success: true}); err != nil {
		t.Fatal(err)
	}
	skGot, _ := sk.Get(ctx, sk1.ID)
	if skGot.UseCount != 1 || skGot.SuccessCount != 1 || skGot.Effectiveness != 1 {
		t.Fatalf("skill feedback: %+v", skGot)
	}
	sk2, err := sk.Upsert(ctx, skills.SaveInput{AgentID: "agent-b", Name: "deploy", Description: "other", Procedure: "other procedure", Tags: []string{"project:proj"}})
	if err != nil {
		t.Fatal(err)
	}
	merged, err := sk.(skills.MergingStore).Merge(ctx, skills.MergeWriteInput{
		KeeperID: sk1.ID, KeeperVersion: 2, Description: "merged", Procedure: "merged procedure", Tags: []string{"project:proj"},
		Losers: []skills.SkillRef{{ID: sk2.ID, Version: 1}},
	})
	if err != nil || merged.Version != 3 {
		t.Fatalf("skill merge: %+v %v", merged, err)
	}
	if _, err := sk.Get(ctx, sk2.ID); !errors.Is(err, skills.ErrNotFound) {
		t.Fatalf("merged loser still present: %v", err)
	}
	restoreSkill := &skills.Skill{ID: "sk-restore", AgentID: "agent-a", Name: "restore", Description: "d", Procedure: "p", Version: 1, CreatedAt: t0, UpdatedAt: t0}
	if added, err := sk.Restore(ctx, restoreSkill); err != nil || !added {
		t.Fatalf("skill restore: %v %v", added, err)
	}
	if err := sk.Delete(ctx, "sk-restore"); err != nil {
		t.Fatal(err)
	}
	if cnt, _ := sk.Count(ctx); cnt != 1 {
		t.Fatalf("skill count=%d", cnt)
	}

	// --- Native docs ---
	ns := db.Native()
	docs := []native.Doc{
		{ID: "nd-1", Root: "/root-a", Path: "/root-a/a.md", Project: "proj", Name: "migration checklist", Description: "PostgreSQL deploy guide", DocType: "note", Body: "数据库迁移 PostgreSQL 全文检索", Size: 10, ModifiedAt: t0},
		{ID: "nd-2", Root: "/root-a", Path: "/root-a/b.md", Project: "other", Name: "other note", Description: "", DocType: "", Body: "unrelated", Size: 5, ModifiedAt: t0},
	}
	if err := ns.Apply(ctx, docs, nil, t0); err != nil {
		t.Fatalf("native apply: %v", err)
	}
	states, err := ns.FileStates(ctx, "/root-a")
	if err != nil || len(states) != 2 {
		t.Fatalf("native states: %v %v", states, err)
	}
	hits, err := ns.Search(ctx, "PostgreSQL", []string{"/root-a"}, "proj", false, 5)
	if err != nil || len(hits) != 1 || hits[0].ID != "nd-1" || hits[0].Score <= 0 || hits[0].Snippet == "" {
		t.Fatalf("native search: %+v %v", hits, err)
	}
	doc, err := ns.Get(ctx, "nd-1", []string{"/root-a"}, "proj", false)
	if err != nil || doc.Name != "migration checklist" {
		t.Fatalf("native get: %+v %v", doc, err)
	}
	notes, repos, err := ns.Counts(ctx, []string{"/root-a"})
	if err != nil || notes != 2 || repos != 2 {
		t.Fatalf("native counts: %d %d %v", notes, repos, err)
	}
	docs[0].Name = "migration checklist v2"
	if err := ns.Apply(ctx, docs[:1], []string{"/root-a/b.md"}, t0.Add(time.Hour)); err != nil {
		t.Fatalf("native upsert+remove: %v", err)
	}
	if doc, err := ns.Get(ctx, "nd-1", []string{"/root-a"}, "proj", false); err != nil || doc.Name != "migration checklist v2" {
		t.Fatalf("native upserted: %+v %v", doc, err)
	}
	if err := ns.ClearRoot(ctx, "/root-a"); err != nil {
		t.Fatal(err)
	}

	// --- Touches ---
	ts := db.Touches()
	for _, p := range []string{"a.go", "a.go", "b.go"} {
		if err := ts.Record(ctx, memory.TouchInput{Project: "proj", AgentID: "agent-a", Path: p, SessionID: "sess-1"}); err != nil {
			t.Fatalf("touch record: %v", err)
		}
		time.Sleep(2 * time.Millisecond)
	}
	hot, err := ts.Hot(ctx, "agent-a", "proj", 10)
	if err != nil || len(hot) != 2 || hot[0].Path != "a.go" || hot[0].TouchCount != 2 || hot[0].LastTouched.IsZero() {
		t.Fatalf("touches hot: %+v %v", hot, err)
	}
	sessHot, err := ts.SessionHot(ctx, "sess-1", 10)
	if err != nil || len(sessHot) != 2 {
		t.Fatalf("session hot: %+v %v", sessHot, err)
	}

	// --- Injections ---
	inj := db.Injections()
	events := []injection.Event{
		{ID: "inj-1", Kind: injection.KindObservation, RefID: "obs-1", Channel: injection.ChannelPrewarm, AgentID: "agent-a", Project: "proj", SessionID: "sess-1", CreatedAt: t0},
		{ID: "inj-2", Kind: injection.KindObservation, RefID: "obs-1", Channel: injection.ChannelContext, AgentID: "agent-a", Project: "proj", SessionID: "sess-1", CreatedAt: t0.Add(time.Second)},
	}
	if err := inj.Record(ctx, events); err != nil {
		t.Fatalf("injections record: %v", err)
	}
	byRef, err := inj.ListByRef(ctx, injection.KindObservation, "obs-1", 10)
	if err != nil || len(byRef) != 2 || !byRef[0].CreatedAt.Equal(t0.Add(time.Second)) {
		t.Fatalf("injections list: %+v %v", byRef, err)
	}
	refs, err := inj.RecentRefIDs(ctx, injection.KindObservation, "proj", t0, []injection.Channel{injection.ChannelPrewarm})
	if err != nil || len(refs) != 1 {
		t.Fatalf("injection recent refs: %v %v", refs, err)
	}

	// --- Cues ---
	cs := db.Cues()
	if err := cs.AddMany(ctx, "agent-a", "proj", []memory.CueBinding{{ObservationID: "obs-1", Cue: "cmd:go test"}}, now); err != nil {
		t.Fatalf("cues add: %v", err)
	}
	live, err := cs.ListLive(ctx, "agent-a", "proj", now)
	if err != nil || len(live) != 1 || len(live[0].Cues) != 1 || live[0].Cues[0] != "cmd:go test" {
		t.Fatalf("cues live: %+v %v", live, err)
	}
	if err := cs.Remove(ctx, "agent-a", "proj", "obs-1", "cmd:go test"); err != nil {
		t.Fatal(err)
	}
	if has, _ := cs.HasBindings(ctx); has {
		t.Fatal("cue binding should be removed")
	}

	// --- Delivery + experiment ---
	ds := db.Deliveries()
	evt := delivery.Decision{
		ID: "dec-1", CreatedAt: t0, Channel: "pre_tool", SessionID: "sess-1", AgentID: "agent-a", Project: "proj",
		Arm: "push", PolicyVersion: "v1", CandidateIDs: []string{"obs-1"}, SelectedIDs: []string{"obs-1"}, Chars: 42,
		Input: &delivery.RawInput{Kind: "prompt", Content: "raw prompt", ExpiresAt: t0.Add(24 * time.Hour)},
	}
	if err := ds.RecordDecision(ctx, evt); err != nil {
		t.Fatalf("delivery record: %v", err)
	}
	samples, texts, err := db.ExperimentSampleData(ctx, "v1", t0.Add(-time.Hour), t0.Add(time.Hour))
	if err != nil || len(samples) != 1 || samples[0].ID != "dec-1" || texts["obs-1"].Title == "" {
		t.Fatalf("experiment sample: %+v %+v %v", samples, texts, err)
	}
	if n, err := db.PruneExperimentInputs(ctx, t0.Add(48*time.Hour)); err != nil || n != 1 {
		t.Fatalf("prune inputs: %d %v", n, err)
	}
	arm, err := db.Experiments().Assign(ctx, experiment.Assignment{HarnessKind: "pi", HostSessionID: "h1", Version: "v1", Arm: "index", AssignedAt: t0})
	if err != nil || arm != "index" {
		t.Fatalf("assign: %q %v", arm, err)
	}
	arm2, err := db.Experiments().Assign(ctx, experiment.Assignment{HarnessKind: "pi", HostSessionID: "h1", Version: "v1", Arm: "push", AssignedAt: t0})
	if err != nil || arm2 != "index" {
		t.Fatalf("assign replay: %q %v", arm2, err)
	}

	// --- Rumination ---
	rs := db.Rumination()
	cand := rumination.Candidate{
		ID: "rum-1", MonitorName: "m", Severity: rumination.SeverityMedium, Reason: "why",
		TargetKind: rumination.TargetSkill, TargetID: "obs-1", Evidence: []rumination.Evidence{{Label: "l", Content: "c", Source: "s"}},
		DetectedAt: t0,
	}
	fresh, err := rs.Upsert(ctx, cand)
	if err != nil || !fresh {
		t.Fatalf("rumination upsert: %v %v", fresh, err)
	}
	if fresh2, err := rs.Upsert(ctx, cand); err != nil || fresh2 {
		t.Fatalf("rumination repeat: %v %v", fresh2, err)
	}
	pending, err := rs.Pending(ctx, 10)
	if err != nil || len(pending) != 1 || len(pending[0].Evidence) != 1 {
		t.Fatalf("rumination pending: %+v %v", pending, err)
	}
	if err := rs.Resolve(ctx, "rum-1", "rev-1", t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	counts, err := rs.Counts(ctx)
	if err != nil || counts.Resolved != 1 {
		t.Fatalf("rumination counts: %+v %v", counts, err)
	}
	if _, err := rs.Upsert(ctx, rumination.Candidate{ID: "rum-2", MonitorName: "m2", Severity: rumination.SeverityLow, Reason: "x", TargetKind: rumination.TargetObservation, TargetID: "obs-1"}); err != nil {
		t.Fatal(err)
	}
	if err := rs.Dismiss(ctx, "rum-2", "noise", t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}

	// --- Digest / Efficacy / Stats ---
	digest, err := db.Digest(ctx, t0.Add(-time.Hour))
	if err != nil || digest.ObservationsSaved < 1 || digest.InjectionsTotal != 2 {
		t.Fatalf("digest: %+v %v", digest, err)
	}
	eff, err := db.Efficacy(ctx, t0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("efficacy: %v", err)
	}
	_ = eff
	stats, err := db.Observations().Stats(ctx)
	if err != nil || stats.Sessions < 1 || stats.Skills != 1 {
		t.Fatalf("stats: %+v %v", stats, err)
	}
}

func osStat(path string) (os.FileInfo, error) { return os.Stat(path) }

func TestDualMaintenanceFencingAndBackupBoundary(t *testing.T) {
	b := newDualBackend(t)
	db := b.open()
	ctx := context.Background()
	ms := db.Maintenance()
	claim, err := ms.TryClaim(ctx, maintenance.ClaimRequest{OwnerToken: "owner-a", Mode: maintenance.ClaimManual, LeaseDuration: time.Second})
	if err != nil || claim.Status != maintenance.ClaimAcquired {
		t.Fatalf("claim: %+v %v", claim, err)
	}
	if _, err := db.Skills().(skills.FencedStore).UpsertFenced(ctx, claim.Fence, skills.SaveInput{AgentID: "a", Name: "fenced", Procedure: "p"}); err != nil {
		t.Fatalf("fenced skill upsert: %v", err)
	}
	if err := db.Rumination().(rumination.FencedStore).ResolveFenced(ctx, claim.Fence, "missing", "rev", time.Now()); !errors.Is(err, rumination.ErrNotFound) {
		t.Fatalf("fenced resolve missing err=%v", err)
	}
	if err := ms.Complete(ctx, claim.Fence); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if _, err := db.Skills().(skills.FencedStore).UpsertFenced(ctx, claim.Fence, skills.SaveInput{AgentID: "a", Name: "after", Procedure: "p"}); !errors.Is(err, maintenance.ErrFenceLost) {
		t.Fatalf("stale fence skill err=%v", err)
	}
	if b.kind == driverPostgres {
		dest := filepath.Join(t.TempDir(), "pg-backup.db")
		if _, err := db.Backup(ctx, dest); !errors.Is(err, ErrBackupPGUnsupported) {
			t.Fatalf("postgres backup err=%v", err)
		}
		if _, err := osStat(dest); err == nil {
			t.Fatal("postgres backup created destination")
		}
	}
}
