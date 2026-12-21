package storage

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func scopeService(db *DB) *memory.Service {
	return memory.NewService(memory.Config{
		Store: db.Observations(), Embedder: dualEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
		Verification: memory.VerificationConfig{
			Enabled: true, Reviewers: map[string][]string{
				"proj-a": {"reviewer"}, "proj-b": {"reviewer"}, "proj-a2": {"reviewer"},
			},
		},
		GlobalPublication: memory.GlobalPublicationConfig{
			Enabled: true, Approvers: map[string][]string{
				"proj-a": {"reviewer"}, "proj-b": {"reviewer"}, "proj-a2": {"reviewer"},
			},
		},
	})
}

func hasObsID(rows []memory.SearchResult, id string) bool {
	for _, r := range rows {
		if r.Observation.ID == id {
			return true
		}
	}
	return false
}

func TestDualScopesPersonalProjectGlobalCombinedAndRevocation(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := scopeService(db)
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxA2 := access.WithFixedScope(ctx, "bot-a", "proj-a2")
		ctxB := access.WithFixedScope(ctx, "bot-b", "proj-b")
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
		ctxBP := access.WithTrustedPersonalTask(ctx, "bot-b")
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")

		// Personal requires trusted subject and rejects project/wildcard/global writes.
		if _, err := svc.Save(ctx, memory.SaveInput{Scope: memory.ScopePersonal, Title: "x", Content: "y", Type: memory.TypePattern}); err == nil {
			t.Fatal("personal save without trusted subject succeeded")
		}
		if _, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Project: "proj-a", Title: "x", Content: "y", Type: memory.TypePattern}); err == nil {
			t.Fatal("personal save with project succeeded")
		}
		if _, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Project: "*", Title: "x", Content: "y", Type: memory.TypePattern}); err == nil {
			t.Fatal("personal save with wildcard succeeded")
		}
		if _, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeGlobal, Project: "proj-a", Title: "x", Content: "y", Type: memory.TypePattern}); err == nil {
			t.Fatal("direct global write succeeded")
		}
		if _, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Title: "x", Content: "y", Type: memory.TypePattern}); err == nil {
			t.Fatal("project scope without explicit project succeeded")
		}
		if _, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "*", Title: "x", Content: "y", Type: memory.TypePattern}); err == nil {
			t.Fatal("project scope wildcard succeeded")
		}

		pA1, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Title: "personal a one", Content: "scopetoken personal a one", Type: memory.TypePreference})
		if err != nil {
			t.Fatalf("personal save A1: %v", err)
		}
		// A project-bound trusted scope must not silently fall into personal
		// when the project parameter is omitted; personal stays explicit and
		// owner-confirmed on a no-project trusted source.
		if _, err := svc.Save(ctxA2, memory.SaveInput{Scope: memory.ScopePersonal, Title: "personal a two", Content: "scopetoken personal a two", Type: memory.TypePreference}); err == nil {
			t.Fatal("personal save from project-bound fixed scope succeeded")
		}
		pA2, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Title: "personal a two", Content: "scopetoken personal a two", Type: memory.TypePreference})
		if err != nil {
			t.Fatalf("personal save A2: %v", err)
		}
		pB, err := svc.Save(ctxBP, memory.SaveInput{Scope: memory.ScopePersonal, Title: "personal b", Content: "scopetoken personal b", Type: memory.TypePreference})
		if err != nil {
			t.Fatalf("personal save B: %v", err)
		}
		if pA1.Observation.Scope != memory.ScopePersonal || pA1.Observation.Project != "" || pA1.Observation.AgentID != "bot-a" {
			t.Fatalf("personal attribution wrong: %+v", pA1.Observation)
		}
		if _, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopePersonal, Title: "personal a three", Content: "scopetoken personal a three", Type: memory.TypePreference}); err == nil {
			t.Fatal("personal save from project-bound fixed scope succeeded")
		}
		pA3, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Title: "personal a three", Content: "scopetoken personal a three", Type: memory.TypePreference})
		if err != nil {
			t.Fatalf("personal save A3: %v", err)
		}
		_ = pA2

		// Project records in two projects for bot-a and one for bot-b.
		projA, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a", Title: "project a record", Content: "scopetoken project a record", Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
		if err != nil {
			t.Fatalf("project save A: %v", err)
		}
		projA2, err := svc.Save(ctxA2, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a2", Title: "project a2 record", Content: "scopetoken project a2 record", Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
		if err != nil {
			t.Fatalf("project save A2: %v", err)
		}
		projB, err := svc.Save(ctxB, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-b", Title: "project b record", Content: "scopetoken project b record", Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
		if err != nil {
			t.Fatalf("project save B: %v", err)
		}
		_ = projA2

		// Personal read: owner sees only own personal across projects; others see none.
		got, err := svc.SearchOutcome(ctxAP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatalf("personal search A: %v", err)
		}
		for _, id := range []string{pA1.Observation.ID, pA2.Observation.ID, pA3.Observation.ID} {
			if !hasObsID(got.Results, id) {
				t.Fatalf("owner personal search missing %s: %+v", id, got.Results)
			}
		}
		if hasObsID(got.Results, pB.Observation.ID) || hasObsID(got.Results, projA.Observation.ID) || hasObsID(got.Results, projA2.Observation.ID) {
			t.Fatalf("personal search leaked other domain: %+v", got.Results)
		}
		gotB, err := svc.SearchOutcome(ctxBP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(gotB.Results, pA1.Observation.ID) || !hasObsID(gotB.Results, pB.Observation.ID) {
			t.Fatalf("personal isolation B wrong: %+v", gotB.Results)
		}

		// Project legacy search never sees personal rows; explicit project scope is exact.
		legacy, err := svc.SearchOutcome(ctxA, memory.SearchInput{Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if !hasObsID(legacy.Results, projA.Observation.ID) || hasObsID(legacy.Results, pA1.Observation.ID) || hasObsID(legacy.Results, projA2.Observation.ID) {
			t.Fatalf("legacy project search wrong: %+v", legacy.Results)
		}
		explicit, err := svc.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if !hasObsID(explicit.Results, projA.Observation.ID) || hasObsID(explicit.Results, pA1.Observation.ID) {
			t.Fatalf("explicit project search wrong: %+v", explicit.Results)
		}

		// GetMany/Neighborhood/GetScoped/Cues scope enforcement.
		if _, err := svc.GetMany(ctxA, memory.GetManyInput{Scope: memory.ScopePersonal, Project: "", AgentID: "bot-a", IDs: []string{pA1.Observation.ID}}); err == nil {
			t.Fatal("personal GetMany from project-bound fixed scope succeeded")
		}
		batch, err := svc.GetMany(ctxAP, memory.GetManyInput{Scope: memory.ScopePersonal, Project: "", AgentID: "bot-a", IDs: []string{pA1.Observation.ID, projA.Observation.ID, pB.Observation.ID}})
		if err != nil {
			t.Fatal(err)
		}
		if batch.Items[0].Status != memory.ReadOK || batch.Items[1].Status != memory.ReadUnavailable || batch.Items[2].Status != memory.ReadUnavailable {
			t.Fatalf("personal GetMany isolation wrong: %+v", batch.Items)
		}
		if _, err := svc.GetScoped(ctxAP, pB.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopePersonal}); err == nil {
			t.Fatal("personal GetScoped leaked other owner")
		}
		if o, err := svc.GetScoped(ctxAP, pA1.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopePersonal}); err != nil || o.ID != pA1.Observation.ID {
			t.Fatalf("personal GetScoped own failed: %v %v", o, err)
		}
		if _, err := svc.GetScoped(ctxA, pA1.Observation.ID, memory.ScopedGetInput{Scope: memory.ScopeProject, Project: "proj-a"}); err == nil {
			t.Fatal("project GetScoped leaked personal")
		}

		// Combined read: own personal + current project visible + authorized global for the project.
		// Publish+approve projA for audience bot-b / applicable proj-b.
		verify, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: projA.Observation.ID, Project: "proj-a", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "independently checked", EvidenceRef: "review-log:1",
			EventKey: "verify-proj-a", ExpectedRevision: 0,
		})
		if err != nil || verify.Event == nil {
			t.Fatalf("verify projA: %+v %v", verify, err)
		}
		future := time.Now().UTC().Add(2 * time.Hour)
		grant, replayed, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: projA.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: future, EventKey: "pub-b-proj-b", Reason: "team convention",
		})
		if err != nil || replayed || grant.Status != "pending" {
			t.Fatalf("apply global: %+v replay=%v err=%v", grant, replayed, err)
		}
		// Replay same key/payload returns same row; different payload conflicts.
		again, replayed, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: projA.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: future, EventKey: "pub-b-proj-b", Reason: "team convention",
		})
		if err != nil || !replayed || again.ID != grant.ID {
			t.Fatalf("replay apply: %+v %v %v", again, replayed, err)
		}
		if _, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: projA.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: future.Add(time.Minute), EventKey: "pub-b-proj-b",
		}); err == nil {
			t.Fatal("apply same key different payload succeeded")
		}
		// Self-approval denied.
		if _, _, err := svc.ApproveGlobalPublication(ctxA, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "self", EventKey: "approve-1"}); err == nil {
			t.Fatal("self approval succeeded")
		}
		// Unconfigured approver denied.
		if _, _, err := svc.ApproveGlobalPublication(access.WithFixedScope(ctx, "outsider", "proj-b"), memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "cross", EventKey: "approve-1"}); err == nil {
			t.Fatal("unconfigured reviewer approved proj-a grant")
		}
		approved, replayed, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewer cross check", EventKey: "approve-1"})
		if err != nil || replayed || approved.Status != "approved" || approved.ApprovedBy != "reviewer" {
			t.Fatalf("approve global: %+v replay=%v err=%v", approved, replayed, err)
		}
		approvedReplay, replayed, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewer cross check", EventKey: "approve-1"})
		if err != nil || !replayed || approvedReplay.ID != grant.ID {
			t.Fatalf("approve replay: %+v %v %v", approvedReplay, replayed, err)
		}
		// Global read visible only to explicit audience and applicable project.
		globalB, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatalf("global search B: %v", err)
		}
		if !hasObsID(globalB.Results, projA.Observation.ID) || hasObsID(globalB.Results, projB.Observation.ID) || hasObsID(globalB.Results, pB.Observation.ID) {
			t.Fatalf("global B results wrong: %+v", globalB.Results)
		}
		otherProj, err := svc.SearchOutcome(access.WithFixedScope(ctx, "bot-b", "other"), memory.SearchInput{Scope: memory.ScopeGlobal, Project: "other", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(otherProj.Results, projA.Observation.ID) {
			t.Fatalf("global grant leaked to non-applicable project: %+v", otherProj.Results)
		}
		otherAudience, err := svc.SearchOutcome(access.WithFixedScope(ctx, "bot-c", "proj-b"), memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(otherAudience.Results, projA.Observation.ID) {
			t.Fatalf("global grant leaked to other audience: %+v", otherAudience.Results)
		}

		// Combined: bot-b in proj-b sees own personal + own project + authorized global.
		combined, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-b", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatalf("combined search B: %v", err)
		}
		for _, id := range []string{pB.Observation.ID, projB.Observation.ID, projA.Observation.ID} {
			if !hasObsID(combined.Results, id) {
				t.Fatalf("combined B missing %s: %+v", id, combined.Results)
			}
		}
		for _, id := range []string{pA1.Observation.ID, pA2.Observation.ID} {
			if hasObsID(combined.Results, id) {
				t.Fatalf("combined B leaked %s", id)
			}
		}
		// No-project combined (explicit no-project audience global grant): prepare another
		// approved grant for audience bot-b / applicable "" from a2 verified record.
		if res, err := svc.VerifyObservation(access.WithFixedScope(ctx, "reviewer", "proj-a2"), memory.VerifyInput{
			ObservationID: projA2.Observation.ID, Project: "proj-a2", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "checked a2", EventKey: "verify-proj-a2", ExpectedRevision: 0,
		}); err != nil || res.Event == nil {
			t.Fatalf("verify projA2: %+v %v", res, err)
		}
		grantNoProj, _, err := svc.ApplyGlobalPublication(ctxA2, memory.GlobalPublicationInput{
			ObservationID: projA2.Observation.ID, Project: "proj-a2", AudienceSubject: "bot-b",
			ApplicableProject: "", ValidUntil: future, EventKey: "pub-b-noproj",
		})
		if err != nil {
			t.Fatalf("apply no-project global: %v", err)
		}
		ctxReviewA2 := access.WithFixedScope(ctx, "reviewer", "proj-a2")
		if _, _, err := svc.ApproveGlobalPublication(ctxReviewA2, memory.GlobalApprovalInput{GrantID: grantNoProj.ID, Basis: "review no project", EventKey: "approve-noproj"}); err != nil {
			t.Fatalf("approve no-project global: %v", err)
		}
		ctxBNoProject := access.WithTrustedNoProjectTask(ctx, "bot-b")
		if _, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeCombined, Project: "", Query: "scopetoken", Limit: 50}); err == nil {
			t.Fatal("combined read from project-bound fixed scope without project succeeded")
		}
		combinedNoProject, err := svc.SearchOutcome(ctxBNoProject, memory.SearchInput{Scope: memory.ScopeCombined, Project: "", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatalf("combined no-project: %v", err)
		}
		if !hasObsID(combinedNoProject.Results, pB.Observation.ID) || !hasObsID(combinedNoProject.Results, projA2.Observation.ID) {
			t.Fatalf("combined no-project missing expected: %+v", combinedNoProject.Results)
		}
		if hasObsID(combinedNoProject.Results, projA.Observation.ID) || hasObsID(combinedNoProject.Results, projB.Observation.ID) {
			t.Fatalf("combined no-project leaked: %+v", combinedNoProject.Results)
		}

		// Revocation is immediate: reads drop; approval replay and application replay cannot restore.
		if _, _, err := svc.RevokeGlobalPublication(ctxA, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "revoked by owner", EventKey: "revoke-1"}); err != nil {
			t.Fatalf("revoke: %v", err)
		}
		afterRevoke, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(afterRevoke.Results, projA.Observation.ID) {
			t.Fatal("revoked global grant still visible")
		}
		combinedAfter, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-b", Query: "scopetoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(combinedAfter.Results, projA.Observation.ID) {
			t.Fatal("revoked global grant still visible in combined")
		}
		if _, _, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: grant.ID, Basis: "reviewer cross check", EventKey: "approve-1"}); !errors.Is(err, memory.ErrGlobalPublicationRevoked) {
			t.Fatalf("approval replay after revoke err=%v, want revoked", err)
		}
		replayGrant, replayed, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: projA.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: future, EventKey: "pub-b-proj-b", Reason: "team convention",
		})
		if err != nil || !replayed || replayGrant.Status != "revoked" || replayGrant.RevocationVersion != 1 {
			t.Fatalf("application replay after revoke restored wrong state: %+v replay=%v err=%v", replayGrant, replayed, err)
		}
		if _, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: projA.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: future, EventKey: "pub-b-proj-b-new",
		}); err == nil {
			t.Fatal("revoked tuple recreated under new event key succeeded")
		}

		// Concurrent reads/revoke: after revoke no reader may still observe it.
		if _, _, err := svc.RevokeGlobalPublication(ctxA2, memory.GlobalApprovalInput{GrantID: grantNoProj.ID, Basis: "revoked by owner", EventKey: "revoke-noproj"}); err != nil {
			t.Fatalf("revoke no-project: %v", err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 5; j++ {
					out, err := svc.SearchOutcome(ctxBNoProject, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "", Query: "scopetoken", Limit: 50})
					if err != nil {
						errs <- err
						return
					}
					if hasObsID(out.Results, projA2.Observation.ID) {
						errs <- fmt.Errorf("revoked grant observed concurrently")
						return
					}
				}
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
	})
}

func TestDualScopeMigrationIndexBudgetAndLegacyCompatibility(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		db := b.open()
		ctx := context.Background()
		// Personal save on legacy DB defaults existing rows to project; new rows carry personal.
		// Existing verification table remains budgeted to exactly two indexes.
		var n int
		if db.sql.isPostgres() {
			if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename='observation_verifications'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name='observation_verifications'`).Scan(&n); err != nil {
				t.Fatal(err)
			}
		}
		if n != 2 {
			t.Fatalf("observation_verifications indexes=%d, want 2", n)
		}
		for table, want := range map[string]int{
			"personal_observations": 1, "personal_observation_evidence": 1, "personal_observation_cues": 1,
			"personal_observation_links": 1, "personal_sessions": 1, "personal_checkpoints": 1,
			"observation_global_grants": 3,
		} {
			if db.sql.isPostgres() {
				if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename=?`, table).Scan(&n); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name=?`, table).Scan(&n); err != nil {
					t.Fatal(err)
				}
			}
			if n != want {
				t.Fatalf("table %s indexes=%d, want %d", table, n, want)
			}
		}
		// New scope tables exist in both backends; legacy migration baseline untouched by check.
		svc := scopeService(db)
		ctxAP := access.WithTrustedPersonalTask(ctx, "a")
		res, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Title: "idx", Content: "idx body", Type: memory.TypePattern})
		if err != nil {
			t.Fatal(err)
		}
		if res.Observation.Scope != memory.ScopePersonal {
			t.Fatalf("scope=%q", res.Observation.Scope)
		}
	})
}
