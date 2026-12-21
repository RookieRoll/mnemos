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

func round4Service(db *DB, enabled bool, approvers map[string][]string) *memory.Service {
	return memory.NewService(memory.Config{
		Store: db.Observations(), Embedder: dualEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
		Verification:      round3VerificationConfig(),
		GlobalPublication: round3PublicationConfig(enabled, approvers),
		ScopeCapabilities: memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
	})
}

func TestCombinedSharedProjectVisibilityIndependentOfGlobalSwitch(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		approvers := map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}}
		svcOn := round4Service(db, true, approvers)
		svcOff := round4Service(db, false, approvers)
		svcCleared := round4Service(db, true, map[string][]string{})

		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxB := access.WithFixedScope(ctx, "bot-b", "proj-a")
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-b")
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
		ctxAProjB := access.WithFixedScope(ctx, "bot-a", "proj-b")
		ctxReviewB := access.WithFixedScope(ctx, "reviewer", "proj-b")
		ctxOther := access.WithFixedScope(ctx, "bot-c", "proj-a")
		ctxRead := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj-a"))
		ctxScope := memory.WithReadScope(ctxRead, memory.ScopeCombined, "bot-b", "proj-a")

		personal, err := svcOn.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "cmbtoken personal", Content: "cmbtoken personal body", Type: memory.TypePreference,
		})
		if err != nil {
			t.Fatal(err)
		}
		own, err := svcOn.Save(ctxB, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "cmbtoken own", Content: "cmbtoken own body",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		sharedSame, err := svcOn.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "cmbtoken shared same project", Content: "cmbtoken shared same project body",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svcOn.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: sharedSame.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-shared-same", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		// Same-project row verified then rejected: never shared.
		sharedRejected, err := svcOn.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "cmbtoken shared rejected", Content: "cmbtoken shared rejected body",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svcOn.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: sharedRejected.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationReject, Reason: "rejected", EventKey: "verify-shared-rejected", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		// New-source default (omitted provenance) is author-private, not shared.
		sharedDefault, err := svcOn.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "cmbtoken shared default", Content: "cmbtoken shared default body",
			Type: memory.TypeDecision,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Other project's approved row must never leak into proj-a combined.
		otherProject, err := svcOn.Save(ctxAProjB, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-b", Title: "cmbtoken other project", Content: "cmbtoken other project body",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svcOn.VerifyObservation(ctxReviewB, memory.VerifyInput{
			ObservationID: otherProject.Observation.ID, Project: "proj-b", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-other-project", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		globalSource, err := svcOn.Save(ctxAProjB, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-b", Title: "cmbtoken global source", Content: "cmbtoken global source body",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svcOn.VerifyObservation(ctxReviewB, memory.VerifyInput{
			ObservationID: globalSource.Observation.ID, Project: "proj-b", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-global-source", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		grant, _, err := svcOn.ApplyGlobalPublication(ctxAProjB, memory.GlobalPublicationInput{
			ObservationID: globalSource.Observation.ID, Project: "proj-b", AudienceSubject: "bot-b",
			ApplicableProject: "proj-a", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "apply-global-source", Reason: "combined shared",
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := svcOn.ApproveGlobalPublication(ctxReviewB, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "independent", EventKey: "approve-global-source"}); err != nil {
			t.Fatal(err)
		}
		if err := memory.NewCueService(memory.CueConfig{Store: db.Cues()}).Add(ctxA, "bot-a", "proj-a", sharedSame.Observation.ID, []string{"cmd:cmbtoken-shared"}); err != nil {
			t.Fatal(err)
		}
		if err := memory.NewCueService(memory.CueConfig{Store: db.Cues()}).Add(ctxAProjB, "bot-a", "proj-b", globalSource.Observation.ID, []string{"cmd:cmbtoken-global"}); err != nil {
			t.Fatal(err)
		}

		ids := []string{personal.Observation.ID, own.Observation.ID, sharedSame.Observation.ID, sharedRejected.Observation.ID, sharedDefault.Observation.ID, otherProject.Observation.ID, globalSource.Observation.ID}
		check := func(name string, svc *memory.Service, wantGlobal bool) {
			t.Helper()
			out, err := svc.SearchOutcome(ctxRead, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", AgentID: "bot-b", Query: "cmbtoken", Limit: 50})
			if err != nil {
				t.Fatalf("%s combined search: %v", name, err)
			}
			for _, id := range []string{personal.Observation.ID, own.Observation.ID, sharedSame.Observation.ID} {
				if !hasObsID(out.Results, id) {
					t.Fatalf("%s combined lost required row %s: %+v", name, id, out.Results)
				}
			}
			for _, id := range []string{sharedRejected.Observation.ID, sharedDefault.Observation.ID, otherProject.Observation.ID} {
				if hasObsID(out.Results, id) {
					t.Fatalf("%s combined leaked forbidden row %s: %+v", name, id, out.Results)
				}
			}
			if got := hasObsID(out.Results, globalSource.Observation.ID); got != wantGlobal {
				t.Fatalf("%s combined global=%v want %v", name, got, wantGlobal)
			}

			batch, err := svc.GetMany(ctxRead, memory.GetManyInput{
				IDs: ids, Project: "proj-a", Scope: memory.ScopeCombined, AgentID: "bot-b",
			})
			if err != nil {
				t.Fatalf("%s combined batch: %v", name, err)
			}
			status := map[string]memory.ReadStatus{}
			for _, item := range batch.Items {
				status[item.ID] = item.Status
			}
			for _, id := range []string{personal.Observation.ID, own.Observation.ID, sharedSame.Observation.ID} {
				if status[id] != memory.ReadOK {
					t.Fatalf("%s batch required row %s status=%s", name, id, status[id])
				}
			}
			for _, id := range []string{sharedRejected.Observation.ID, sharedDefault.Observation.ID, otherProject.Observation.ID} {
				if status[id] == memory.ReadOK {
					t.Fatalf("%s batch leaked forbidden row %s", name, id)
				}
			}
			wantGlobalStatus := memory.ReadUnavailable
			if wantGlobal {
				wantGlobalStatus = memory.ReadOK
			}
			if status[globalSource.Observation.ID] != wantGlobalStatus {
				t.Fatalf("%s batch global status=%s want %s", name, status[globalSource.Observation.ID], wantGlobalStatus)
			}

			nb, err := svc.Neighborhood(ctxRead, memory.NeighborhoodInput{
				ID: sharedSame.Observation.ID, Project: "proj-a", Scope: memory.ScopeCombined, AgentID: "bot-b",
			})
			if err != nil {
				t.Fatalf("%s shared neighborhood: %v", name, err)
			}
			if len(nb.Items) == 0 || nb.Items[0].Status != memory.ReadOK {
				t.Fatalf("%s shared neighborhood unavailable: %+v", name, nb)
			}
			gnb, err := svc.Neighborhood(ctxRead, memory.NeighborhoodInput{
				ID: globalSource.Observation.ID, Project: "proj-a", Scope: memory.ScopeCombined, AgentID: "bot-b",
			})
			if err != nil {
				t.Fatalf("%s global neighborhood: %v", name, err)
			}
			gotGlobalOK := len(gnb.Items) > 0 && gnb.Items[0].Status == memory.ReadOK
			if gotGlobalOK != wantGlobal {
				t.Fatalf("%s neighborhood global=%v want %v: %+v", name, gotGlobalOK, wantGlobal, gnb)
			}

			sharedRead, err := svc.GetScoped(ctxRead, sharedSame.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopeCombined, Project: "proj-a", AgentID: "bot-b"})
			if err != nil || sharedRead == nil {
				t.Fatalf("%s GetScoped shared failed: %v", name, err)
			}
			if _, err := svc.GetScoped(ctxRead, globalSource.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopeCombined, Project: "proj-a", AgentID: "bot-b"}); (err == nil) != wantGlobal {
				t.Fatalf("%s GetScoped global err=%v wantGlobal=%v", name, err, wantGlobal)
			}

			reader, ok := db.Observations().(interface {
				ListTitleIndex(context.Context, string, string, int) ([]memory.Observation, error)
			})
			if !ok {
				t.Fatal("title index unavailable")
			}
			titles, err := reader.ListTitleIndex(svc.ReadContext(ctxScope), "bot-b", "proj-a", 100)
			if err != nil {
				t.Fatalf("%s title index: %v", name, err)
			}
			titleIDs := map[string]bool{}
			for _, o := range titles {
				titleIDs[o.ID] = true
			}
			if !titleIDs[sharedSame.Observation.ID] || !titleIDs[personal.Observation.ID] {
				t.Fatalf("%s title index lost shared/personal: %+v", name, titleIDs)
			}
			for _, id := range []string{sharedRejected.Observation.ID, sharedDefault.Observation.ID, otherProject.Observation.ID} {
				if titleIDs[id] {
					t.Fatalf("%s title index leaked forbidden row %s", name, id)
				}
			}
			if titleIDs[globalSource.Observation.ID] != wantGlobal {
				t.Fatalf("%s title index global=%v want %v", name, titleIDs[globalSource.Observation.ID], wantGlobal)
			}

			cues := memory.NewCueService(memory.CueConfig{Store: db.Cues()})
			sharedMatches, err := cues.Match(svc.ReadContext(ctxScope), memory.CueMatchInput{
				AgentID: "bot-b", Project: "proj-a", Scope: memory.ScopeCombined, Command: "cmbtoken-shared", Now: time.Now().UTC(),
			})
			if err != nil {
				t.Fatalf("%s shared cues: %v", name, err)
			}
			if len(sharedMatches) != 1 || sharedMatches[0].Observation.ID != sharedSame.Observation.ID {
				t.Fatalf("%s shared cue wrong: %+v", name, sharedMatches)
			}
			globalMatches, err := cues.Match(svc.ReadContext(ctxScope), memory.CueMatchInput{
				AgentID: "bot-b", Project: "proj-a", Scope: memory.ScopeCombined, Command: "cmbtoken-global", Now: time.Now().UTC(),
			})
			if err != nil {
				t.Fatalf("%s global cues: %v", name, err)
			}
			if (len(globalMatches) == 1) != wantGlobal {
				t.Fatalf("%s global cue match=%v wantGlobal=%v: %+v", name, len(globalMatches) == 1, wantGlobal, globalMatches)
			}
		}

		check("enabled", svcOn, true)
		check("disabled", svcOff, false)
		check("approvers-cleared", svcCleared, false)
		check("re-enabled", svcOn, true)

		// Unauthorized/other project read never sees shared or global rows.
		other, err := svcOn.SearchOutcome(ctxOther, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", AgentID: "bot-c", Query: "cmbtoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range other.Results {
			if r.Observation.ID == sharedSame.Observation.ID || r.Observation.ID == globalSource.Observation.ID {
				t.Fatalf("unauthorized subject saw shared/global row: %+v", r.Observation)
			}
		}

		// Concurrent verification revocation after initial screening but before
		// the pre-return recheck removes the shared row from search and batch.
		revokeSearch := &round4RevokeSharedSearchStore{obsStore: db.Observations().(*obsStore), svc: svcOn, targetID: sharedSame.Observation.ID}
		svcRace := memory.NewService(memory.Config{
			Store: revokeSearch, Verification: round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, approvers),
		})
		revokeSearch.svc = svcRace
		raceOut, err := svcRace.SearchOutcome(ctxRead, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", AgentID: "bot-b", Query: "cmbtoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if !revokeSearch.trigger {
			t.Fatal("shared verification revocation hook did not fire")
		}
		if hasObsID(raceOut.Results, sharedSame.Observation.ID) {
			t.Fatalf("concurrently revoked shared row leaked through search recheck: %+v", raceOut.Results)
		}
		// Revoke it back to approved so the batch race can observe a fresh revocation.
		if _, err := svcRace.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: sharedSame.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "re-approved", EventKey: "verify-shared-reapprove", ExpectedRevision: 2,
		}); err != nil {
			t.Fatal(err)
		}
		revokeBatch := &round4RevokeSharedBatchStore{obsStore: db.Observations().(*obsStore), svc: svcRace, targetID: sharedSame.Observation.ID}
		svcRaceBatch := memory.NewService(memory.Config{
			Store: revokeBatch, Verification: round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, approvers),
		})
		revokeBatch.svc = svcRaceBatch
		batch, err := svcRaceBatch.GetMany(ctxRead, memory.GetManyInput{
			IDs: []string{sharedSame.Observation.ID}, Project: "proj-a", Scope: memory.ScopeCombined, AgentID: "bot-b",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !revokeBatch.trigger {
			t.Fatal("shared batch revocation hook did not fire")
		}
		if len(batch.Items) != 1 || batch.Items[0].Status == memory.ReadOK {
			t.Fatalf("concurrently revoked shared row leaked through batch recheck: %+v", batch.Items)
		}
	})
}

type round4RevokeSharedSearchStore struct {
	*obsStore
	svc      *memory.Service
	targetID string
	once     sync.Once
	trigger  bool
}

func (s *round4RevokeSharedSearchStore) Search(ctx context.Context, in memory.SearchInput) ([]memory.SearchResult, error) {
	res, err := s.obsStore.Search(ctx, in)
	if err == nil {
		for _, r := range res {
			if r.Observation.ID == s.targetID {
				s.trigger = true
				s.once.Do(func() {
					_, _ = s.svc.VerifyObservation(access.WithFixedScope(context.Background(), "reviewer", "proj-a"), memory.VerifyInput{
						ObservationID: s.targetID, Project: "proj-a", ReviewerID: "reviewer",
						Decision: memory.VerificationRevoke, Reason: "concurrent revoke", EventKey: "verify-shared-revoke-race1", ExpectedRevision: 1,
					})
				})
				break
			}
		}
	}
	return res, err
}

type round4RevokeSharedBatchStore struct {
	*obsStore
	svc      *memory.Service
	targetID string
	once     sync.Once
	trigger  bool
}

func (s *round4RevokeSharedBatchStore) ReadScoped(ctx context.Context, in memory.ScopedReadInput) ([]memory.Observation, error) {
	rows, err := s.obsStore.ReadScoped(ctx, in)
	if err == nil {
		for _, o := range rows {
			if o.ID == s.targetID {
				s.trigger = true
				s.once.Do(func() {
					_, _ = s.svc.VerifyObservation(access.WithFixedScope(context.Background(), "reviewer", "proj-a"), memory.VerifyInput{
						ObservationID: s.targetID, Project: "proj-a", ReviewerID: "reviewer",
						Decision: memory.VerificationRevoke, Reason: "concurrent revoke", EventKey: "verify-shared-revoke-race2", ExpectedRevision: 3,
					})
				})
				break
			}
		}
	}
	return rows, err
}

func TestCombinedRanksProjectAndPersonalCandidatesBeforeLimit(t *testing.T) {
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

		personalExact, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "ZX-90417", Content: "personal exact identifier record", Type: memory.TypePreference,
		})
		if err != nil {
			t.Fatal(err)
		}
		projectExact, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "ZX-90417", Content: "project exact identifier record",
			Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		// More than 3*limit newer weak candidates in BOTH domains, with the
		// term repeated many times so legacy BM25/ts_rank domain ordering would
		// rank them above the older exact-title record and truncate it first.
		weak := fmt.Sprintf("weak %s mention", "zx-90417 ")
		for i := 0; i < 18; i++ {
			if _, err := svc.Save(ctxAP, memory.SaveInput{
				Scope: memory.ScopePersonal, Title: fmt.Sprintf("personal weak %02d", i),
				Content: fmt.Sprintf("personal weak %02d %s", i, weak), Type: memory.TypePreference,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Save(ctxA, memory.SaveInput{
				Scope: memory.ScopeProject, Project: "proj-a", Title: fmt.Sprintf("project weak %02d", i),
				Content: fmt.Sprintf("project weak %02d %s", i, weak), Type: memory.TypeDecision,
			}); err != nil {
				t.Fatal(err)
			}
		}
		token := "zx-90417"
		repeated := token
		for i := 0; i < 12; i++ {
			repeated += " " + token
		}
		for i := 0; i < 18; i++ {
			if _, err := svc.Save(ctxAP, memory.SaveInput{
				Scope: memory.ScopePersonal, Title: fmt.Sprintf("personal repeat %02d", i),
				Content: fmt.Sprintf("personal repeat %02d %s", i, repeated), Type: memory.TypePreference,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.Save(ctxA, memory.SaveInput{
				Scope: memory.ScopeProject, Project: "proj-a", Title: fmt.Sprintf("project repeat %02d", i),
				Content: fmt.Sprintf("project repeat %02d %s", i, repeated), Type: memory.TypeDecision,
			}); err != nil {
				t.Fatal(err)
			}
		}
		out, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", Query: "ZX-90417", Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if len(out.Results) != 5 || !hasObsID(out.Results, personalExact.Observation.ID) || !hasObsID(out.Results, projectExact.Observation.ID) {
			t.Fatalf("combined exact-title candidates truncated before unified rank: %+v", out.Results)
		}
		again, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", Query: "ZX-90417", Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		larger, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-a", Query: "ZX-90417", Limit: 8})
		if err != nil {
			t.Fatal(err)
		}
		for i := range out.Results {
			if out.Results[i].Observation.ID != again.Results[i].Observation.ID {
				t.Fatalf("combined order unstable at %d: %v vs %v", i, out.Results[i].Observation.ID, again.Results[i].Observation.ID)
			}
			if i < len(larger.Results) && out.Results[i].Observation.ID != larger.Results[i].Observation.ID {
				t.Fatalf("combined limit prefix changed at %d", i)
			}
		}
	})
}

func TestAsOfHistoricalValidityVersusCurrentAuthorizationDual(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		base := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
		now := base
		svc := memory.NewService(memory.Config{
			Store: db.Observations(), Embedder: dualEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
			Clock:             func() time.Time { return now },
			Verification:      round3VerificationConfig(),
			GlobalPublication: round3PublicationConfig(true, map[string][]string{"proj-a": {"reviewer"}, "proj-b": {"reviewer"}}),
			ScopeCapabilities: memory.ScopeCapabilities{Combined: true, GlobalPublication: true},
		})
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxB := access.WithFixedScope(ctx, "bot-b", "proj-a")
		ctxAProjB := access.WithFixedScope(ctx, "bot-a", "proj-b")
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
		ctxReviewB := access.WithFixedScope(ctx, "reviewer", "proj-b")
		ctxOther := access.WithFixedScope(ctx, "bot-c", "proj-a")

		validFrom := base.Add(-3 * time.Hour)
		validUntil := base.Add(time.Hour)
		histExpired, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "histtoken expired after asof",
			Content: "histtoken expired after asof body", Type: memory.TypeDecision,
			ValidFrom: &validFrom, ValidUntil: &validUntil,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Future record at asOf is hidden.
		futureFrom := base.Add(time.Hour)
		histFuture, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "histtoken future", Content: "histtoken future body",
			Type: memory.TypeDecision, ValidFrom: &futureFrom,
		})
		if err != nil {
			t.Fatal(err)
		}
		histInvalidated, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "histtoken invalidated after asof",
			Content: "histtoken invalidated after asof body", Type: memory.TypeDecision,
		})
		if err != nil {
			t.Fatal(err)
		}
		// Advance current clock then invalidate/expire: historical asOf remains valid.
		now = base.Add(2 * time.Hour)
		if err := svc.Invalidate(ctxA, histInvalidated.Observation.ID); err != nil {
			t.Fatal(err)
		}
		// Expired own record is visible at historical asOf, hidden live.
		liveOut, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "histtoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(liveOut.Results, histExpired.Observation.ID) || hasObsID(liveOut.Results, histInvalidated.Observation.ID) {
			t.Fatalf("live search resurrected expired/invalidated own rows: %+v", liveOut.Results)
		}
		asOfOut, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "histtoken", AsOf: base, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if !hasObsID(asOfOut.Results, histExpired.Observation.ID) || !hasObsID(asOfOut.Results, histInvalidated.Observation.ID) {
			t.Fatalf("as_of lost own rows valid at historical instant: %+v", asOfOut.Results)
		}
		if hasObsID(asOfOut.Results, histFuture.Observation.ID) {
			t.Fatalf("as_of returned a future row: %+v", asOfOut.Results)
		}
		// Exact validity boundary: valid_until uses strict >.
		boundaryOut, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "histtoken", AsOf: validUntil, Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(boundaryOut.Results, histExpired.Observation.ID) {
			t.Fatalf("as_of at valid_until boundary returned expired row: %+v", boundaryOut.Results)
		}
		batchHist, err := svc.GetMany(ctxA, memory.GetManyInput{
			IDs:     []string{histExpired.Observation.ID, histInvalidated.Observation.ID, histFuture.Observation.ID},
			Project: "proj-a", Scope: memory.ScopeProject, AgentID: "bot-a", AsOf: base,
		})
		if err != nil {
			t.Fatal(err)
		}
		if batchHist.Items[0].Status != memory.ReadOK || batchHist.Items[1].Status != memory.ReadOK || batchHist.Items[2].Status == memory.ReadOK {
			t.Fatalf("as_of batch boundary wrong: %+v", batchHist.Items)
		}
		nbHist, err := svc.Neighborhood(ctxA, memory.NeighborhoodInput{
			ID: histExpired.Observation.ID, Project: "proj-a", Scope: memory.ScopeProject, AgentID: "bot-a", AsOf: base,
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(nbHist.Items) == 0 || nbHist.Items[0].Status != memory.ReadOK {
			t.Fatalf("as_of neighborhood lost historical anchor: %+v", nbHist.Items)
		}

		// Current grant/verification revocation and expiry must never be
		// resurrected by AsOf or IncludeStale.
		visibleGlobal := func(s *memory.Service, subjectCtx context.Context, asOf time.Time, stale bool, targetID string) bool {
			t.Helper()
			subject, project, ok := access.FixedScopeFromContext(subjectCtx)
			if !ok {
				t.Fatal("authz search context lacks fixed subject")
			}
			out, err := s.SearchOutcome(subjectCtx, memory.SearchInput{
				Scope: memory.ScopeCombined, Project: project, AgentID: subject, Query: "authtoken", AsOf: asOf, IncludeStale: stale, Limit: 50,
			})
			if err != nil {
				t.Fatalf("combined authz search: %v", err)
			}
			return hasObsID(out.Results, targetID)
		}
		now = base
		createAuthz := func(project, suffix string) *memory.Observation {
			t.Helper()
			ctxSrc := ctxAProjB
			ctxRev := ctxReviewB
			if project == "proj-a" {
				ctxSrc = ctxA
				ctxRev = ctxReview
			}
			src, err := svc.Save(ctxSrc, memory.SaveInput{
				Scope: memory.ScopeProject, Project: project, Title: "authtoken source " + suffix,
				Content: "authtoken source body " + suffix, Type: memory.TypeDecision,
				SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.VerifyObservation(ctxRev, memory.VerifyInput{
				ObservationID: src.Observation.ID, Project: project, ReviewerID: "reviewer",
				Decision: memory.VerificationApprove, Reason: "checked", EventKey: "verify-authtoken-" + suffix, ExpectedRevision: 0,
			}); err != nil {
				t.Fatal(err)
			}
			return src.Observation
		}
		applyApprove := func(src *memory.Observation, project, suffix string, validUntil time.Time) *memory.GlobalGrant {
			t.Helper()
			ctxSrc := ctxAProjB
			ctxRev := ctxReviewB
			if project == "proj-a" {
				ctxSrc = ctxA
				ctxRev = ctxReview
			}
			g, _, err := svc.ApplyGlobalPublication(ctxSrc, memory.GlobalPublicationInput{
				ObservationID: src.ID, Project: project, AudienceSubject: "bot-b",
				ApplicableProject: "proj-a", ValidUntil: validUntil, EventKey: "apply-authtoken-" + suffix, Reason: "authz boundary",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err := svc.ApproveGlobalPublication(ctxRev, memory.GlobalApprovalInput{GrantID: g.ID, Basis: "independent", EventKey: "approve-authtoken-" + suffix}); err != nil {
				t.Fatal(err)
			}
			return g
		}

		// 1. Grant expires after asOf: visible at base while live, then hidden
		// both at historical asOf and with IncludeStale after expiry.
		expSrc := createAuthz("proj-a", "grant-expiry")
		expGrant := applyApprove(expSrc, "proj-a", "grant-expiry", base.Add(time.Hour))
		if !visibleGlobal(svc, ctxB, base, false, expSrc.ID) {
			t.Fatal("live grant source missing at base")
		}
		now = base.Add(2 * time.Hour)
		for _, stale := range []bool{false, true} {
			if visibleGlobal(svc, ctxB, base, stale, expSrc.ID) {
				t.Fatalf("currently expired grant resurrected asOf=%v stale=%v", base, stale)
			}
		}
		_ = expGrant

		// 2. Grant revoked after asOf: not resurrected.
		revSrc := createAuthz("proj-a", "grant-revoke")
		revGrant := applyApprove(revSrc, "proj-a", "grant-revoke", base.Add(5*time.Hour))
		now = base
		if _, _, err := svc.RevokeGlobalPublication(ctxA, memory.GlobalApprovalInput{
			GrantID: revGrant.ID, Basis: "revoked", EventKey: "revoke-authtoken-grant",
		}); err != nil {
			t.Fatal(err)
		}
		now = base.Add(2 * time.Hour)
		for _, stale := range []bool{false, true} {
			if visibleGlobal(svc, ctxB, base, stale, revSrc.ID) {
				t.Fatalf("revoked grant resurrected asOf=%v stale=%v", base, stale)
			}
		}

		// 3. Verification revoked after asOf: not resurrected even though the
		// grant row itself is still approved and valid.
		verifySrc := createAuthz("proj-a", "verification-revoke")
		applyApprove(verifySrc, "proj-a", "verification-revoke", base.Add(5*time.Hour))
		now = base
		if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: verifySrc.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationRevoke, Reason: "revoked", EventKey: "verify-authtoken-revoke", ExpectedRevision: 1,
		}); err != nil {
			t.Fatal(err)
		}
		now = base.Add(2 * time.Hour)
		for _, stale := range []bool{false, true} {
			if visibleGlobal(svc, ctxB, base, stale, verifySrc.ID) {
				t.Fatalf("revoked verification resurrected asOf=%v stale=%v", base, stale)
			}
		}

		// 4. Unauthorized/other-project subject never sees authorized rows.
		for _, stale := range []bool{false, true} {
			if visibleGlobal(svc, ctxOther, base, stale, expSrc.ID) || visibleGlobal(svc, ctxOther, base, stale, revSrc.ID) || visibleGlobal(svc, ctxOther, base, stale, verifySrc.ID) {
				t.Fatalf("unauthorized subject saw global grant stale=%v", stale)
			}
		}
	})
}
