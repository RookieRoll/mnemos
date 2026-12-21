package storage

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func round3PublicationConfig(enabled bool, approvers map[string][]string) memory.GlobalPublicationConfig {
	return memory.GlobalPublicationConfig{Enabled: enabled, Approvers: approvers}
}

func round3VerificationConfig() memory.VerificationConfig {
	return memory.VerificationConfig{
		Enabled: true,
		Reviewers: map[string][]string{
			"proj-a": {"reviewer"}, "proj-b": {"reviewer"}, "proj-a2": {"reviewer"},
		},
	}
}

func TestCombinedIndependentOfGlobalAndStopsExistingGrantProjection(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := scopeService(db)
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxB := access.WithFixedScope(ctx, "bot-b", "proj-b")
		ctxBP := access.WithTrustedPersonalTask(ctx, "bot-b")
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")

		personal, err := svc.Save(ctxBP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "personal switch token", Content: "switchtoken personal only",
			Type: memory.TypePreference,
		})
		if err != nil {
			t.Fatal(err)
		}
		projectB, err := svc.Save(ctxB, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-b", Title: "project switch token", Content: "switchtoken project b only",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		sourceA, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "global switch source", Content: "switchtoken global source",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: sourceA.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-switch", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		grant, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: sourceA.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour),
			EventKey: "apply-switch", Reason: "combined switch test",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{
			GrantID: grant.ID, Basis: "independent approve", EventKey: "approve-switch",
		}); err != nil {
			t.Fatal(err)
		}
		if err := memory.NewCueService(memory.CueConfig{Store: db.Cues()}).Add(ctxA, "bot-a", "proj-a", sourceA.Observation.ID, []string{"cmd:switch-cue"}); err != nil {
			t.Fatal(err)
		}
		ctxOn := memory.WithReadScope(ctxB, memory.ScopeCombined, "bot-b", "proj-b")

		searchCombined := func(s *memory.Service, ctx context.Context, query string) []memory.SearchResult {
			t.Helper()
			out, err := s.SearchOutcome(ctx, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-b", Query: query, Limit: 50})
			if err != nil {
				t.Fatalf("combined search: %v", err)
			}
			return out.Results
		}
		check := func(name string, s *memory.Service, wantGlobal bool) {
			t.Helper()
			res := searchCombined(s, ctxB, "switchtoken")
			if !hasObsID(res, personal.Observation.ID) || !hasObsID(res, projectB.Observation.ID) {
				t.Fatalf("%s combined lost personal/project: %+v", name, res)
			}
			if got := hasObsID(res, sourceA.Observation.ID); got != wantGlobal {
				t.Fatalf("%s combined global=%v want %v: %+v", name, got, wantGlobal, res)
			}
			glob, err := s.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "switchtoken", Limit: 50})
			if err != nil {
				t.Fatalf("%s global search: %v", name, err)
			}
			if got := hasObsID(glob.Results, sourceA.Observation.ID); got != wantGlobal {
				t.Fatalf("%s global search global=%v want %v: %+v", name, got, wantGlobal, glob.Results)
			}
			batch, err := s.GetMany(ctxB, memory.GetManyInput{
				IDs:     []string{projectB.Observation.ID, personal.Observation.ID, sourceA.Observation.ID},
				Project: "proj-b", Scope: memory.ScopeCombined, AgentID: "bot-b", IncludeRaw: false,
			})
			if err != nil {
				t.Fatalf("%s combined batch: %v", name, err)
			}
			if batch.Items[0].Status != memory.ReadOK || batch.Items[1].Status != memory.ReadOK {
				t.Fatalf("%s batch lost personal/project: %+v", name, batch.Items)
			}
			wantGlobalStatus := memory.ReadUnavailable
			if wantGlobal {
				wantGlobalStatus = memory.ReadOK
			}
			if batch.Items[2].Status != wantGlobalStatus {
				t.Fatalf("%s batch global=%s want %s", name, batch.Items[2].Status, wantGlobalStatus)
			}
			_, scopedGlobalErr := s.GetScoped(ctxB, sourceA.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopeCombined, Project: "proj-b", AgentID: "bot-b"})
			if wantGlobal && scopedGlobalErr != nil {
				t.Fatalf("%s combined scoped global missing: %v", name, scopedGlobalErr)
			}
			if !wantGlobal && scopedGlobalErr == nil {
				t.Fatalf("%s combined scoped global leaked after disable", name)
			}
			nb, err := s.Neighborhood(ctxB, memory.NeighborhoodInput{ID: sourceA.Observation.ID, Project: "proj-b", Scope: memory.ScopeCombined, AgentID: "bot-b"})
			if err != nil {
				t.Fatalf("%s neighborhood: %v", name, err)
			}
			if wantGlobal && (len(nb.Items) == 0 || nb.Items[0].Status != memory.ReadOK) {
				t.Fatalf("%s neighborhood global missing: %+v", name, nb)
			}
			if !wantGlobal && len(nb.Items) > 0 && nb.Items[0].Status == memory.ReadOK {
				t.Fatalf("%s neighborhood global leaked: %+v", name, nb)
			}
			if !wantGlobal {
				titles, err := db.Observations().(interface {
					ListTitleIndex(context.Context, string, string, int) ([]memory.Observation, error)
				}).ListTitleIndex(s.ReadContext(ctxOn), "bot-b", "proj-b", 100)
				if err != nil {
					t.Fatalf("%s title index: %v", name, err)
				}
				for _, o := range titles {
					if o.ID == sourceA.Observation.ID {
						t.Fatalf("%s title index global leaked: %+v", name, titles)
					}
				}
			}
		}

		check("enabled", svc, true)
		approvers := map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}}
		svcOff := memory.NewService(memory.Config{
			Store: db.Observations(), Embedder: dualEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
			Verification:      round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(false, approvers),
			ScopeCapabilities: memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
		})
		if caps := svcOff.Capabilities(); caps.GlobalPublication || !containsScope(caps.Scopes, "combined") || containsScope(caps.Scopes, "global") {
			t.Fatalf("disabled global capabilities wrong: %+v", caps)
		}
		check("disabled", svcOff, false)

		svcCleared := memory.NewService(memory.Config{
			Store: db.Observations(), Embedder: dualEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
			Verification:      round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, map[string][]string{}),
			ScopeCapabilities: memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
		})
		if caps := svcCleared.Capabilities(); caps.GlobalPublication || !containsScope(caps.Scopes, "combined") || containsScope(caps.Scopes, "global") {
			t.Fatalf("cleared-approvers capabilities wrong: %+v", caps)
		}
		check("approvers-cleared", svcCleared, false)

		// Re-enabling global publication re-projects the still-approved grant.
		check("re-enabled", svc, true)
		var status string
		if err := db.sql.QueryRowContext(ctx, `SELECT status FROM observation_global_grants WHERE id=?`, grant.ID).Scan(&status); err != nil || status != "approved" {
			t.Fatalf("grant history changed while disabled: status=%q err=%v", status, err)
		}

		// Cues follow the same projection gate and pre-return recheck.
		cues := memory.NewCueService(memory.CueConfig{Store: db.Cues()})
		ctxCombinedOff := svcOff.ReadContext(ctxOn)
		matchesOff, err := cues.Match(ctxCombinedOff, memory.CueMatchInput{AgentID: "bot-b", Project: "proj-b", Scope: memory.ScopeCombined, Command: "switch-cue", Now: time.Now().UTC()})
		if err != nil {
			t.Fatalf("disabled combined cues: %v", err)
		}
		if len(matchesOff) != 0 {
			t.Fatalf("disabled global cue leaked: %+v", matchesOff)
		}
		matchesOn, err := cues.Match(ctxOn, memory.CueMatchInput{AgentID: "bot-b", Project: "proj-b", Scope: memory.ScopeCombined, Command: "switch-cue", Now: time.Now().UTC()})
		if err != nil {
			t.Fatalf("enabled combined cues: %v", err)
		}
		if len(matchesOn) != 1 || matchesOn[0].Observation.ID != sourceA.Observation.ID {
			t.Fatalf("enabled global cue wrong: %+v", matchesOn)
		}
	})
}

func containsScope(scopes []string, want string) bool {
	for _, s := range scopes {
		if s == want {
			return true
		}
	}
	return false
}

type revokeAfterSearchStore struct {
	*obsStore
	svc      *memory.Service
	grantID  string
	targetID string
	once     sync.Once
	trigger  bool
}

func (s *revokeAfterSearchStore) Search(ctx context.Context, in memory.SearchInput) ([]memory.SearchResult, error) {
	res, err := s.obsStore.Search(ctx, in)
	if err == nil && len(res) > 0 {
		for _, r := range res {
			if r.Observation.ID == s.targetID {
				s.trigger = true
				s.once.Do(func() {
					_, _, _ = s.svc.RevokeGlobalPublication(access.WithFixedScope(context.Background(), "bot-a", "proj-a"), memory.GlobalApprovalInput{GrantID: s.grantID, Basis: "concurrent revoke", EventKey: "revoke-during-search"})
				})
				break
			}
		}
	}
	return res, err
}

type revokeAfterReadScopedStore struct {
	*obsStore
	svc      *memory.Service
	grantID  string
	targetID string
	once     sync.Once
	trigger  bool
}

func (s *revokeAfterReadScopedStore) ReadScoped(ctx context.Context, in memory.ScopedReadInput) ([]memory.Observation, error) {
	rows, err := s.obsStore.ReadScoped(ctx, in)
	if err == nil {
		for _, o := range rows {
			if o.ID == s.targetID {
				s.trigger = true
				s.once.Do(func() {
					_, _, _ = s.svc.RevokeGlobalPublication(access.WithFixedScope(context.Background(), "bot-a", "proj-a"), memory.GlobalApprovalInput{GrantID: s.grantID, Basis: "concurrent revoke", EventKey: "revoke-during-batch"})
				})
				break
			}
		}
	}
	return rows, err
}

func TestPreReturnConcurrentRevocationRecheckSearchBatchAndCues(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := scopeService(db)
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxB := access.WithFixedScope(ctx, "bot-b", "proj-b")
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
		newSource := func(t *testing.T, suffix string) *memory.Observation {
			t.Helper()
			src, err := svc.Save(ctxA, memory.SaveInput{
				Scope: memory.ScopeProject, Project: "proj-a", Title: "race global source " + suffix,
				Content: "racetoken global source " + suffix, Type: memory.TypeDecision,
				SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
				ObservationID: src.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
				Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-race-" + suffix, ExpectedRevision: 0,
			}); err != nil {
				t.Fatal(err)
			}
			return src.Observation
		}
		newGrant := func(t *testing.T, src *memory.Observation, suffix string) *memory.GlobalGrant {
			t.Helper()
			g, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
				ObservationID: src.ID, Project: "proj-a", AudienceSubject: "bot-b",
				ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "apply-race-" + suffix,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: g.ID, Basis: "approve", EventKey: "approve-race-" + suffix}); err != nil {
				t.Fatal(err)
			}
			return g
		}
		baseStore := db.Observations().(*obsStore)

		// Search: grant is revoked after the SQL query but before the final
		// pre-return visibility recheck; the revoked row must not return.
		src1 := newSource(t, "search")
		g1 := newGrant(t, src1, "search")
		wrappedSearch := &revokeAfterSearchStore{obsStore: baseStore, grantID: g1.ID, targetID: src1.ID}
		svcSearch := memory.NewService(memory.Config{
			Store: wrappedSearch, Verification: round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}}),
		})
		wrappedSearch.svc = svcSearch
		out, err := svcSearch.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "racetoken", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if !wrappedSearch.trigger {
			t.Fatal("search revocation hook did not fire")
		}
		if hasObsID(out.Results, src1.ID) {
			t.Fatalf("concurrently revoked grant leaked through search recheck: %+v", out.Results)
		}

		// Batch read: revoke after ReadScoped but before the pre-return recheck.
		src2 := newSource(t, "batch")
		g2 := newGrant(t, src2, "batch")
		wrappedBatch := &revokeAfterReadScopedStore{obsStore: baseStore, grantID: g2.ID, targetID: src2.ID}
		svcBatch := memory.NewService(memory.Config{
			Store: wrappedBatch, Verification: round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}}),
		})
		wrappedBatch.svc = svcBatch
		batch, err := svcBatch.GetMany(ctxB, memory.GetManyInput{
			IDs: []string{src2.ID}, Project: "proj-b", Scope: memory.ScopeGlobal, AgentID: "bot-b",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !wrappedBatch.trigger {
			t.Fatal("batch revocation hook did not fire")
		}
		if len(batch.Items) != 1 || batch.Items[0].Status == memory.ReadOK {
			t.Fatalf("concurrently revoked grant leaked through batch recheck: %+v", batch.Items)
		}

		// Cues: revoke after ListLive but before Match's recheck.
		src3 := newSource(t, "cue")
		if err := memory.NewCueService(memory.CueConfig{Store: db.Cues()}).Add(ctxA, "bot-a", "proj-a", src3.ID, []string{"cmd:race-cue"}); err != nil {
			t.Fatal(err)
		}
		g3 := newGrant(t, src3, "cue")
		wrappedCue := &revokeAfterCueListStore{CueStore: db.Cues(), svc: svc, grantID: g3.ID, targetID: src3.ID}
		cues := memory.NewCueService(memory.CueConfig{Store: wrappedCue})
		ctxRace := memory.WithReadScope(ctxB, memory.ScopeCombined, "bot-b", "proj-b")
		matched, err := cues.Match(ctxRace, memory.CueMatchInput{AgentID: "bot-b", Project: "proj-b", Scope: memory.ScopeCombined, Command: "race-cue", Now: time.Now().UTC()})
		if err != nil {
			t.Fatal(err)
		}
		if !wrappedCue.trigger {
			t.Fatal("cue revocation hook did not fire")
		}
		if len(matched) != 0 {
			t.Fatalf("concurrently revoked grant leaked through cue recheck: %+v", matched)
		}
	})
}

type revokeAfterCueListStore struct {
	*CueStore
	svc      *memory.Service
	grantID  string
	targetID string
	once     sync.Once
	trigger  bool
}

func (s *revokeAfterCueListStore) ListLive(ctx context.Context, agentID, project string, now time.Time) ([]memory.CueCandidate, error) {
	list, err := s.CueStore.ListLive(ctx, agentID, project, now)
	if err == nil {
		for _, c := range list {
			if c.Observation.ID == s.targetID {
				s.trigger = true
				s.once.Do(func() {
					_, _, _ = s.svc.RevokeGlobalPublication(access.WithFixedScope(context.Background(), "bot-a", "proj-a"), memory.GlobalApprovalInput{GrantID: s.grantID, Basis: "concurrent revoke", EventKey: "revoke-during-cues"})
				})
				break
			}
		}
	}
	return list, err
}

func TestPersonalAndCombinedSearchRankBeforeLimitAndStablePaging(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := memory.NewService(memory.Config{
			Store: db.Observations(), Verification: round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}}),
		})
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")

		// Old exact-title row must not be evicted by more than 3*limit newer
		// weak matches when the query asks for limit=5 (storage fetch 15).
		exact, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "ZX-90417", Content: "exact identifier record",
			Type: memory.TypePreference,
		})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 18; i++ {
			if _, err := svc.Save(ctxAP, memory.SaveInput{
				Scope: memory.ScopePersonal, Title: fmt.Sprintf("weak mention %02d", i),
				Content: fmt.Sprintf("zx-90417 only weakly mentioned in body %02d", i), Type: memory.TypePreference,
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Also add more than 3*limit newer weak project rows for combined ranking.
		for i := 0; i < 16; i++ {
			if _, err := svc.Save(ctxA, memory.SaveInput{
				Scope: memory.ScopeProject, Project: "proj-a", Title: fmt.Sprintf("project weak mention %02d", i),
				Content: fmt.Sprintf("zx-90417 project weak body %02d", i), Type: memory.TypeDecision,
			}); err != nil {
				t.Fatal(err)
			}
		}
		out, err := svc.SearchOutcome(ctxAP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "ZX-90417", Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Results) != 5 || out.Results[0].Observation.ID != exact.Observation.ID {
			t.Fatalf("personal exact title evicted by weak matches: %+v", out.Results)
		}
		combined, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", Query: "ZX-90417", Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(combined.Results) != 5 || combined.Results[0].Observation.ID != exact.Observation.ID {
			t.Fatalf("combined exact personal title evicted by weak cross-domain matches: %+v", combined.Results)
		}
		// Stable pagination/prefixes: repeated calls and larger limits keep the
		// same deterministic order and top-k prefix.
		larger, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", Query: "ZX-90417", Limit: 8})
		if err != nil {
			t.Fatal(err)
		}
		again, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", Query: "ZX-90417", Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(combined.Results); i++ {
			if combined.Results[i].Observation.ID != again.Results[i].Observation.ID {
				t.Fatalf("search order unstable at %d: %v vs %v", i, combined.Results, again.Results)
			}
			if i < len(larger.Results) && combined.Results[i].Observation.ID != larger.Results[i].Observation.ID {
				t.Fatalf("search limit prefix changed at %d", i)
			}
		}
	})
}

func TestExplicitIncludeRawAndAsOfConsistentAcrossScreeningAndRecheck(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := scopeService(db)
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxShared := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-a", "proj-a"))
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")

		rawPersonal, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "rawtoken personal raw alpha", Content: "rawtoken personal raw body",
			Type: memory.TypePattern, SourceKind: memory.SourceTool, TrustTier: memory.TrustRaw, Importance: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		curatedPersonal, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "rawtoken personal curated", Content: "rawtoken personal curated body",
			Type: memory.TypePreference, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated, Importance: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		rawProject, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "rawtoken project raw own", Content: "rawtoken project raw own body",
			Type: memory.TypePattern, SourceKind: memory.SourceTool, TrustTier: memory.TrustRaw, Importance: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		otherRaw, err := svc.Save(access.WithFixedScope(ctx, "bot-b", "proj-a"), memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "rawtoken project raw other", Content: "rawtoken project raw other body",
			Type: memory.TypePattern, SourceKind: memory.SourceTool, TrustTier: memory.TrustRaw, Importance: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Global projection never exposes raw even when IncludeRaw is requested.
		curatedSource, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "rawtoken global source", Content: "rawtoken global source body",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: curatedSource.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-raw", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		grant, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: curatedSource.Observation.ID, Project: "proj-a", AudienceSubject: "bot-a",
			ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "apply-raw",
		})
		if err != nil {
			t.Fatal(err)
		}
		ctxReviewA := access.WithFixedScope(ctx, "reviewer", "proj-a")
		if _, _, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "approve", EventKey: "approve-raw"}); err != nil {
			_ = ctxReviewA
			t.Fatal(err)
		}

		// Personal: owner IncludeRaw=true returns raw; limit slot is not lost by
		// recheck dropping the raw hit. IncludeRaw=false excludes it.
		out, err := svc.SearchOutcome(ctxAP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "rawtoken personal", Limit: 1, IncludeRaw: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Results) != 1 || out.Results[0].Observation.ID != rawPersonal.Observation.ID {
			t.Fatalf("personal IncludeRaw top slot wrong: %+v", out.Results)
		}
		out, err = svc.SearchOutcome(ctxAP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "rawtoken personal", Limit: 1, IncludeRaw: false})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Results) != 1 || out.Results[0].Observation.ID != curatedPersonal.Observation.ID {
			t.Fatalf("personal raw exclusion wrong: %+v", out.Results)
		}
		batch, err := svc.GetMany(ctxAP, memory.GetManyInput{
			IDs:     []string{rawPersonal.Observation.ID, curatedPersonal.Observation.ID},
			Project: "", Scope: memory.ScopePersonal, AgentID: "bot-a", IncludeRaw: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if batch.Items[0].Status != memory.ReadOK || batch.Items[1].Status != memory.ReadOK {
			t.Fatalf("personal batch IncludeRaw owner wrong: %+v", batch.Items)
		}

		// Shared project reads with IncludeRaw still hide other agents' raw rows;
		// global scope with IncludeRaw never returns raw rows.
		projOut, err := svc.SearchOutcome(ctxShared, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", AgentID: "bot-a", Query: "rawtoken project", Limit: 20, IncludeRaw: true})
		if err != nil {
			t.Fatal(err)
		}
		if !hasObsID(projOut.Results, rawProject.Observation.ID) {
			t.Fatalf("own raw project row missing with IncludeRaw: %+v", projOut.Results)
		}
		if hasObsID(projOut.Results, otherRaw.Observation.ID) {
			t.Fatalf("other author's raw project row leaked with IncludeRaw: %+v", projOut.Results)
		}
		globOut, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-a", Query: "rawtoken", Limit: 20, IncludeRaw: true})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(globOut.Results, rawProject.Observation.ID) || hasObsID(globOut.Results, otherRaw.Observation.ID) {
			t.Fatalf("global scope leaked raw with IncludeRaw: %+v", globOut.Results)
		}
		if !hasObsID(globOut.Results, curatedSource.Observation.ID) {
			t.Fatalf("global curated source missing: %+v", globOut.Results)
		}
		// Batch with IncludeRaw on project scope hides other raw rows as well.
		projBatch, err := svc.GetMany(ctxShared, memory.GetManyInput{
			IDs: []string{rawProject.Observation.ID, otherRaw.Observation.ID}, Project: "proj-a",
			Scope: memory.ScopeProject, AgentID: "bot-a", IncludeRaw: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if projBatch.Items[0].Status != memory.ReadOK || projBatch.Items[1].Status == memory.ReadOK {
			t.Fatalf("project batch raw visibility wrong: %+v", projBatch.Items)
		}

		// Historical AsOf: a row valid at as_of but expired now must survive the
		// pre-return recheck when IncludeStale=false (both initial and recheck use
		// the same as_of instant).
		now := time.Now().UTC()
		validFrom := now.Add(-3 * time.Hour)
		validUntil := now.Add(-time.Hour)
		asOf := now.Add(-2 * time.Hour)
		hist, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "asof token history", Content: "asof token history body",
			Type: memory.TypeDecision, ValidFrom: &validFrom, ValidUntil: &validUntil,
		})
		if err != nil {
			t.Fatal(err)
		}
		searchHist, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "asof token", AsOf: asOf, Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if !hasObsID(searchHist.Results, hist.Observation.ID) {
			t.Fatalf("as_of search lost historical row at recheck: %+v", searchHist.Results)
		}
		batchHist, err := svc.GetMany(ctxA, memory.GetManyInput{
			IDs: []string{hist.Observation.ID}, Project: "proj-a", Scope: memory.ScopeProject, AgentID: "bot-a", AsOf: asOf,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(batchHist.Items) != 1 || batchHist.Items[0].Status != memory.ReadOK {
			t.Fatalf("as_of batch lost historical row at recheck: %+v", batchHist.Items)
		}
	})
}
