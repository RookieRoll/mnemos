package memory

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

var rerankTestNow = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

type rerankFakeStore struct {
	mu            sync.Mutex
	results       []SearchResult
	embeddings    []Observation
	neighbors     []Neighbour
	contradictors []Contradictor
	utility       map[string]UtilityEvidence
	revoked       map[string]bool
	searchErr     error
	counts        map[string]int
	searchLimits  []int
}

func newRerankFakeStore(results ...SearchResult) *rerankFakeStore {
	return &rerankFakeStore{
		results: append([]SearchResult(nil), results...),
		counts:  map[string]int{},
		revoked: map[string]bool{},
		utility: map[string]UtilityEvidence{},
	}
}

func (f *rerankFakeStore) record(name string) {
	f.counts[name]++
}

func (f *rerankFakeStore) snapshotCounts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.counts))
	for k, v := range f.counts {
		out[k] = v
	}
	return out
}

func rrResult(id, title, content string, bm25 float64) SearchResult {
	return SearchResult{
		Observation: Observation{
			ID: id, AgentID: "bot-a", Project: "proj", Title: title, Content: content,
			Type: TypePattern, Importance: 5, CreatedAt: rerankTestNow, ValidFrom: rerankTestNow,
			SourceKind: SourceUser, TrustTier: TrustCurated,
		},
		BM25: bm25, Score: bm25,
	}
}

func rrIDs(results []SearchResult) []string {
	out := make([]string, len(results))
	for i, r := range results {
		out[i] = r.Observation.ID
	}
	return out
}

func rrIndex(results []SearchResult, id string) int {
	for i, r := range results {
		if r.Observation.ID == id {
			return i
		}
	}
	return -1
}

func rrContains(ids []string, want string) bool {
	for _, id := range ids {
		if id == want {
			return true
		}
	}
	return false
}

func rrService(store Store, rerank bool) *Service {
	return NewService(Config{Store: store, Clock: func() time.Time { return rerankTestNow }, RerankEnabled: rerank})
}

func rrSearchOutcome(t *testing.T, svc *Service, query string, limit int, scope Scope) SearchOutcome {
	t.Helper()
	in := SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: limit, Scope: scope}
	out, err := svc.SearchOutcome(context.Background(), in)
	if err != nil {
		t.Fatalf("SearchOutcome(%q): %v", query, err)
	}
	return out
}

// ---- Store interface stubs (unused methods fail closed / no-op) ----

func (f *rerankFakeStore) recordOnly(name string) { f.mu.Lock(); f.record(name); f.mu.Unlock() }

func (f *rerankFakeStore) Get(context.Context, string) (*Observation, error) {
	f.recordOnly("Get")
	return nil, ErrNotFound
}
func (f *rerankFakeStore) Export(context.Context) ([]Observation, error) {
	f.recordOnly("Export")
	return nil, nil
}
func (f *rerankFakeStore) Search(ctx context.Context, in SearchInput) ([]SearchResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.record("Search")
	f.searchLimits = append(f.searchLimits, in.Limit)
	err := f.searchErr
	results := append([]SearchResult(nil), f.results...)
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if in.Limit > 0 && len(results) > in.Limit {
		results = results[:in.Limit]
	}
	return results, nil
}
func (f *rerankFakeStore) ListByProject(context.Context, string, string, ObsType, int) ([]Observation, error) {
	f.recordOnly("ListByProject")
	return nil, nil
}
func (f *rerankFakeStore) ListBySession(context.Context, string) ([]Observation, error) {
	f.recordOnly("ListBySession")
	return nil, nil
}
func (f *rerankFakeStore) ListByTitleSimilarity(context.Context, string, string, int) ([]Observation, error) {
	f.recordOnly("ListByTitleSimilarity")
	return nil, nil
}
func (f *rerankFakeStore) FindByContentHash(context.Context, string, string, string) (*Observation, error) {
	f.recordOnly("FindByContentHash")
	return nil, ErrNotFound
}
func (f *rerankFakeStore) ListLinks(context.Context, LinkType, string, int) ([]LinkEdge, error) {
	f.recordOnly("ListLinks")
	return nil, nil
}
func (f *rerankFakeStore) ListNeighborsFor(_ context.Context, ids []string, _ int) ([]Neighbour, error) {
	f.mu.Lock()
	f.record("ListNeighborsFor")
	neighbors := append([]Neighbour(nil), f.neighbors...)
	f.mu.Unlock()
	return neighbors, nil
}
func (f *rerankFakeStore) ListContradictors(_ context.Context, ids []string) ([]Contradictor, error) {
	f.mu.Lock()
	f.record("ListContradictors")
	contradictors := append([]Contradictor(nil), f.contradictors...)
	f.mu.Unlock()
	return contradictors, nil
}
func (f *rerankFakeStore) ListPinned(context.Context, string, string, int) ([]Observation, error) {
	f.recordOnly("ListPinned")
	return nil, nil
}
func (f *rerankFakeStore) ListByTrustTier(context.Context, string, TrustTier, int) ([]Observation, error) {
	f.recordOnly("ListByTrustTier")
	return nil, nil
}
func (f *rerankFakeStore) Stats(context.Context) (Stats, error) {
	f.recordOnly("Stats")
	return Stats{}, nil
}
func (f *rerankFakeStore) Insert(context.Context, *Observation) error {
	f.recordOnly("Insert")
	return nil
}
func (f *rerankFakeStore) Restore(context.Context, *Observation) (bool, error) {
	f.recordOnly("Restore")
	return false, nil
}
func (f *rerankFakeStore) Delete(context.Context, string) error {
	f.recordOnly("Delete")
	return nil
}
func (f *rerankFakeStore) Invalidate(context.Context, string, time.Time) error {
	f.recordOnly("Invalidate")
	return nil
}
func (f *rerankFakeStore) Link(context.Context, string, string, LinkType) error {
	f.recordOnly("Link")
	return nil
}
func (f *rerankFakeStore) BumpAccess(context.Context, string) error {
	f.recordOnly("BumpAccess")
	return nil
}
func (f *rerankFakeStore) SetTrustTier(context.Context, string, TrustTier) error {
	f.recordOnly("SetTrustTier")
	return nil
}
func (f *rerankFakeStore) SetPinned(context.Context, string, bool) error {
	f.recordOnly("SetPinned")
	return nil
}
func (f *rerankFakeStore) Prune(context.Context, time.Time) (int64, error) {
	f.recordOnly("Prune")
	return 0, nil
}
func (f *rerankFakeStore) DecayImportance(context.Context, int, int) (int64, error) {
	f.recordOnly("DecayImportance")
	return 0, nil
}
func (f *rerankFakeStore) MarkExported(context.Context, string, time.Time) error {
	f.recordOnly("MarkExported")
	return nil
}
func (f *rerankFakeStore) UpdateEmbedding(context.Context, string, string, []float32) error {
	f.recordOnly("UpdateEmbedding")
	return nil
}
func (f *rerankFakeStore) ListMissingEmbeddings(context.Context, int) ([]Observation, error) {
	f.recordOnly("ListMissingEmbeddings")
	return nil, nil
}
func (f *rerankFakeStore) ListEmbeddings(context.Context, SearchInput) ([]Observation, error) {
	f.mu.Lock()
	f.record("ListEmbeddings")
	embeddings := append([]Observation(nil), f.embeddings...)
	f.mu.Unlock()
	return embeddings, nil
}

// Optional 2C test interfaces.
func (f *rerankFakeStore) RecheckReadVisible(_ context.Context, id string, _ Scope, _ string, _ string, _, _ bool, at time.Time) (bool, error) {
	return f.RecheckReadVisibleAt(context.Background(), id, "", "", "", false, false, time.Time{}, at)
}

func (f *rerankFakeStore) RecheckReadVisibleAt(_ context.Context, id string, _ Scope, _ string, _ string, _, _ bool, _, _ time.Time) (bool, error) {
	f.mu.Lock()
	f.record("RecheckReadVisibleAt")
	revoked := f.revoked[id]
	f.mu.Unlock()
	return !revoked, nil
}
func (f *rerankFakeStore) UtilityEvidence(_ context.Context, _, _ string, ids []string) (map[string]UtilityEvidence, error) {
	f.mu.Lock()
	f.record("UtilityEvidence")
	out := make(map[string]UtilityEvidence, len(ids))
	for _, id := range ids {
		out[id] = f.utility[id]
	}
	f.mu.Unlock()
	return out, nil
}

type rerankFakeEmbedder struct {
	dim int
	vec []float32
}

func (e rerankFakeEmbedder) Embed(context.Context, string) ([]float32, error) { return e.vec, nil }
func (e rerankFakeEmbedder) Dimension() int                                   { return e.dim }
func (e rerankFakeEmbedder) Model() string                                    { return "rerank-fake" }

func TestRerank2CDisabledEquivalenceAndNoExtraStoreCalls(t *testing.T) {
	query := "exact target phrase"
	results := make([]SearchResult, 0, 12)
	for i := 0; i < 12; i++ {
		title := fmt.Sprintf("other %d", i)
		if i == 2 {
			title = query
		}
		results = append(results, rrResult(fmt.Sprintf("d%02d", i), title, "body unrelated", float64(120-i*10)))
	}
	offStore := newRerankFakeStore(results...)
	onStore := newRerankFakeStore(results...)
	offSvc := rrService(offStore, false)
	onSvc := rrService(onStore, true)
	if offSvc.RerankEnabled() {
		t.Fatal("rerank must default off in Service")
	}
	if !onSvc.RerankEnabled() {
		t.Fatal("rerank config not wired")
	}
	off := rrSearchOutcome(t, offSvc, query, 20, "")
	on := rrSearchOutcome(t, onSvc, query, 20, "")
	if got, want := rrIDs(off.Results), []string{"d00", "d01", "d02", "d03", "d04", "d05", "d06", "d07", "d08", "d09", "d10", "d11"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("off order=%v want legacy order %v", got, want)
	}
	if on.Results[0].Observation.ID != "d02" {
		t.Fatalf("on top=%s want exact target d02", on.Results[0].Observation.ID)
	}
	if len(on.Results) != len(off.Results) || on.Mode != off.Mode {
		t.Fatalf("on/off shape drifted: off=%+v on=%+v", off, on)
	}
	for i := 10; i < 12; i++ {
		if on.Results[i].Observation.ID != off.Results[i].Observation.ID {
			t.Fatalf("tail index %d changed: on=%s off=%s", i, on.Results[i].Observation.ID, off.Results[i].Observation.ID)
		}
	}
	offByID := map[string]SearchResult{}
	for _, r := range off.Results {
		offByID[r.Observation.ID] = r
	}
	for _, r := range on.Results {
		if !reflect.DeepEqual(r, offByID[r.Observation.ID]) {
			t.Fatalf("rerank changed result fields for %s: on=%+v off=%+v", r.Observation.ID, r, offByID[r.Observation.ID])
		}
	}
	offCounts, onCounts := offStore.snapshotCounts(), onStore.snapshotCounts()
	if !reflect.DeepEqual(offCounts, onCounts) {
		t.Fatalf("rerank added store calls: off=%v on=%v", offCounts, onCounts)
	}
	if onCounts["Search"] != 1 || onStore.searchLimits[0] != 60 {
		t.Fatalf("limit*3/store call contract broken: counts=%v limits=%v", onCounts, onStore.searchLimits)
	}
}

func TestRerank2CLimitWindowsAndFixedPrefix(t *testing.T) {
	cases := []struct {
		name      string
		limit     int
		total     int
		exactAt   int
		wantLimit int
	}{
		{"limit1", 1, 8, 2, 3},
		{"limit5", 5, 12, 5, 15},
		{"limit10", 10, 15, 5, 30},
		{"limit20", 20, 20, 5, 60},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			query := "window target"
			results := make([]SearchResult, 0, tc.total)
			for i := 0; i < tc.total; i++ {
				title := fmt.Sprintf("candidate %d", i)
				if i == tc.exactAt || i == 10 {
					title = query
				}
				results = append(results, rrResult(fmt.Sprintf("w%02d", i), title, "body", float64(100-i*3)))
			}
			offStore := newRerankFakeStore(results...)
			onStore := newRerankFakeStore(results...)
			off := rrSearchOutcome(t, rrService(offStore, false), query, tc.limit, "")
			on := rrSearchOutcome(t, rrService(onStore, true), query, tc.limit, "")
			if onStore.searchLimits[0] != tc.wantLimit || offStore.searchLimits[0] != tc.wantLimit {
				t.Fatalf("search limits off=%v on=%v want %d", offStore.searchLimits, onStore.searchLimits, tc.wantLimit)
			}
			if tc.limit == 1 || tc.limit == 5 {
				want := fmt.Sprintf("w%02d", tc.exactAt)
				if on.Results[0].Observation.ID != want {
					t.Fatalf("small limit should allow promoted page member: top=%s want %s", on.Results[0].Observation.ID, want)
				}
				if rrIDs(on.Results)[0] == rrIDs(off.Results)[0] {
					t.Fatalf("fixture failed to exercise small-limit membership change: %v", rrIDs(on.Results))
				}
				return
			}
			if len(on.Results) != len(off.Results) {
				t.Fatalf("result count changed: off=%d on=%d", len(off.Results), len(on.Results))
			}
			offSet := map[string]bool{}
			for _, r := range off.Results {
				offSet[r.Observation.ID] = true
			}
			for _, r := range on.Results {
				if !offSet[r.Observation.ID] {
					t.Fatalf("limit>=10 changed page membership: on=%v off=%v", rrIDs(on.Results), rrIDs(off.Results))
				}
			}
			if on.Results[0].Observation.ID != fmt.Sprintf("w%02d", tc.exactAt) {
				t.Fatalf("on top=%s want exact candidate", on.Results[0].Observation.ID)
			}
			if tc.limit == 20 {
				for i := 10; i < 20; i++ {
					if on.Results[i].Observation.ID != off.Results[i].Observation.ID {
						t.Fatalf("candidate prefix not fixed at %d: on=%s off=%s", i, on.Results[i].Observation.ID, off.Results[i].Observation.ID)
					}
				}
				if on.Results[10].Observation.ID != "w10" {
					t.Fatalf("11th exact-title candidate moved into prefix: %s", on.Results[10].Observation.ID)
				}
			}
		})
	}
}

func TestRerank2CQueryCapsTitleContentTruncationAndNormalization(t *testing.T) {
	t.Run("query rune and unique term caps", func(t *testing.T) {
		query := "target term"
		results := []SearchResult{
			rrResult("a", "unrelated", "body", 100),
			rrResult("b", query, "body", 90),
		}
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), query, 10, "")
		if on.Results[0].Observation.ID != "b" {
			t.Fatalf("base query did not promote exact target: %v", rrIDs(on.Results))
		}
		overRunes := strings.Repeat("界", 129)
		skipRunes := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), overRunes, 10, "")
		if got := rrIDs(skipRunes.Results); !reflect.DeepEqual(got, []string{"a", "b"}) {
			t.Fatalf("over-128-rune query should skip rerank, got %v", got)
		}
		eight := "a b c d e f g h"
		results8 := []SearchResult{
			rrResult("x", "unrelated", "body", 100),
			rrResult("y", eight, "body", 90),
		}
		out8 := rrSearchOutcome(t, rrService(newRerankFakeStore(results8...), true), eight, 10, "")
		if out8.Results[0].Observation.ID != "y" {
			t.Fatalf("8 unique terms should be allowed, got %v", rrIDs(out8.Results))
		}
		nine := "a b c d e f g h i"
		skip9 := rrSearchOutcome(t, rrService(newRerankFakeStore(results8...), true), nine, 10, "")
		if got := rrIDs(skip9.Results); !reflect.DeepEqual(got, []string{"x", "y"}) {
			t.Fatalf("9 unique terms should skip rerank, got %v", got)
		}
	})
	t.Run("title truncation never exact", func(t *testing.T) {
		query := strings.Repeat("a", 128)
		results := []SearchResult{
			rrResult("truncated", query+"b", "body", 100),
			rrResult("exact", query, "body", 90),
		}
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), query, 10, "")
		if on.Results[0].Observation.ID != "exact" {
			t.Fatalf("truncated title must not be exact: %v", rrIDs(on.Results))
		}
	})
	t.Run("title normalization trim and case", func(t *testing.T) {
		results := []SearchResult{
			rrResult("a", "unrelated", "body", 100),
			rrResult("b", "  foo_bar 用户配置  ", "body", 90),
		}
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), "Foo_Bar 用户配置", 10, "")
		if on.Results[0].Observation.ID != "b" {
			t.Fatalf("normalized exact title should win: %v", rrIDs(on.Results))
		}
	})
	t.Run("content bounded to 1024 runes before normalize", func(t *testing.T) {
		results := []SearchResult{
			rrResult("late", "none", strings.Repeat("x", 1024)+"tailterm", 100),
			rrResult("inside", "none", "prefix tailterm suffix", 90),
		}
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), "tailterm", 10, "")
		if on.Results[0].Observation.ID != "inside" {
			t.Fatalf("content past 1024 runes must not match: %v", rrIDs(on.Results))
		}
	})
}

func TestRerank2CTitleContentOnlyAndCoverageDistanceTies(t *testing.T) {
	t.Run("snippet and warning ignored", func(t *testing.T) {
		r0 := rrResult("snippet-only", "nothing", "nothing", 100)
		r0.Snippet = "WARNING: Contradicted by secretterm secretterm"
		r1 := rrResult("content-hit", "other", "contains secretterm", 90)
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(r0, r1), true), "secretterm", 10, "")
		if on.Results[0].Observation.ID != "content-hit" {
			t.Fatalf("snippet/warning must not drive rerank: %v", rrIDs(on.Results))
		}
	})
	t.Run("coverage then distance then stable tie", func(t *testing.T) {
		query := "alpha beta gamma"
		far := strings.Repeat("x", 80) + " alpha " + strings.Repeat("y", 80) + " beta " + strings.Repeat("z", 80) + " gamma"
		results := []SearchResult{
			rrResult("far", "none", far, 100),
			rrResult("close", "none", "alpha beta gamma", 90),
			rrResult("two", "none", "alpha beta", 80),
			rrResult("tie-a", query, "body", 70),
			rrResult("tie-b", query, "body", 60),
		}
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), query, 10, "")
		got := rrIDs(on.Results)
		want := []string{"tie-a", "tie-b", "close", "far", "two"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("order=%v want %v", got, want)
		}
		// No-answer query leaves the baseline order untouched.
		empty := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), "zzz-no-match", 10, "")
		if got := rrIDs(empty.Results); !reflect.DeepEqual(got, []string{"far", "close", "two", "tie-a", "tie-b"}) {
			t.Fatalf("no-answer order changed: %v", got)
		}
	})
	t.Run("chinese terms use rune distance", func(t *testing.T) {
		far := "数据库" + strings.Repeat("远", 30) + "索引"
		close := "数据库索引"
		results := []SearchResult{
			rrResult("far", "none", far, 100),
			rrResult("close", "none", close, 90),
		}
		on := rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), "数据库 索引", 10, "")
		if on.Results[0].Observation.ID != "close" {
			t.Fatalf("closer Chinese terms should rank first: %v", rrIDs(on.Results))
		}
	})
}

func TestRerank2CConflictFixedBarrierAndWarningNotPromoted(t *testing.T) {
	query := "barrierterm"
	results := []SearchResult{
		rrResult("A", "none", "body", 2000),
		rrResult("B-conflict-exact", query, "body", 1000),
		rrResult("C", "none", "body", 2),
		rrResult("D-exact-after", query, "body", 1),
		rrResult("E", "none", "body", 0.5),
	}
	ref := Observation{
		ID: "ref-1", AgentID: "bot-a", Project: "proj", Title: "barrierterm refutation warning",
		Content: "the contradiction text mentions barrierterm", Type: TypePattern,
		CreatedAt: rerankTestNow, ValidFrom: rerankTestNow, SourceKind: SourceUser, TrustTier: TrustCurated,
	}
	store := newRerankFakeStore(results...)
	store.contradictors = []Contradictor{{CandidateID: "B-conflict-exact", Observation: ref}}
	off := rrSearchOutcome(t, rrService(store, false), query, 10, "")
	store2 := newRerankFakeStore(results...)
	store2.contradictors = []Contradictor{{CandidateID: "B-conflict-exact", Observation: ref}}
	on := rrSearchOutcome(t, rrService(store2, true), query, 10, "")
	offIDs, onIDs := rrIDs(off.Results), rrIDs(on.Results)
	wantOff := []string{"A", "B-conflict-exact", "C", "D-exact-after", "E"}
	if !reflect.DeepEqual(offIDs, wantOff) {
		t.Fatalf("fixture off order=%v want %v", offIDs, wantOff)
	}
	if bi := rrIndex(on.Results, "B-conflict-exact"); bi != 1 {
		t.Fatalf("conflict item moved from fixed barrier index 1: %v", onIDs)
	}
	if onIDs[0] != "A" {
		t.Fatalf("non-conflict item crossed conflict barrier: %v", onIDs)
	}
	if onIDs[2] != "D-exact-after" {
		t.Fatalf("post-barrier segment did not rerank internally: %v", onIDs)
	}
	if !strings.HasPrefix(on.Results[1].Snippet, "[WARNING: Contradicted by ") {
		t.Fatalf("conflict warning changed/dropped: %q", on.Results[1].Snippet)
	}
	if !reflect.DeepEqual(on.Results[1].ContradictedBy, off.Results[1].ContradictedBy) {
		t.Fatalf("contradiction refs changed: on=%v off=%v", on.Results[1].ContradictedBy, off.Results[1].ContradictedBy)
	}
}

func TestRerank2CHybridVectorOnlyAndPureKeyword(t *testing.T) {
	query := "vector_exact_title"
	keyword := rrResult("kw-only", "unrelated", "no match body", 100)
	vecObs := Observation{
		ID: "vec-only", AgentID: "bot-a", Project: "proj", Title: query, Content: "vector body",
		Type: TypePattern, Importance: 5, CreatedAt: rerankTestNow, ValidFrom: rerankTestNow,
		SourceKind: SourceUser, TrustTier: TrustCurated,
		Embedding: []float32{0.6, 0.8, 0, 0}, EmbeddingModel: "rerank-fake",
	}
	storeOff := newRerankFakeStore(keyword)
	storeOff.embeddings = []Observation{vecObs}
	storeOn := newRerankFakeStore(keyword)
	storeOn.embeddings = []Observation{vecObs}
	emb := rerankFakeEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}}
	offSvc := NewService(Config{Store: storeOff, Embedder: emb, Clock: func() time.Time { return rerankTestNow }})
	onSvc := NewService(Config{Store: storeOn, Embedder: emb, Clock: func() time.Time { return rerankTestNow }, RerankEnabled: true})
	off := rrSearchOutcome(t, offSvc, query, 10, "")
	on := rrSearchOutcome(t, onSvc, query, 10, "")
	if off.Mode != RetrievalHybrid || on.Mode != RetrievalHybrid {
		t.Fatalf("mode off=%s on=%s want hybrid", off.Mode, on.Mode)
	}
	if len(off.Results) != 2 || len(on.Results) != 2 {
		t.Fatalf("vector-only candidate missing: off=%v on=%v", rrIDs(off.Results), rrIDs(on.Results))
	}
	if on.Results[0].Observation.ID != "vec-only" {
		t.Fatalf("vector-only exact title not promoted: %v", rrIDs(on.Results))
	}
	offByID := map[string]SearchResult{}
	for _, r := range off.Results {
		offByID[r.Observation.ID] = r
	}
	for _, r := range on.Results {
		if !reflect.DeepEqual(r, offByID[r.Observation.ID]) {
			t.Fatalf("hybrid fields changed for %s: on=%+v off=%+v", r.Observation.ID, r, offByID[r.Observation.ID])
		}
	}
	offCounts, onCounts := storeOff.snapshotCounts(), storeOn.snapshotCounts()
	if !reflect.DeepEqual(offCounts, onCounts) {
		t.Fatalf("hybrid rerank added store calls: off=%v on=%v", offCounts, onCounts)
	}

	// Pure keyword path works without any embedder.
	kwStore := newRerankFakeStore(rrResult("k1", "other", "body", 100), rrResult("k2", "pure keyword title", "body", 80))
	kw := rrSearchOutcome(t, rrService(kwStore, true), "pure keyword title", 10, "")
	if kw.Mode != RetrievalFTS || kw.Results[0].Observation.ID != "k2" {
		t.Fatalf("pure keyword rerank failed: mode=%s ids=%v", kw.Mode, rrIDs(kw.Results))
	}
}

func TestRerank2CRevocationAndLowConfidencePreserved(t *testing.T) {
	query := "revoked exact"
	results := []SearchResult{
		rrResult("keep-a", "other", "body", 100),
		rrResult("revoked", query, "body", 90),
		rrResult("keep-b", "other", "body", 80),
	}
	makeStore := func() *rerankFakeStore {
		s := newRerankFakeStore(results...)
		s.revoked["revoked"] = true
		return s
	}
	off := rrSearchOutcome(t, rrService(makeStore(), false), query, 10, ScopeProject)
	on := rrSearchOutcome(t, rrService(makeStore(), true), query, 10, ScopeProject)
	if rrContains(rrIDs(on.Results), "revoked") || rrContains(rrIDs(off.Results), "revoked") {
		t.Fatalf("revoked candidate leaked: off=%v on=%v", rrIDs(off.Results), rrIDs(on.Results))
	}
	if !reflect.DeepEqual(rrIDs(off.Results), []string{"keep-a", "keep-b"}) || !reflect.DeepEqual(rrIDs(on.Results), []string{"keep-a", "keep-b"}) {
		t.Fatalf("revocation changed ordering or membership: off=%v on=%v", rrIDs(off.Results), rrIDs(on.Results))
	}
	offStore, onStore := makeStore(), makeStore()
	_ = rrSearchOutcome(t, rrService(offStore, false), query, 10, ScopeProject)
	_ = rrSearchOutcome(t, rrService(onStore, true), query, 10, ScopeProject)
	if !reflect.DeepEqual(offStore.snapshotCounts(), onStore.snapshotCounts()) {
		t.Fatalf("revocation rerank added store calls: off=%v on=%v", offStore.snapshotCounts(), onStore.snapshotCounts())
	}

	// Rerank never reopens the low-confidence gate: exact title with low score
	// still abstains when the threshold is above every kept score.
	lowStore := newRerankFakeStore(rrResult("low-exact", query, "body", 0.5))
	lowSvc := NewService(Config{Store: lowStore, Clock: func() time.Time { return rerankTestNow }, RerankEnabled: true, LowConfidenceThreshold: 0.99})
	low, err := lowSvc.SearchOutcome(context.Background(), SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	if len(low.Results) != 0 || !low.LowConfidence || low.LowConfidenceReason != "below_threshold" {
		t.Fatalf("rerank bypassed low-confidence gate: %+v", low)
	}
}

func TestRerank2CUtilityPrecedenceAndFields(t *testing.T) {
	query := "utility exact"
	results := []SearchResult{
		rrResult("noise", "other", "body", 20),
		rrResult("prefer", "other", "body", 20),
		rrResult("target", query, "body", 20),
	}
	makeStore := func() *rerankFakeStore {
		s := newRerankFakeStore(results...)
		s.utility["noise"] = UtilityEvidence{Exposures: 4}
		s.utility["prefer"] = UtilityEvidence{Exposures: 4, Selections: 3}
		return s
	}
	offSvc := NewService(Config{Store: makeStore(), Clock: func() time.Time { return rerankTestNow }, UtilityEnabled: true})
	onSvc := NewService(Config{Store: makeStore(), Clock: func() time.Time { return rerankTestNow }, UtilityEnabled: true, RerankEnabled: true})
	off := rrSearchOutcome(t, offSvc, query, 10, "")
	on := rrSearchOutcome(t, onSvc, query, 10, "")
	// Utility runs first: equal base scores with utility factors order prefer,target,noise.
	if got := rrIDs(off.Results); !reflect.DeepEqual(got, []string{"prefer", "target", "noise"}) {
		t.Fatalf("utility off-rerank order=%v", got)
	}
	// Rerank runs after utility and reorders without touching factors/scores.
	if got := rrIDs(on.Results); !reflect.DeepEqual(got, []string{"target", "prefer", "noise"}) {
		t.Fatalf("rerank after utility order=%v", got)
	}
	offByID := map[string]SearchResult{}
	for _, r := range off.Results {
		offByID[r.Observation.ID] = r
	}
	for _, r := range on.Results {
		if !reflect.DeepEqual(r, offByID[r.Observation.ID]) {
			t.Fatalf("utility/score fields changed by rerank for %s: on=%+v off=%+v", r.Observation.ID, r, offByID[r.Observation.ID])
		}
	}
}

func TestRerank2CSmallLimitHookSecondaryScoreFilterRisk(t *testing.T) {
	const hookPromptMemoryMinScore = 0.10
	query := "low exact title"
	results := []SearchResult{
		rrResult("h1", "other", "body", 20),
		rrResult("h2", "other", "body", 19),
		rrResult("h3", "other", "body", 18),
		rrResult("low", query, "body", 0.5), // base score below the hook's 0.10 floor
	}
	offStore := newRerankFakeStore(results...)
	onStore := newRerankFakeStore(results...)
	offSvc := rrService(offStore, false)
	onSvc := rrService(onStore, true)
	off := rrSearchOutcome(t, offSvc, query, 3, "")
	if got := rrIDs(off.Results); !reflect.DeepEqual(got, []string{"h1", "h2", "h3"}) {
		t.Fatalf("off small page=%v", got)
	}

	// Ordinary search still reranks on the final page (J1): the low-score exact
	// item is promoted and h3 falls off the Limit=3 page.
	ordinary, err := onSvc.Search(context.Background(), SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got := rrIDs(ordinary); !reflect.DeepEqual(got, []string{"low", "h1", "h2"}) {
		t.Fatalf("ordinary small page=%v", got)
	}
	if ordinary[0].Score >= hookPromptMemoryMinScore {
		t.Fatalf("fixture expects promoted low base score, got %v", ordinary[0].Score)
	}

	// The real hook path uses the single-call no-rerank entry: its page is
	// identical to the disabled service and keeps all three valid hits after
	// applying the unchanged hook floor. Returning one fewer is a failure.
	hookOff, err := offSvc.SearchWithoutRerank(context.Background(), SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	hookOn, err := onSvc.SearchWithoutRerank(context.Background(), SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if got := rrIDs(hookOff); !reflect.DeepEqual(got, []string{"h1", "h2", "h3"}) {
		t.Fatalf("hook off page=%v", got)
	}
	if got := rrIDs(hookOn); !reflect.DeepEqual(got, []string{"h1", "h2", "h3"}) {
		t.Fatalf("hook on page=%v (one fewer is a failure)", got)
	}
	var hookKeptOff, hookKeptOn []string
	for _, r := range hookOff {
		if r.Score >= hookPromptMemoryMinScore {
			hookKeptOff = append(hookKeptOff, r.Observation.ID)
		}
	}
	for _, r := range hookOn {
		if r.Score >= hookPromptMemoryMinScore {
			hookKeptOn = append(hookKeptOn, r.Observation.ID)
		}
	}
	if !reflect.DeepEqual(hookKeptOff, []string{"h1", "h2", "h3"}) || !reflect.DeepEqual(hookKeptOn, hookKeptOff) {
		t.Fatalf("hook effective IDs not stable: off=%v on=%v", hookKeptOff, hookKeptOn)
	}
	if !reflect.DeepEqual(offStore.snapshotCounts(), onStore.snapshotCounts()) {
		t.Fatalf("hook no-rerank call counts changed: off=%v on=%v", offStore.snapshotCounts(), onStore.snapshotCounts())
	}
	// Searching through the public ordinary path again still reranks: the
	// hook override is per-call and leaves the shared service switch intact.
	onceMore := rrSearchOutcome(t, onSvc, query, 3, "")
	if got := rrIDs(onceMore.Results); !reflect.DeepEqual(got, []string{"low", "h1", "h2"}) {
		t.Fatalf("service rerank state changed after hook call: %v", got)
	}
}

func TestRerank2CSearchWithoutRerankIsSingleCallOverride(t *testing.T) {
	query := "low exact title"
	base := []SearchResult{
		rrResult("a", "other", "body", 20),
		rrResult("b", "other", "body", 19),
		rrResult("low", query, "body", 0.5),
	}
	offStore := newRerankFakeStore(base...)
	onStore := newRerankFakeStore(base...)
	offSvc := rrService(offStore, false)
	onSvc := rrService(onStore, true)
	ctx := context.Background()
	in := SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 3}

	noRerankOff, err := offSvc.SearchWithoutRerank(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	noRerankOn, err := onSvc.SearchWithoutRerank(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rrIDs(noRerankOff), []string{"a", "b", "low"}) || !reflect.DeepEqual(rrIDs(noRerankOn), rrIDs(noRerankOff)) {
		t.Fatalf("no-rerank mismatch: off=%v on=%v", rrIDs(noRerankOff), rrIDs(noRerankOn))
	}
	if !reflect.DeepEqual(offStore.snapshotCounts(), onStore.snapshotCounts()) {
		t.Fatalf("no-rerank added store calls: off=%v on=%v", offStore.snapshotCounts(), onStore.snapshotCounts())
	}
	normal, err := onSvc.Search(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if got := rrIDs(normal); !reflect.DeepEqual(got, []string{"low", "a", "b"}) {
		t.Fatalf("normal search after no-rerank=%v", got)
	}
}

func TestRerank2CAbnormalBudgetErrorsAndFallback(t *testing.T) {
	query := "panic query"
	base := []SearchResult{
		rrResult("a", "none", "body", 100),
		rrResult("b", query, "body", 90),
		rrResult("c", "none", "body", 80),
	}
	ids := []string{"a", "b", "c"}

	t.Run("panic falls back to original order", func(t *testing.T) {
		results := append([]SearchResult(nil), base...)
		ok := applyRerankWindow(query, results, func(string, []SearchResult, int) (rerankPlan, bool) {
			panic("injected rerank panic")
		}, rerankWorkBudget)
		if ok || !reflect.DeepEqual(rrIDs(results), ids) {
			t.Fatalf("panic fallback ok=%v ids=%v", ok, rrIDs(results))
		}
	})
	t.Run("invalid plan falls back", func(t *testing.T) {
		results := append([]SearchResult(nil), base...)
		ok := applyRerankWindow(query, results, func(string, []SearchResult, int) (rerankPlan, bool) {
			return rerankPlan{window: 3, perm: [rerankMaxWindow]int{2, 2, 0}, changed: true}, true
		}, rerankWorkBudget)
		if ok || !reflect.DeepEqual(rrIDs(results), ids) {
			t.Fatalf("invalid plan fallback ok=%v ids=%v", ok, rrIDs(results))
		}
	})
	t.Run("budget exhaustion falls back", func(t *testing.T) {
		results := append([]SearchResult(nil), base...)
		ok := applyRerankWindow(query, results, computeRerankPlan, 1)
		if ok || !reflect.DeepEqual(rrIDs(results), ids) {
			t.Fatalf("budget fallback ok=%v ids=%v", ok, rrIDs(results))
		}
	})
	t.Run("over-limit query skips without mutation", func(t *testing.T) {
		results := append([]SearchResult(nil), base...)
		ok := applyRerankWindow(strings.Repeat("q", 129), results, computeRerankPlan, rerankWorkBudget)
		if ok || !reflect.DeepEqual(rrIDs(results), ids) {
			t.Fatalf("over-limit skip ok=%v ids=%v", ok, rrIDs(results))
		}
	})
	t.Run("storage cancellation and permission errors propagate", func(t *testing.T) {
		sentinel := errors.New("storage boom")
		store := newRerankFakeStore(base...)
		store.searchErr = sentinel
		_, err := rrService(store, true).SearchOutcome(context.Background(), SearchInput{Query: query, AgentID: "bot-a", Project: "proj"})
		if !errors.Is(err, sentinel) {
			t.Fatalf("storage error masked: %v", err)
		}
		okStore := newRerankFakeStore(base...)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := rrService(okStore, true).SearchOutcome(ctx, SearchInput{Query: query, AgentID: "bot-a", Project: "proj"}); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel error masked: %v", err)
		}
		if _, err := rrService(newRerankFakeStore(base...), true).SearchOutcome(context.Background(), SearchInput{Query: query, Scope: ScopeProject, AgentID: "bot-a", Project: ""}); err == nil {
			t.Fatal("permission/scope error was swallowed")
		}
	})
}

func TestRerank2CConcurrentLongTextDeterministic(t *testing.T) {
	query := "数据库 api_key 迁移索引"
	terms := []string{"数据库", "api_key", "迁移索引", "noise"}
	results := make([]SearchResult, 0, 10)
	for i := 0; i < 10; i++ {
		// Explicitly bounded inputs near their caps.
		titleRunes := []rune(strings.Join(terms[:3], " ") + strings.Repeat(fmt.Sprintf("题%d", i), 40))
		if len(titleRunes) > rerankMaxTitleRunes {
			titleRunes = titleRunes[:rerankMaxTitleRunes]
		}
		contentRunes := []rune(strings.Repeat(fmt.Sprintf("正文%d filler ", i), 100) + strings.Join(terms[:3], " close "))
		if len(contentRunes) > rerankMaxContentRunes {
			contentRunes = contentRunes[:rerankMaxContentRunes]
		}
		results = append(results, rrResult(fmt.Sprintf("long-%02d", i), string(titleRunes), string(contentRunes), float64(100-i)))
	}
	expected := rrIDs(rrSearchOutcome(t, rrService(newRerankFakeStore(results...), true), query, 10, "").Results)
	svc := rrService(newRerankFakeStore(results...), true)
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				out, err := svc.SearchOutcome(context.Background(), SearchInput{Query: query, AgentID: "bot-a", Project: "proj", Limit: 10})
				if err != nil {
					errCh <- err
					return
				}
				if got := rrIDs(out.Results); !reflect.DeepEqual(got, expected) {
					errCh <- fmt.Errorf("nondeterministic concurrent order got=%v want=%v", got, expected)
					return
				}
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
}

func TestRerank2CMatcherDirectCoverageAndDistance(t *testing.T) {
	// Direct helper sanity for the pairwise metric: two terms closer rank
	// better only after exact/coverage, and conflict barriers are absolute.
	query := "foo_bar 用户配置"
	results := []SearchResult{
		rrResult("far", "none", "foo_bar"+strings.Repeat("x", 40)+"用户配置", 100),
		rrResult("near", "none", "foo_bar 用户配置", 90),
	}
	plan, ok := computeRerankPlan(query, results, rerankWorkBudget)
	if !ok || !plan.changed || plan.perm[0] != 1 || plan.perm[1] != 0 {
		t.Fatalf("direct plan=%+v ok=%v want [near,far]", plan, ok)
	}
}

func TestRerank2CUnicodeNormalizationMatchesLowercase(t *testing.T) {
	var buf [rerankMaxTitleBytes]byte
	got, truncated, ok := normalizeRerankText("CAFÉ 用户配置", rerankMaxTitleRunes, buf[:])
	if !ok || truncated || string(got) != "café 用户配置" {
		t.Fatalf("normalize=%q truncated=%v ok=%v want café 用户配置", got, truncated, ok)
	}
	// The 129th rune flips truncated, even when the retained prefix would match.
	long := strings.Repeat("a", 128) + "b"
	out, cut, ok := normalizeRerankText(long, rerankMaxTitleRunes, buf[:])
	if !ok || !cut || len(out) != 128 {
		t.Fatalf("long normalize len=%d cut=%v ok=%v", len(out), cut, ok)
	}
}
