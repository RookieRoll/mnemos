package storage

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestPersonalBodyStorageIndependentIdempotencyAndLegacyIsolation(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		db := b.open()
		ctx := context.Background()
		svc := scopeService(db)
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxAP := access.WithTrustedPersonalTask(ctx, "bot-a")

		personal, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "independent personal title",
			Content: "personal secret body", Structured: `{"secret_structured":"structured-private-token"}`,
			Rationale: "rationale-private-token", Tags: []string{"tag-private-token"},
			Type: memory.TypePreference, EventKey: "shared-domain-key",
			Cues: []string{"cmd:secret-cue-token"},
			Evidence: []memory.EvidenceReference{
				{Locator: "repo/secret-evidence-token.go", Relation: "supports", Revision: "rev-private-token"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		pid := personal.Observation.ID
		if len(personal.Observation.Evidence) != 1 || personal.Observation.Evidence[0].Locator != "repo/secret-evidence-token.go" {
			t.Fatalf("personal evidence not returned: %+v", personal.Observation.Evidence)
		}

		// Old observations/evidence/cues/links/verifications/receipts/grants must
		// not contain the personal row or any of its sensitive text, including
		// title, structured data, rationale, tags, evidence and cues.
		count := func(query string, args ...any) int {
			t.Helper()
			var n int
			if err := db.sql.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
				t.Fatalf("count query failed: %v (%s)", err, query)
			}
			return n
		}
		if n := count(`SELECT COUNT(*) FROM observations WHERE id=?`, pid); n != 0 {
			t.Fatalf("personal row found in legacy observations: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM observation_evidence WHERE observation_id=?`, pid); n != 0 {
			t.Fatalf("personal evidence leaked into shared observation_evidence: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM observation_cues WHERE observation_id=?`, pid); n != 0 {
			t.Fatalf("personal cue leaked into shared observation_cues: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM observation_links WHERE source_id=? OR target_id=?`, pid, pid); n != 0 {
			t.Fatalf("personal link leaked into shared observation_links: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM observation_verifications WHERE observation_id=?`, pid); n != 0 {
			t.Fatalf("personal verification leaked into shared table: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM observation_global_grants WHERE observation_id=?`, pid); n != 0 {
			t.Fatalf("personal grant leaked into shared table: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM scoped_event_receipts WHERE result_json LIKE ? OR result_json LIKE ? OR result_json LIKE ? OR result_json LIKE ?`,
			"%personal secret body%", "%independent personal title%", "%rationale-private-token%", "%tag-private-token%"); n != 0 {
			t.Fatalf("personal payload duplicated into shared event receipts: %d", n)
		}
		var title, content, structured, rationale, tags string
		if err := db.sql.QueryRowContext(ctx, `SELECT title,content,COALESCE(structured,''),COALESCE(rationale,''),tags FROM personal_observations WHERE id=?`, pid).
			Scan(&title, &content, &structured, &rationale, &tags); err != nil {
			t.Fatalf("personal observation missing: %v", err)
		}
		if title != "independent personal title" || content != "personal secret body" ||
			structured != `{"secret_structured":"structured-private-token"}` || rationale != "rationale-private-token" ||
			!strings.Contains(tags, "tag-private-token") {
			t.Fatalf("personal fields not stored independently: title=%q content=%q structured=%q rationale=%q tags=%q", title, content, structured, rationale, tags)
		}
		var locator, revision string
		if err := db.sql.QueryRowContext(ctx, `SELECT locator,revision FROM personal_observation_evidence WHERE observation_id=?`, pid).Scan(&locator, &revision); err != nil || locator != "repo/secret-evidence-token.go" || revision != "rev-private-token" {
			t.Fatalf("personal evidence row wrong: locator=%q revision=%q err=%v", locator, revision, err)
		}
		if n := count(`SELECT COUNT(*) FROM personal_observation_cues WHERE observation_id=? AND cue='cmd:secret-cue-token'`, pid); n != 1 {
			t.Fatalf("personal cue row missing: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM personal_observation_evidence WHERE observation_id=?`, pid); n != 1 {
			t.Fatalf("personal evidence count wrong: %d", n)
		}
		// CheckEvidenceState updates only the personal evidence table.
		if _, err := svc.CheckEvidence(ctxAP, memory.EvidenceCheckInput{
			ObservationID: pid, EvidenceKey: personal.Observation.Evidence[0].Key, Status: "unverified",
		}); err != nil {
			t.Fatalf("personal evidence check failed: %v", err)
		}
		if n := count(`SELECT COUNT(*) FROM observation_evidence WHERE observation_id=?`, pid); n != 0 {
			t.Fatalf("personal evidence check touched shared table: %d", n)
		}

		// Legacy project entrypoints cannot read, touch, pin, invalidate, delete,
		// link, export or restore the personal row by ID.
		store := db.Observations()
		if _, err := store.Get(ctxA, pid); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("legacy Get reached personal row: %v", err)
		}
		if err := store.BumpAccess(ctxA, pid); err != nil {
			t.Fatalf("legacy BumpAccess returned unexpected storage error: %v", err)
		}
		if err := store.Delete(ctxA, pid); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("legacy Delete reached personal row: %v", err)
		}
		if err := store.SetPinned(ctxA, pid, true); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("legacy SetPinned reached personal row: %v", err)
		}
		if err := store.Invalidate(ctxA, pid, time.Now().UTC()); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("legacy Invalidate reached personal row: %v", err)
		}
		var accessCount int
		var pinned int
		var invalidated bool
		if err := db.sql.QueryRowContext(ctx, `SELECT access_count,pinned,invalidated_at IS NOT NULL FROM personal_observations WHERE id=?`, pid).Scan(&accessCount, &pinned, &invalidated); err != nil {
			t.Fatal(err)
		}
		if accessCount != 0 || pinned != 0 || invalidated {
			t.Fatalf("legacy operations changed personal row: access=%d pinned=%d invalidated=%v", accessCount, pinned, invalidated)
		}
		if n := count(`SELECT COUNT(*) FROM personal_observation_evidence WHERE observation_id=?`, pid); n != 1 {
			t.Fatalf("legacy delete cascaded into personal evidence: %d", n)
		}

		// Personal references and links stay in personal tables and are visible
		// only through explicit personal/combined scope.
		child, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "personal child", Content: "personal child body",
			Type: memory.TypePattern, DerivedFrom: []string{pid},
		})
		if err != nil {
			t.Fatalf("personal child: %v", err)
		}
		if err := svc.Link(ctxAP, pid, child.Observation.ID, memory.LinkRelated); err != nil {
			t.Fatalf("personal link: %v", err)
		}
		if n := count(`SELECT COUNT(*) FROM personal_observation_links WHERE source_id=? AND target_id=?`, pid, child.Observation.ID); n != 1 {
			t.Fatalf("personal link row missing: %d", n)
		}
		if n := count(`SELECT COUNT(*) FROM observation_links WHERE source_id=? OR target_id=?`, pid, pid); n != 0 {
			t.Fatalf("personal link leaked into shared table: %d", n)
		}

		// Single-domain dedup: identical content in project and personal stays
		// independent; repeats dedup only inside their own domain.
		project, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "independent personal title",
			Content: "personal secret body", Type: memory.TypePreference, EventKey: "shared-domain-key",
		})
		if err != nil {
			t.Fatal(err)
		}
		if project.Observation.ID == pid || project.Replayed || project.Deduped {
			t.Fatalf("project save collided with personal domain: %+v", project)
		}
		project2, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "independent personal title",
			Content: "personal secret body", Type: memory.TypePreference,
		})
		if err != nil {
			t.Fatal(err)
		}
		if project2.Observation.ID != project.Observation.ID || !project2.Deduped {
			t.Fatalf("project dedup changed: %+v want id=%s deduped=true", project2, project.Observation.ID)
		}
		personal2, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "independent personal title",
			Content: "personal secret body", Structured: `{"secret_structured":"structured-private-token"}`,
			Rationale: "rationale-private-token", Tags: []string{"tag-private-token"},
			Type: memory.TypePreference,
			Evidence: []memory.EvidenceReference{
				{Locator: "repo/secret-evidence-token.go", Relation: "supports", Revision: "rev-private-token"},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if personal2.Observation.ID != pid || !personal2.Deduped {
			t.Fatalf("personal dedup wrong: %+v want id=%s deduped=true", personal2, pid)
		}
		if n := count(`SELECT COUNT(*) FROM observations WHERE id=?`, pid); n != 0 {
			t.Fatalf("personal dedup wrote legacy row: %d", n)
		}
		if err := store.Link(ctxA, project.Observation.ID, pid, memory.LinkRelated); !errors.Is(err, memory.ErrNotFound) {
			t.Fatalf("legacy Link reached personal row: %v", err)
		}
		if _, err := store.Export(ctxA); err != nil {
			t.Fatal(err)
		}
		exported, _, err := svc.ExportEvolutionSnapshot(ctxA)
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range exported {
			if o.ID == pid || o.Scope == memory.ScopePersonal {
				t.Fatalf("legacy snapshot export reached personal row: %+v", o)
			}
		}
		if _, err := svc.RestoreEvolutionSnapshot(ctxA, []memory.Observation{*personal.Observation}, nil); err == nil {
			t.Fatal("legacy snapshot restore accepted personal row")
		}
		if _, err := svc.GetScoped(ctxA, pid, memory.ScopedGetInput{Scope: memory.ScopeProject, Project: "proj-a"}); err == nil {
			t.Fatal("project scoped get leaked personal row")
		}
		legacyDup := *personal.Observation
		legacyDup.Scope = ""
		legacyDup.Project = "proj-a"
		legacyDup.SessionID = ""
		if _, err := store.Restore(ctxA, &legacyDup); err == nil {
			t.Fatal("legacy restore accepted an ID colliding with a personal record")
		}

		// Personal replay stays in its own domain; combined search aggregates
		// personal + project; legacy search remains project-only.
		replay, err := svc.Save(ctxAP, memory.SaveInput{
			Scope: memory.ScopePersonal, Title: "independent personal title",
			Content: "personal secret body", Structured: `{"secret_structured":"structured-private-token"}`,
			Rationale: "rationale-private-token", Tags: []string{"tag-private-token"},
			Type: memory.TypePreference, EventKey: "shared-domain-key",
			Cues: []string{"cmd:secret-cue-token"},
			Evidence: []memory.EvidenceReference{
				{Locator: "repo/secret-evidence-token.go", Relation: "supports", Revision: "rev-private-token"},
			},
		})
		if err != nil || !replay.Replayed || replay.Observation.ID != pid {
			t.Fatalf("personal replay wrong: %+v err=%v", replay, err)
		}
		comb, err := svc.SearchOutcome(access.WithTrustedNoProjectTask(ctx, "bot-a"), memory.SearchInput{
			Scope: memory.ScopeCombined, Query: "personal secret", Limit: 20,
		})
		if err != nil || !hasObsID(comb.Results, pid) {
			t.Fatalf("combined no-project search missing personal body: %+v err=%v", comb.Results, err)
		}
		combinedProject, err := svc.SearchOutcome(ctxA, memory.SearchInput{
			Scope: memory.ScopeCombined, Project: "proj-a", Query: "independent personal title", Limit: 20,
		})
		if err != nil || !hasObsID(combinedProject.Results, pid) || !hasObsID(combinedProject.Results, project.Observation.ID) {
			t.Fatalf("in-project combined search missing own personal/project: %+v err=%v", combinedProject.Results, err)
		}
		legacySearch, err := svc.SearchOutcome(ctxA, memory.SearchInput{Query: "personal secret body", Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		if hasObsID(legacySearch.Results, pid) {
			t.Fatalf("legacy project search leaked personal row: %+v", legacySearch.Results)
		}
	})
}

func TestGlobalPublicationIndependentAuthorityPersistenceAndConcurrentRevoke(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		db := b.open()
		ctx := context.Background()
		svc := memory.NewService(memory.Config{
			Store: db.Observations(),
			Verification: memory.VerificationConfig{
				Enabled: true, Reviewers: map[string][]string{"proj-a": {"verifier"}},
			},
			GlobalPublication: memory.GlobalPublicationConfig{
				Enabled: true, Approvers: map[string][]string{"proj-a": {"publisher"}},
			},
		})
		ctxAuthor := access.WithFixedScope(ctx, "bot-a", "proj-a")
		ctxVerifier := access.WithFixedScope(ctx, "verifier", "proj-a")
		ctxPublisher := access.WithFixedScope(ctx, "publisher", "proj-a")

		obs, err := svc.Save(ctxAuthor, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "proj-a", Title: "publishable rule",
			Content: "publishable rule body", Type: memory.TypeDecision,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyObservation(ctxVerifier, memory.VerifyInput{
			ObservationID: obs.Observation.ID, Project: "proj-a", Decision: memory.VerificationApprove,
			Reason: "checked", EventKey: "verify-1", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		future := time.Now().UTC().Add(time.Hour)
		applyIn := memory.GlobalPublicationInput{
			ObservationID: obs.Observation.ID, Project: "proj-a", AudienceSubject: "bot-b",
			ApplicableProject: "proj-b", ValidUntil: future, EventKey: "apply-1", Reason: "team rollout rationale",
		}
		grant, replayed, err := svc.ApplyGlobalPublication(ctxAuthor, applyIn)
		if err != nil || replayed || grant.Status != "pending" || grant.ApplicationBasis != "team rollout rationale" {
			t.Fatalf("apply grant: %+v replay=%v err=%v", grant, replayed, err)
		}
		// Same event key with a different payload is rejected, including a reason edit.
		changed := applyIn
		changed.ApplicableProject = "proj-c"
		if _, _, err := svc.ApplyGlobalPublication(ctxAuthor, changed); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("same event key changed payload err=%v want conflict", err)
		}
		changed = applyIn
		changed.Reason = "edited after submission"
		if _, _, err := svc.ApplyGlobalPublication(ctxAuthor, changed); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("same event key changed application reason err=%v want conflict", err)
		}
		// Verification authority is not publication approval authority.
		if _, _, err := svc.ApproveGlobalPublication(ctxVerifier, memory.GlobalApprovalInput{
			GrantID: grant.ID, Basis: "verify only", EventKey: "approve-verifier",
		}); err == nil {
			t.Fatal("verification reviewer approved global publication")
		}
		grants, err := svc.ListGlobalPublications(ctxVerifier)
		if err != nil || len(grants) != 0 {
			t.Fatalf("verification reviewer listed grants: %+v err=%v", grants, err)
		}
		approved, replayed, err := svc.ApproveGlobalPublication(ctxPublisher, memory.GlobalApprovalInput{
			GrantID: grant.ID, Basis: "independent approve", EventKey: "approve-publisher",
		})
		if err != nil || replayed || approved.Status != "approved" || approved.ApprovedBy != "publisher" {
			t.Fatalf("publisher approval: %+v replay=%v err=%v", approved, replayed, err)
		}
		if replay, replayed, err := svc.ApproveGlobalPublication(ctxPublisher, memory.GlobalApprovalInput{
			GrantID: grant.ID, Basis: "independent approve", EventKey: "approve-publisher",
		}); err != nil || !replayed || replay.ID != grant.ID {
			t.Fatalf("approval replay: %+v replay=%v err=%v", replay, replayed, err)
		}
		// Same actor/object/key with a different payload conflicts.
		if _, _, err := svc.ApproveGlobalPublication(ctxPublisher, memory.GlobalApprovalInput{
			GrantID: grant.ID, Basis: "changed basis", EventKey: "approve-publisher",
		}); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("approval same key changed payload err=%v want conflict", err)
		}
		listed, err := svc.ListGlobalPublications(ctxPublisher)
		if err != nil || len(listed) != 1 || listed[0].ID != grant.ID {
			t.Fatalf("publisher list wrong: %+v err=%v", listed, err)
		}
		// Storage persistently rejects mismatched payload hashes.
		store := db.Observations().(memory.GlobalPublicationStore)
		if _, _, err := store.ApproveGlobalPublication(ctx, grant.ID, "publisher", "independent approve", "bad-key", "bad-hash", time.Now().UTC()); !errors.Is(err, memory.ErrConflict) {
			t.Fatalf("storage accepted mismatched approval payload: %v", err)
		}
		// Concurrent revocation with the same identity/key is idempotent and
		// records one revocation version; replay can never restore access.
		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for i := 0; i < 2; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, _, err := svc.RevokeGlobalPublication(ctxAuthor, memory.GlobalApprovalInput{
					GrantID: grant.ID, Basis: "owner revoke", EventKey: "revoke-1",
				})
				errs <- err
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent revoke: %v", err)
			}
		}
		revoked, replayed, err := svc.ApplyGlobalPublication(ctxAuthor, applyIn)
		if err != nil || !replayed || revoked.Status != "revoked" || revoked.RevocationVersion != 1 ||
			revoked.RevokedBy != "bot-a" || revoked.RevocationBasis != "owner revoke" {
			t.Fatalf("revoked replay restored or lost audit: %+v replay=%v err=%v", revoked, replayed, err)
		}
		if _, _, err := svc.ApproveGlobalPublication(ctxPublisher, memory.GlobalApprovalInput{
			GrantID: grant.ID, Basis: "independent approve", EventKey: "approve-publisher",
		}); !errors.Is(err, memory.ErrGlobalPublicationRevoked) {
			t.Fatalf("approval replay after revoke err=%v want revoked", err)
		}
	})
}

func TestSaveWriteScopeWhitelistRejectsWithoutRows(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		db := b.open()
		ctx := context.Background()
		svc := scopeService(db)
		ctxA := access.WithFixedScope(ctx, "bot-a", "proj-a")
		before := 0
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&before); err != nil {
			t.Fatal(err)
		}
		for _, scope := range []memory.Scope{memory.ScopeGlobal, memory.ScopeCombined, memory.Scope("all"), memory.Scope("auto"), memory.Scope("unknown")} {
			if _, err := svc.Save(ctxA, memory.SaveInput{
				Scope: scope, Project: "proj-a", Title: "rejected write", Content: "must not land",
				Type: memory.TypePattern,
			}); err == nil {
				t.Fatalf("write scope %q was accepted", scope)
			}
		}
		if _, err := svc.Save(ctxA, memory.SaveInput{
			Scope: memory.ScopeProject, Project: "*", Title: "wildcard write", Content: "must not land",
			Type: memory.TypePattern,
		}); err == nil {
			t.Fatal("wildcard direct project write was accepted")
		}
		after := 0
		if err := db.sql.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations`).Scan(&after); err != nil {
			t.Fatal(err)
		}
		if after != before {
			t.Fatalf("rejected scope writes landed rows: before=%d after=%d", before, after)
		}
	})
}
