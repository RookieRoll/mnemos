package storage

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestDualScopePersonalOwnershipGlobalEligibilityAndInvalidation(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := scopeService(db)
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
		ctxBP := access.WithTrustedPersonalTask(ctx, "bot-b")
		ctxReview := access.WithFixedScope(ctx, "reviewer", "proj-a")
		ctxB := access.WithFixedScope(ctx, "bot-b", "proj-b")

		// Personal session/checkpoint ownership and cross-subject denial.
		if _, err := svc.OpenPersonalSession(ctx, "bot-a", "no subject"); err == nil {
			t.Fatal("personal session open without trusted subject succeeded")
		}
		sess, err := svc.OpenPersonalSession(ctxAP, "bot-a", "owner goal")
		if err != nil {
			t.Fatalf("open personal session: %v", err)
		}
		if _, err := svc.GetPersonalSession(ctxBP, "bot-a", sess.ID); err == nil {
			t.Fatal("other subject read personal session")
		}
		if _, err := svc.GetPersonalSession(ctxAP, "bot-b", sess.ID); err == nil {
			t.Fatal("mismatched owner argument read personal session")
		}
		if err := svc.ClosePersonalSession(ctxBP, "bot-a", sess.ID, "ok", "x", "", nil); err == nil {
			t.Fatal("other subject closed personal session")
		}
		if _, _, _, err := svc.SavePersonalCheckpoint(ctxBP, "bot-a", sess.ID, 0, "r1", "h1", nil); err == nil {
			t.Fatal("other subject wrote personal checkpoint")
		}
		if rev, applied, replayed, err := svc.SavePersonalCheckpoint(ctxAP, "bot-a", sess.ID, 0, "r1", "h1", nil); err != nil || !applied || replayed || rev != 1 {
			t.Fatalf("owner personal checkpoint save: rev=%d applied=%v replayed=%v err=%v", rev, applied, replayed, err)
		}
		if _, _, replayed, err := svc.SavePersonalCheckpoint(ctxAP, "bot-a", sess.ID, 0, "r1", "h1", nil); err != nil || !replayed {
			t.Fatalf("owner personal checkpoint replay: replayed=%v err=%v", replayed, err)
		}
		if _, _, _, err := svc.SavePersonalCheckpoint(ctxAP, "bot-a", sess.ID, 0, "r2", "h2", nil); !errors.Is(err, memory.ErrPersonalCheckpointConflict) {
			t.Fatalf("stale revision conflict err=%v", err)
		}
		// Personal observation with own session succeeds; foreign session fails.
		ownObs, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, SessionID: sess.ID, Title: "own session note", Content: "scopetoken own session", Type: memory.TypePattern})
		if err != nil {
			t.Fatalf("personal save with own session: %v", err)
		}
		if ownObs.Observation.SessionID != "" || ownObs.Observation.Scope != memory.ScopePersonal {
			t.Fatalf("personal session binding did not clear FK/keep scope: %+v", ownObs.Observation)
		}
		if _, err := svc.Save(ctxBP, memory.SaveInput{Scope: memory.ScopePersonal, SessionID: sess.ID, Title: "foreign session", Content: "scopetoken foreign session", Type: memory.TypePattern}); err == nil {
			t.Fatal("personal save with foreign session succeeded")
		}
		if err := svc.ClosePersonalSession(ctxAP, "bot-a", sess.ID, "ok", "done", "lesson", []string{"tag"}); err != nil {
			t.Fatalf("close personal session: %v", err)
		}
		if _, _, _, err := svc.SavePersonalCheckpoint(ctxAP, "bot-a", sess.ID, 0, "r2", "h2", nil); err == nil {
			t.Fatal("checkpoint on closed personal session succeeded")
		}

		// Eligibility checks for global publication.
		// Personal observation is never directly publishable.
		if _, _, err := svc.ApplyGlobalPublication(ctxAP, memory.GlobalPublicationInput{
			ObservationID: ownObs.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "p-personal",
		}); err == nil {
			t.Fatal("personal observation published to global")
		}
		unverified, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a", Title: "unverified formal", Content: "scopetoken unverified formal", Type: memory.TypePattern, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: unverified.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "p-unverified",
		}); err == nil {
			t.Fatal("unverified observation published to global")
		}
		// Non-formal type (preference) even if verified is ineligible.
		pref, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a", Title: "verified preference", Content: "scopetoken verified preference", Type: memory.TypePreference, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: pref.Observation.ID, Project: "proj-a", ReviewerID: "reviewer", Decision: memory.VerificationApprove,
			Reason: "checked", EventKey: "v-pref", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		if _, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
			ObservationID: pref.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "p-pref",
		}); err == nil {
			t.Fatal("non-formal type published to global")
		}
		// Wildcard/blank audience and wildcard applicable project rejected.
		formal, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a", Title: "formal base", Content: "scopetoken formal base", Type: memory.TypeDecision, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: formal.Observation.ID, Project: "proj-a", ReviewerID: "reviewer", Decision: memory.VerificationApprove,
			Reason: "checked", EventKey: "v-formal", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		for i, in := range []memory.GlobalPublicationInput{
			{ObservationID: formal.Observation.ID, Project: "proj-a", AudienceSubject: "*", ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "bad-aud"},
			{ObservationID: formal.Observation.ID, Project: "proj-a", AudienceSubject: "", ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "bad-aud2"},
			{ObservationID: formal.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b", ApplicableProject: "*", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "bad-proj"},
			{ObservationID: formal.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b", ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(-time.Minute), EventKey: "bad-until"},
			{ObservationID: formal.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b", ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "bad-key", Reason: ""},
		} {
			if i == 4 {
				// same tuple as first request later would conflict anyway; use wrong project to prove author/project binding
				in.Project = "other"
			}
			if _, _, err := svc.ApplyGlobalPublication(ctxA, in); err == nil {
				t.Fatalf("invalid global publication input %d accepted: %+v", i, in)
			}
		}
		// Non-author cannot publish bot-a's record.
		ctxBOther := access.WithFixedScope(ctx, "bot-b", "proj-a")
		if _, _, err := svc.ApplyGlobalPublication(ctxBOther, memory.GlobalPublicationInput{
			ObservationID: formal.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "p-other",
		}); err == nil {
			t.Fatal("non-author published record")
		}

		// Invalidation on content change, grant expiry, and verification rejection.
		mkApprovedGrant := func(suffix, typ string) (*memory.Observation, *memory.GlobalGrant) {
			t.Helper()
			obs, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a", Title: "invalidate " + suffix, Content: "scopetoken invalidate " + suffix, Type: memory.ObsType(typ), SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
			if err != nil {
				t.Fatalf("save %s: %v", suffix, err)
			}
			if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
				ObservationID: obs.Observation.ID, Project: "proj-a", ReviewerID: "reviewer", Decision: memory.VerificationApprove,
				Reason: "checked", EventKey: "v-" + suffix, ExpectedRevision: 0,
			}); err != nil {
				t.Fatalf("verify %s: %v", suffix, err)
			}
			g, _, err := svc.ApplyGlobalPublication(ctxA, memory.GlobalPublicationInput{
				ObservationID: obs.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
				ApplicableProject: "proj-b", ValidUntil: time.Now().UTC().Add(time.Hour), EventKey: "p-" + suffix,
			})
			if err != nil {
				t.Fatalf("apply %s: %v", suffix, err)
			}
			if _, _, err := svc.ApproveGlobalPublication(ctxReview, memory.GlobalApprovalInput{GrantID: g.ID, Basis: "reviewed", EventKey: "a-" + suffix}); err != nil {
				t.Fatalf("approve %s: %v", suffix, err)
			}
			return obs.Observation, g
		}
		visible := func(id string) bool {
			t.Helper()
			out, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "scopetoken", Limit: 100})
			if err != nil {
				t.Fatal(err)
			}
			return hasObsID(out.Results, id)
		}
		contentObs, _ := mkApprovedGrant("content", string(memory.TypeDecision))
		if !visible(contentObs.ID) {
			t.Fatal("fresh approved grant not visible")
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET content_hash = ? WHERE id = ?`, "changed-content-hash", contentObs.ID); err != nil {
			t.Fatalf("mutate content hash: %v", err)
		}
		expireObs, _ := mkApprovedGrant("expire", string(memory.TypeDecision))
		if !visible(expireObs.ID) {
			t.Fatal("second approved grant not visible")
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE observation_global_grants SET valid_until = ? WHERE observation_id = ?`, time.Now().UTC().Add(-time.Hour), expireObs.ID); err != nil {
			t.Fatalf("expire grant: %v", err)
		}
		rejectObs, _ := mkApprovedGrant("reject", string(memory.TypeDecision))
		if !visible(rejectObs.ID) {
			t.Fatal("third approved grant not visible")
		}
		if _, err := svc.VerifyObservation(ctxReview, memory.VerifyInput{
			ObservationID: rejectObs.ID, Project: "proj-a", ReviewerID: "reviewer", Decision: memory.VerificationReject,
			Reason: "no longer valid", EventKey: "reject-after-approve", ExpectedRevision: 1,
		}); err != nil {
			t.Fatalf("reject verification: %v", err)
		}
		for _, id := range []string{contentObs.ID, expireObs.ID, rejectObs.ID} {
			if visible(id) {
				t.Fatalf("invalidated global record still visible: %s", id)
			}
		}
		if out, err := svc.SearchOutcome(ctxB, memory.SearchInput{Scope: memory.ScopeCombined, Project: "proj-b", Query: "scopetoken", Limit: 100}); err != nil {
			t.Fatal(err)
		} else {
			for _, id := range []string{contentObs.ID, expireObs.ID, rejectObs.ID} {
				if hasObsID(out.Results, id) {
					t.Fatalf("invalidated global record leaked into combined: %s", id)
				}
			}
		}
		// Combined no-project does not include project-audience grants.
		formalView := visible(formal.Observation.ID)
		if formalView {
			// formal has no grant yet, should be false
			t.Fatal("ungranted formal record visible in global")
		}
	})

	// Snapshot restore and rollback isolation across fresh backend.
	t.Run("restore-"+b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := scopeService(db)
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")
		ctxBP := access.WithTrustedPersonalTask(ctx, "bot-b")
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		p, err := svc.Save(ctxAP, memory.SaveInput{Scope: memory.ScopePersonal, Title: "snap personal", Content: "snap token personal", Type: memory.TypePreference})
		if err != nil {
			t.Fatal(err)
		}
		pr, err := svc.Save(ctxA, memory.SaveInput{Scope: memory.ScopeProject, Project: "proj-a", Title: "snap project", Content: "snap token project", Type: memory.TypeDecision})
		if err != nil {
			t.Fatal(err)
		}
		exp, ok := db.Observations().(interface {
			ExportEvolutionSnapshot(context.Context) ([]memory.Observation, []memory.LinkEdge, error)
		})
		if !ok {
			t.Fatal("store lacks snapshot export")
		}
		owners, links, err := exp.ExportEvolutionSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// Legacy snapshot export never touches personal rows or private tables;
		// earlier project rows in this backend are legitimate project exports.
		foundProject := false
		for _, o := range owners {
			if o.ID == p.Observation.ID || o.Scope == memory.ScopePersonal {
				t.Fatalf("snapshot exported personal record: %+v", o)
			}
			if o.ID == pr.Observation.ID {
				foundProject = true
			}
		}
		if !foundProject {
			t.Fatalf("snapshot export missing project record %s: %+v", pr.Observation.ID, owners)
		}
		b2 := newDualBackend(t)
		db2 := b2.open()
		svc2 := scopeService(db2)
		rest, ok := db2.Observations().(interface {
			RestoreEvolutionSnapshot(context.Context, []memory.Observation, []memory.LinkEdge) (int, error)
		})
		if !ok {
			t.Fatal("store lacks snapshot restore")
		}
		if _, err := rest.RestoreEvolutionSnapshot(ctx, owners, links); err != nil {
			t.Fatalf("restore snapshot: %v", err)
		}
		// Personal rows were not exported and cannot be restored through the
		// legacy snapshot path; restored project rows stay project-scoped.
		gotP, err := svc2.SearchOutcome(ctxAP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "snap token", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(gotP.Results) != 0 {
			t.Fatalf("legacy snapshot restore produced personal visibility: %+v", gotP.Results)
		}
		other, err := svc2.SearchOutcome(ctxBP, memory.SearchInput{Scope: memory.ScopePersonal, Query: "snap token", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(other.Results) != 0 {
			t.Fatalf("personal row appeared after legacy snapshot restore: %+v", other.Results)
		}
		if _, err := rest.RestoreEvolutionSnapshot(ctx, []memory.Observation{*p.Observation}, nil); err == nil {
			t.Fatal("legacy snapshot restore accepted personal observation")
		}
		collision := *p.Observation
		collision.Scope = ""
		collision.Project = "proj-a"
		collision.SessionID = ""
		srcRest := db.Observations().(interface {
			RestoreEvolutionSnapshot(context.Context, []memory.Observation, []memory.LinkEdge) (int, error)
		})
		if _, err := srcRest.RestoreEvolutionSnapshot(ctx, []memory.Observation{collision}, nil); err == nil {
			t.Fatal("legacy snapshot restore accepted an ID colliding with a personal record")
		}
		gotProj, err := svc2.SearchOutcome(ctxA, memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "snap token", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if !hasObsID(gotProj.Results, pr.Observation.ID) || hasObsID(gotProj.Results, p.Observation.ID) {
			t.Fatalf("restored project visibility wrong: %+v", gotProj.Results)
		}
		// A restored snapshot carries no global grants: fresh DB cannot expose global.
		global, err := svc2.SearchOutcome(access.WithFixedScope(ctx, "bot-b", "proj-b"), memory.SearchInput{Scope: memory.ScopeGlobal, Project: "proj-b", Query: "snap token", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(global.Results) != 0 {
			t.Fatalf("snapshot restore invented global exposure: %+v", global.Results)
		}
		// Restoring a personal observation with a project fails closed (no promotion).
		bad := *p.Observation
		bad.ID = "personal-with-project"
		bad.Project = "proj-a"
		if _, err := rest.RestoreEvolutionSnapshot(ctx, []memory.Observation{bad}, nil); err == nil {
			t.Fatal("restore accepted personal observation with project")
		}
		// Rollback isolation: a pre-scope-shaped restore cannot claim personal scope without explicit personal scope flag.
		if _, err := db2.Observations().Restore(ctx, &memory.Observation{
			ID: "old-snapshot-row", AgentID: "bot-a", Project: "proj-a", Title: "old row", Content: "old row body",
			Type: memory.TypePattern, TrustTier: memory.TrustCurated, SourceKind: memory.SourceUser, Importance: 5,
			CreatedAt: time.Now().UTC(), ValidFrom: time.Now().UTC(),
		}); err != nil {
			t.Fatalf("legacy restore row: %v", err)
		}
		oldSearch, err := svc2.SearchOutcome(access.WithFixedScope(ctx, "bot-b", "proj-a"), memory.SearchInput{Scope: memory.ScopeProject, Project: "proj-a", Query: "old row", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if len(oldSearch.Results) != 0 {
			t.Fatalf("restored legacy project row leaked to another author: %+v", oldSearch.Results)
		}
	})
}

func TestDualScopeIndexBudgetExactCounts(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		db := b.open()
		ctx := context.Background()
		checkTable := func(table string, want int) {
			t.Helper()
			var n int
			var err error
			if db.sql.isPostgres() {
				err = db.sql.QueryRowContext(ctx, `SELECT count(*) FROM pg_indexes WHERE schemaname=current_schema() AND tablename=?`, table).Scan(&n)
			} else {
				err = db.sql.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND tbl_name=?`, table).Scan(&n)
			}
			if err != nil {
				t.Fatal(err)
			}
			if n != want {
				t.Fatalf("table %s indexes=%d, want %d", table, n, want)
			}
		}
		checkTable("observation_verifications", 2)
		checkTable("personal_observations", 1)
		checkTable("personal_observation_evidence", 1)
		checkTable("personal_observation_cues", 1)
		checkTable("personal_observation_links", 1)
		checkTable("personal_sessions", 1)
		checkTable("personal_checkpoints", 1)
		checkTable("observation_global_grants", 3)
	})
}
