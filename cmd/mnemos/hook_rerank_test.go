package main

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/session"
)

// Offline fake surfaces let these tests drive the real prompt and pre-tool
// hook decision collectors without config, SQLite, network, or Docker.
type hookFakeMemoryStore struct {
	memory.Store
	results         []memory.SearchResult
	searchCalls     int
	neighborCalls   int
	contradictCalls int
	limits          []int
}

func (f *hookFakeMemoryStore) Search(ctx context.Context, in memory.SearchInput) ([]memory.SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.searchCalls++
	f.limits = append(f.limits, in.Limit)
	results := append([]memory.SearchResult(nil), f.results...)
	if in.Limit > 0 && len(results) > in.Limit {
		results = results[:in.Limit]
	}
	return results, nil
}

func (f *hookFakeMemoryStore) ListNeighborsFor(context.Context, []string, int) ([]memory.Neighbour, error) {
	f.neighborCalls++
	return nil, nil
}

func (f *hookFakeMemoryStore) ListContradictors(context.Context, []string) ([]memory.Contradictor, error) {
	f.contradictCalls++
	return nil, nil
}

func (f *hookFakeMemoryStore) counts() map[string]int {
	return map[string]int{
		"search":      f.searchCalls,
		"neighbors":   f.neighborCalls,
		"contradicts": f.contradictCalls,
	}
}

type hookFakeInjectionStore struct {
	suppressed  []string
	recentCalls int
}

func (f *hookFakeInjectionStore) Record(context.Context, []injection.Event) error { return nil }
func (f *hookFakeInjectionStore) ListByRef(context.Context, injection.Kind, string, int) ([]injection.Event, error) {
	return nil, nil
}
func (f *hookFakeInjectionStore) RecentRefIDs(context.Context, injection.Kind, string, time.Time, []injection.Channel) ([]string, error) {
	f.recentCalls++
	return append([]string(nil), f.suppressed...), nil
}

type hookFakeDeliveryStore struct {
	records []delivery.Decision
}

func (f *hookFakeDeliveryStore) RecordDecision(_ context.Context, decision delivery.Decision) error {
	f.records = append(f.records, decision)
	return nil
}

type hookFakeCueStore struct {
	candidates []memory.CueCandidate
	listCalls  int
}

func (f *hookFakeCueStore) ListLive(context.Context, string, string, time.Time) ([]memory.CueCandidate, error) {
	f.listCalls++
	return append([]memory.CueCandidate(nil), f.candidates...), nil
}
func (f *hookFakeCueStore) AddMany(context.Context, string, string, []memory.CueBinding, time.Time) error {
	return nil
}
func (f *hookFakeCueStore) Remove(context.Context, string, string, string, string) error {
	return nil
}

type hookFakeSessionStore struct {
	session session.Session
	gets    int
}

func (f *hookFakeSessionStore) Get(_ context.Context, id string) (*session.Session, error) {
	f.gets++
	if f.session.ID != id {
		return nil, session.ErrNotFound
	}
	copySession := f.session
	return &copySession, nil
}
func (f *hookFakeSessionStore) Insert(context.Context, *session.Session) error { return nil }
func (f *hookFakeSessionStore) Restore(context.Context, *session.Session) (bool, error) {
	return false, nil
}
func (f *hookFakeSessionStore) Close(context.Context, session.CloseInput) error { return nil }
func (f *hookFakeSessionStore) Recent(context.Context, string, int) ([]session.Session, error) {
	return nil, nil
}
func (f *hookFakeSessionStore) RecentInProject(context.Context, string, string, int) ([]session.Session, error) {
	return nil, nil
}
func (f *hookFakeSessionStore) Current(context.Context, string) (*session.Session, error) {
	return nil, session.ErrNotFound
}
func (f *hookFakeSessionStore) ListOpen(context.Context, string) ([]session.Session, error) {
	return nil, nil
}
func (f *hookFakeSessionStore) ListOpenByHost(context.Context, string) ([]session.Session, error) {
	return nil, nil
}
func (f *hookFakeSessionStore) SetGoalIfEmpty(context.Context, string, string) error { return nil }

func hookFakeResult(id, title, content string, bm25 float64, typ memory.ObsType, trust memory.TrustTier, now time.Time) memory.SearchResult {
	return memory.SearchResult{
		Observation: memory.Observation{
			ID: id, AgentID: "bot-a", Project: "proj", Title: title, Content: content,
			Type: typ, Importance: 5, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: trust,
		},
		BM25: bm25, Score: bm25,
	}
}

func hookResultIDs(results []memory.SearchResult) []string {
	ids := make([]string, len(results))
	for i, result := range results {
		ids[i] = result.Observation.ID
	}
	return ids
}

func TestHookPromptRerankBypassKeepsEffectiveInjectionStable(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	query := "exclude low exact hook title"
	results := []memory.SearchResult{
		hookFakeResult("h1", "unrelated one", "body one", 100, memory.TypeConvention, memory.TrustCurated, now),
		hookFakeResult("h2", "duplicate memory", "body duplicate", 90, memory.TypeConvention, memory.TrustCurated, now),
		hookFakeResult("h3", "unrelated three", "body three", 80, memory.TypePattern, memory.TrustCurated, now),
		hookFakeResult("low", query, "low body", 0.4, memory.TypeConvention, memory.TrustCurated, now),
	}
	type run struct {
		ids        []string
		candidates []string
		calls      map[string]int
		limits     []int
		injCalls   int
		formatted  string
		svc        *memory.Service
		store      *hookFakeMemoryStore
	}
	runHook := func(rerank bool) run {
		store := &hookFakeMemoryStore{results: append([]memory.SearchResult(nil), results...)}
		inj := &hookFakeInjectionStore{suppressed: []string{"h2"}}
		svc := memory.NewService(memory.Config{Store: store, Clock: func() time.Time { return now }, RerankEnabled: rerank})
		d := &deps{mem: svc, injections: inj}
		pm := collectPromptMemoryAt(ctx, d, query, "bot-a", "proj", "sess-1", now, false)
		ids := hookResultIDs(pm.Hits)
		if ids == nil {
			ids = []string{}
		}
		candidates := append([]string(nil), pm.CandidateIDs...)
		return run{ids: ids, candidates: candidates, calls: store.counts(), limits: append([]int(nil), store.limits...), injCalls: inj.recentCalls, formatted: formatPromptMemory(pm), svc: svc, store: store}
	}
	off := runHook(false)
	on := runHook(true)

	want := []string{"h1", "h3"}
	if !reflect.DeepEqual(off.ids, want) || len(off.ids) != 2 {
		t.Fatalf("off hook effective IDs=%v want=%v", off.ids, want)
	}
	if !reflect.DeepEqual(on.ids, want) || len(on.ids) != 2 {
		t.Fatalf("on hook effective IDs=%v want=%v (one fewer is a failure, not a pass)", on.ids, want)
	}
	if !reflect.DeepEqual(off.ids, on.ids) {
		t.Fatalf("hook switch changed effective IDs: off=%v on=%v", off.ids, on.ids)
	}
	if !reflect.DeepEqual(off.candidates, on.candidates) {
		t.Fatalf("hook switch changed candidate IDs: off=%v on=%v", off.candidates, on.candidates)
	}
	if off.formatted != on.formatted {
		t.Fatalf("hook switch changed rendered prompt output:\noff=%q\non=%q", off.formatted, on.formatted)
	}
	if !reflect.DeepEqual(off.calls, on.calls) || !reflect.DeepEqual(off.limits, on.limits) || off.injCalls != on.injCalls {
		t.Fatalf("hook switch changed store calls: off=%v limits=%v inj=%d on=%v limits=%v inj=%d", off.calls, off.limits, off.injCalls, on.calls, on.limits, on.injCalls)
	}
	if on.calls["search"] != 1 || on.injCalls != 1 || !reflect.DeepEqual(on.limits, []int{promptMemoryMaxHits * 3}) {
		t.Fatalf("hook made unexpected calls: store=%v limits=%v injection=%d", on.calls, on.limits, on.injCalls)
	}
	// Ordinary search still reranks when the service switch is enabled.
	ordinary, err := on.svc.Search(ctx, memory.SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got := hookResultIDs(ordinary); !reflect.DeepEqual(got, []string{"low", "h1", "h2"}) {
		t.Fatalf("ordinary search did not rerank: %v", got)
	}
	if ordinary[0].Score >= promptMemoryMinScore || ordinary[1].Score < promptMemoryMinScore {
		t.Fatalf("fixture must put low below floor and h1 above: low=%v h1=%v", ordinary[0].Score, ordinary[1].Score)
	}
}

func TestHookPreToolRerankBypassKeepsCueDuplicateTypeAndFloorStable(t *testing.T) {
	now := time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)
	cwd := "C:/hook-work"
	path := "src/exact/low_hook.go"
	query := pathQueryTokens(path, cwd)
	if query == "" {
		t.Fatal("fixture path produced empty query")
	}
	results := []memory.SearchResult{
		hookFakeResult("cue-c", "cue context", "cue body", 100, memory.TypeContext, memory.TrustCurated, now),
		hookFakeResult("supp", "suppressed convention", "supp body", 90, memory.TypeConvention, memory.TrustCurated, now),
		hookFakeResult("ctx", "context type", "ctx body", 80, memory.TypeContext, memory.TrustCurated, now),
		hookFakeResult("pass-a", "pass one", "pass one body", 70, memory.TypeConvention, memory.TrustCurated, now),
		hookFakeResult("raw", "raw record", "raw body", 60, memory.TypePattern, memory.TrustRaw, now),
		hookFakeResult("pass-b", "pass two", "pass two body", 50, memory.TypeConvention, memory.TrustCurated, now),
		hookFakeResult("low", query, "low body", 0.4, memory.TypeConvention, memory.TrustCurated, now),
	}
	cueObs := hookFakeResult("cue-c", "cue context", "cue body", 100, memory.TypeContext, memory.TrustCurated, now).Observation
	cueStore := &hookFakeCueStore{candidates: []memory.CueCandidate{{Observation: cueObs, Cues: []string{"path:**/low_hook.go"}}}}
	managedCtx := access.WithEffective(context.Background(), access.Effective{
		Identity: access.Identity{HostID: "host", SubjectID: "bot-a", ProjectID: "proj", WorkspaceID: "ws", HostInstance: "inst", SessionID: "sess-1"},
		Recall:   true, Inject: true, Capture: true, Touch: true, Write: true,
	})

	type run struct {
		ids          []string
		candidates   []string
		formatted    string
		selected     []string
		deliveries   int
		storeCalls   map[string]int
		limits       []int
		injCalls     int
		cueCalls     int
		sessionCalls int
		svc          *memory.Service
		store        *hookFakeMemoryStore
	}
	runHook := func(rerank bool) run {
		store := &hookFakeMemoryStore{results: append([]memory.SearchResult(nil), results...)}
		inj := &hookFakeInjectionStore{suppressed: []string{"supp"}}
		deliveries := &hookFakeDeliveryStore{}
		cues := &hookFakeCueStore{candidates: append([]memory.CueCandidate(nil), cueStore.candidates...)}
		sessions := &hookFakeSessionStore{session: session.Session{ID: "sess-1", AgentID: "bot-a", Project: "proj", StartedAt: now}}
		svc := memory.NewService(memory.Config{Store: store, Clock: func() time.Time { return now }, RerankEnabled: rerank})
		d := &deps{
			mem: svc, sess: session.NewService(session.Config{Store: sessions}),
			injections: inj, cues: cues, deliveries: deliveries,
		}
		pre := collectPreToolMemoryWithDeps(managedCtx, d, hookInput{CWD: cwd, ToolInput: map[string]any{"file_path": path}})
		ids := hookResultIDs(pre.Hits)
		if ids == nil {
			ids = []string{}
		}
		selected := []string{}
		if len(deliveries.records) > 0 {
			selected = append(selected, deliveries.records[len(deliveries.records)-1].SelectedIDs...)
		}
		return run{
			ids: ids, candidates: append([]string(nil), pre.CandidateIDs...), formatted: formatPreToolMemory(pre),
			selected: selected, deliveries: len(deliveries.records), storeCalls: store.counts(), limits: append([]int(nil), store.limits...),
			injCalls: inj.recentCalls, cueCalls: cues.listCalls, sessionCalls: sessions.gets, svc: svc, store: store,
		}
	}
	off := runHook(false)
	on := runHook(true)

	want := []string{"cue-c", "pass-a", "pass-b"}
	if !reflect.DeepEqual(off.ids, want) || len(off.ids) != 3 {
		t.Fatalf("off pre-tool effective IDs=%v want=%v", off.ids, want)
	}
	if !reflect.DeepEqual(on.ids, want) || len(on.ids) != 3 {
		t.Fatalf("on pre-tool effective IDs=%v want=%v (one fewer is a failure, not a pass)", on.ids, want)
	}
	if !reflect.DeepEqual(off.ids, on.ids) || off.formatted != on.formatted {
		t.Fatalf("hook switch changed pre-tool output: off=%v %q on=%v %q", off.ids, off.formatted, on.ids, on.formatted)
	}
	if !reflect.DeepEqual(off.candidates, on.candidates) {
		t.Fatalf("hook switch changed candidate IDs: off=%v on=%v", off.candidates, on.candidates)
	}
	if !reflect.DeepEqual(off.selected, want) || !reflect.DeepEqual(on.selected, want) {
		t.Fatalf("delivery selected IDs mismatch: off=%v on=%v want=%v", off.selected, on.selected, want)
	}
	if off.deliveries != 1 || on.deliveries != 1 {
		t.Fatalf("delivery records off=%d on=%d", off.deliveries, on.deliveries)
	}
	if !reflect.DeepEqual(off.storeCalls, on.storeCalls) || !reflect.DeepEqual(off.limits, on.limits) || off.injCalls != on.injCalls || off.cueCalls != on.cueCalls || off.sessionCalls != on.sessionCalls {
		t.Fatalf("hook switch changed calls: off store=%v limits=%v inj=%d cue=%d sess=%d on store=%v limits=%v inj=%d cue=%d sess=%d",
			off.storeCalls, off.limits, off.injCalls, off.cueCalls, off.sessionCalls, on.storeCalls, on.limits, on.injCalls, on.cueCalls, on.sessionCalls)
	}
	if on.storeCalls["search"] != 1 || on.injCalls != 1 || on.cueCalls != 1 || on.sessionCalls != 1 || !reflect.DeepEqual(on.limits, []int{preToolMemoryMaxHits * 2 * 3}) {
		t.Fatalf("unexpected pre-tool calls: store=%v limits=%v inj=%d cue=%d sess=%d", on.storeCalls, on.limits, on.injCalls, on.cueCalls, on.sessionCalls)
	}
	// Ordinary search still reranks on the same enabled service.
	ordinary, err := on.svc.Search(managedCtx, memory.SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: preToolMemoryMaxHits * 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(ordinary) == 0 || ordinary[0].Observation.ID != "low" {
		t.Fatalf("ordinary search did not rerank: %v", hookResultIDs(ordinary))
	}
	if ordinary[0].Score >= promptMemoryMinScore {
		t.Fatalf("fixture exact item should be below floor, got %v", ordinary[0].Score)
	}
}
