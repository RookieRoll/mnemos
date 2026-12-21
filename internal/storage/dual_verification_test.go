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

func verificationService(db *DB, strict bool) *memory.Service {
	return memory.NewService(memory.Config{
		Store:    db.Observations(),
		Embedder: dualEmbedder{dim: 4, vec: []float32{1, 0, 0, 0}},
		Verification: memory.VerificationConfig{
			Enabled: true, RequireForNewSharing: strict,
			Reviewers: map[string][]string{"proj": {"reviewer"}, "other": {"reviewer"}},
		},
	})
}

func sharedContext(ctx context.Context, agent, project string) context.Context {
	return access.WithSharedProjectRead(access.WithFixedScope(ctx, agent, project))
}

func findSearchID(results []memory.SearchResult, id string) *memory.SearchResult {
	for i := range results {
		if results[i].Observation.ID == id {
			return &results[i]
		}
	}
	return nil
}

func TestDualVerificationStateMachineAndAllReadPaths(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := verificationService(db, false)
		strict := verificationService(db, true)
		ftsSvc := memory.NewService(memory.Config{
			Store: db.Observations(),
			Verification: memory.VerificationConfig{
				Enabled: true, Reviewers: map[string][]string{"proj": {"reviewer"}},
			},
		})
		sharedB := sharedContext(ctx, "bot-b", "proj")
		reviewCtx := access.WithFixedScope(ctx, "reviewer", "proj")

		save := func(s *memory.Service, ctx context.Context, in memory.SaveInput) *memory.Observation {
			t.Helper()
			res, err := s.Save(ctx, in)
			if err != nil {
				t.Fatalf("save: %v", err)
			}
			return res.Observation
		}
		// Default save is agent_inference/curated (author-private), the key
		// case for verified promotion without rewriting source_kind.
		inference := save(svc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "verified inference rule",
			Content: "verifytoken inference rule body", Type: memory.TypePattern,
			Importance: 7, TopicKey: "verify-topic",
		})
		userCurated := save(svc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "legacy user rule",
			Content: "verifytoken legacy user body", Type: memory.TypeConvention,
			Importance: 6, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})

		// Before approve: inference is private; legacy user+curated shares only
		// in non-strict mode.
		hits, err := svc.Search(sharedB, memory.SearchInput{Query: "verifytoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if findSearchID(hits, inference.ID) != nil || findSearchID(hits, userCurated.ID) == nil {
			t.Fatalf("pre-approve sharing wrong: %+v", hits)
		}
		strictHits, err := strict.Search(sharedB, memory.SearchInput{Query: "verifytoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		if findSearchID(strictHits, inference.ID) != nil || findSearchID(strictHits, userCurated.ID) == nil {
			t.Fatalf("strict mode must keep compliant legacy baseline but hide unverified inference: %+v", strictHits)
		}

		// Approve the agent_inference/curated row through the independent entry.
		approved, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: inference.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, Reason: "cross checked",
			EvidenceRef: "review-log:1", EventKey: "approve-inference", ExpectedRevision: 0,
		})
		if err != nil || approved.Replayed || approved.Event == nil || approved.Event.Revision != 1 {
			t.Fatalf("approve inference=%+v err=%v", approved, err)
		}
		if approved.Event.ContentHash != inference.ContentHash || approved.Event.AuthorID != "bot-a" {
			t.Fatalf("approval event binding wrong: %+v", approved.Event)
		}
		authorView, err := db.Observations().(memory.UntrackedGetter).GetUntracked(ctx, inference.ID)
		if err != nil {
			t.Fatal(err)
		}
		if authorView.SourceKind != memory.SourceAgentInference || authorView.TrustTier != memory.TrustCurated ||
			authorView.VerificationStatus != memory.VerificationStatusApproved || authorView.VerifiedBy != "reviewer" {
			t.Fatalf("source provenance mutated or status missing: %+v", authorView)
		}

		// FTS search exposes the approved agent_inference row, keeps author and
		// source_kind, and reports verification status.
		hits, err = svc.Search(sharedB, memory.SearchInput{Query: "verifytoken", Limit: 50})
		if err != nil {
			t.Fatal(err)
		}
		hit := findSearchID(hits, inference.ID)
		if hit == nil || hit.Observation.AgentID != "bot-a" ||
			hit.Observation.SourceKind != memory.SourceAgentInference ||
			hit.Observation.VerificationStatus != memory.VerificationStatusApproved ||
			hit.Observation.VerifiedBy != "reviewer" {
			t.Fatalf("approved inference missing or metadata wrong: %+v", hit)
		}
		// Vector, hybrid, get_many, title index and conflict hints all agree.
		vecRows, err := db.Observations().ListEmbeddings(sharedB, memory.SearchInput{AgentID: "bot-b", Project: "proj"})
		if err != nil {
			t.Fatal(err)
		}
		foundVec := false
		for _, o := range vecRows {
			foundVec = foundVec || o.ID == inference.ID
		}
		if !foundVec {
			t.Fatal("vector read missed approved inference")
		}
		vecOnly, mode, err := svc.SearchWithMode(sharedB, memory.SearchInput{Query: "zzz-no-keyword-match", Limit: 10})
		if err != nil || mode != memory.RetrievalHybrid || findSearchID(vecOnly, inference.ID) == nil {
			t.Fatalf("hybrid vector recall missed approved inference mode=%s err=%v results=%d", mode, err, len(vecOnly))
		}
		batch, err := svc.GetMany(sharedB, memory.GetManyInput{IDs: []string{inference.ID}, Project: "proj"})
		if err != nil || len(batch.Items) != 1 || batch.Items[0].Status != memory.ReadOK ||
			batch.Items[0].AgentID != "bot-a" || batch.Items[0].SourceKind != memory.SourceAgentInference ||
			batch.Items[0].VerificationStatus != memory.VerificationStatusApproved ||
			batch.Items[0].VerifiedBy != "reviewer" {
			t.Fatalf("get_many approved inference=%+v err=%v", batch, err)
		}
		var accessCount int
		if err := db.sql.QueryRowContext(ctx, `SELECT access_count FROM observations WHERE id=?`, inference.ID).Scan(&accessCount); err != nil || accessCount != 0 {
			t.Fatalf("shared read mutated author access_count=%d err=%v", accessCount, err)
		}
		titles, err := db.Observations().(interface {
			ListTitleIndex(context.Context, string, string, int) ([]memory.Observation, error)
		}).ListTitleIndex(sharedB, "bot-b", "proj", 100)
		if err != nil {
			t.Fatal(err)
		}
		foundTitle := false
		for _, o := range titles {
			foundTitle = foundTitle || o.ID == inference.ID
		}
		if !foundTitle {
			t.Fatal("title index missed approved inference")
		}
		// Graph expansion: bot-b parent refines a bot-a approved neighbour.
		parent := save(ftsSvc, access.WithFixedScope(ctx, "bot-b", "proj"), memory.SaveInput{
			AgentID: "bot-b", Project: "proj", Title: "zqxgraph postgres database tuning performance guide comprehensive index",
			Content: "zqxgraph postgres database tuning performance guide comprehensive index", Type: memory.TypeArchitecture, Importance: 10,
		})
		neighbour := save(ftsSvc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "graph verify neighbour",
			Content: "approved neighbour body", Type: memory.TypePattern, Importance: 5,
		})
		if err := db.Observations().Link(ctx, parent.ID, neighbour.ID, memory.LinkRefines); err != nil {
			t.Fatal(err)
		}
		graphHits, err := ftsSvc.Search(sharedB, memory.SearchInput{Query: "zqxgraph postgres database tuning performance guide comprehensive index", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if findSearchID(graphHits, neighbour.ID) != nil {
			t.Fatalf("unapproved graph neighbour leaked: %+v", graphHits)
		}
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: neighbour.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "approve-neighbour", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		graphHits, err = ftsSvc.Search(sharedB, memory.SearchInput{Query: "zqxgraph postgres database tuning performance guide comprehensive index", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		neighbourHit := findSearchID(graphHits, neighbour.ID)
		if neighbourHit == nil || neighbourHit.ExpandedFrom != parent.ID ||
			neighbourHit.Observation.VerificationStatus != memory.VerificationStatusApproved {
			t.Fatalf("approved graph neighbour missing/meta wrong: %+v", neighbourHit)
		}
		// Cross-author conflict hints see approved inference and honor revoke.
		hintSave := save(svc, sharedB, memory.SaveInput{
			AgentID: "bot-b", Project: "proj", Title: "hint peer", Content: "hint peer body",
			Type: memory.TypeDecision, Importance: 5, TopicKey: "hint-topic",
		})
		_ = hintSave
		approvedPeer := save(svc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "hint peer", Content: "hint peer body",
			Type: memory.TypeDecision, Importance: 5, TopicKey: "hint-topic",
		})
		revokePeer, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: approvedPeer.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "approve-hint", ExpectedRevision: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		hinted, err := svc.Save(sharedB, memory.SaveInput{
			AgentID: "bot-b", Project: "proj", Title: "hint probe", Content: "hint probe body",
			Type: memory.TypeDecision, Importance: 5, TopicKey: "hint-topic",
		})
		if err != nil {
			t.Fatal(err)
		}
		foundHint := false
		for _, h := range hinted.ConflictHints {
			foundHint = foundHint || h.ID == approvedPeer.ID
		}
		if !foundHint {
			t.Fatalf("conflict hints missed approved inference: %+v", hinted.ConflictHints)
		}
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: approvedPeer.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationRevoke, Reason: "revoked",
			EventKey: "revoke-hint", ExpectedRevision: revokePeer.Event.Revision,
		}); err != nil {
			t.Fatal(err)
		}
		hinted2, err := svc.Save(sharedB, memory.SaveInput{
			AgentID: "bot-b", Project: "proj", Title: "hint probe 2", Content: "hint probe body 2",
			Type: memory.TypeDecision, Importance: 5, TopicKey: "hint-topic",
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range hinted2.ConflictHints {
			if h.ID == approvedPeer.ID {
				t.Fatalf("revoked inference leaked into conflict hints: %+v", h)
			}
		}

		// Revoke blocks shared reads even after enabled/strict are rolled back.
		rev, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: inference.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationRevoke, Reason: "withdrawn",
			EventKey: "revoke-inference", ExpectedRevision: approved.Event.Revision,
		})
		if err != nil || rev.Event.Revision != 2 {
			t.Fatalf("revoke=%+v err=%v", rev, err)
		}
		rolledBack := memory.NewService(memory.Config{Store: db.Observations()})
		for _, s := range []*memory.Service{svc, strict, rolledBack} {
			hits, err := s.Search(sharedB, memory.SearchInput{Query: "verifytoken", Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			if findSearchID(hits, inference.ID) != nil {
				t.Fatalf("revoked inference reopened: %+v", hits)
			}
			batch, err := s.GetMany(sharedB, memory.GetManyInput{IDs: []string{inference.ID}, Project: "proj"})
			if err != nil || batch.Items[0].Status != memory.ReadUnavailable {
				t.Fatalf("revoked get_many reopened: %+v err=%v", batch, err)
			}
		}
		revokedView, err := db.Observations().(memory.UntrackedGetter).GetUntracked(ctx, inference.ID)
		if err != nil || revokedView.VerificationStatus != memory.VerificationStatusRevoked || revokedView.VerifiedBy != "" {
			t.Fatalf("revoked metadata wrong: %+v err=%v", revokedView, err)
		}

		// Reject also blocks legacy user+curated sharing permanently.
		rejected, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: userCurated.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationReject, Reason: "not trustworthy",
			EventKey: "reject-user", ExpectedRevision: 0,
		})
		if err != nil || rejected.Event.Revision != 1 {
			t.Fatalf("reject=%+v err=%v", rejected, err)
		}
		for _, s := range []*memory.Service{svc, rolledBack} {
			hits, err := s.Search(sharedB, memory.SearchInput{Query: "verifytoken", Limit: 50})
			if err != nil || findSearchID(hits, userCurated.ID) != nil {
				t.Fatalf("rejected legacy row reopened: %+v err=%v", hits, err)
			}
		}

		// Strict mode blocks a self-declared user+curated row until approved.
		selfDeclared := save(strict, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "strict user row",
			Content: "strictuserrow cannot bypass", Type: memory.TypeConvention, Importance: 8,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		strictHits, err = strict.Search(sharedB, memory.SearchInput{Query: "strictuserrow", Limit: 10})
		if err != nil || findSearchID(strictHits, selfDeclared.ID) != nil {
			t.Fatalf("strict mode let self-declared user+curated bypass: %+v err=%v", strictHits, err)
		}
		approvedStrict, err := strict.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: selfDeclared.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "approve-strict", ExpectedRevision: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		strictHits, err = strict.Search(sharedB, memory.SearchInput{Query: "strictuserrow", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		strictHit := findSearchID(strictHits, selfDeclared.ID)
		if strictHit == nil || strictHit.Observation.SourceKind != memory.SourceUser ||
			strictHit.Observation.VerificationStatus != memory.VerificationStatusApproved {
			t.Fatalf("strict approved user row missing/source altered: %+v err=%v", strictHit, err)
		}
		_ = approvedStrict

		// Content-hash mismatch invalidates the approval without reopening legacy.
		mutable := save(svc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "mutable verified row",
			Content: "mutablehashrow original body", Type: memory.TypePattern, Importance: 6,
		})
		firstApprove, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: mutable.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "approve-mutable", ExpectedRevision: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET content=?, content_hash=? WHERE id=?`,
			"mutablehashrow changed body", "changed-content-hash", mutable.ID); err != nil {
			t.Fatal(err)
		}
		staleHits, err := svc.Search(sharedB, memory.SearchInput{Query: "mutablehashrow", Limit: 10})
		if err != nil || findSearchID(staleHits, mutable.ID) != nil {
			t.Fatalf("hash-changed approval still shared: %+v err=%v", staleHits, err)
		}
		staleView, err := db.Observations().(memory.UntrackedGetter).GetUntracked(ctx, mutable.ID)
		if err != nil || staleView.VerificationStatus != memory.VerificationStatusStale || staleView.VerifiedBy != "" {
			t.Fatalf("stale verification status wrong: %+v err=%v", staleView, err)
		}
		_ = firstApprove

		// Supersession and expiration stop sharing the old approved version.
		old := save(svc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "superseded verified",
			Content: "supersededverifiedtoken old", Type: memory.TypePattern, Importance: 6,
		})
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: old.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "approve-old", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "superseded new",
			Content: "supersededverifiedtoken new", Type: memory.TypePattern, Importance: 6,
			ReplacesID: old.ID,
		}); err != nil {
			t.Fatal(err)
		}
		supHits, err := svc.Search(sharedB, memory.SearchInput{Query: "supersededverifiedtoken", Limit: 10})
		if err != nil || findSearchID(supHits, old.ID) != nil {
			t.Fatalf("superseded approved version still shared: %+v err=%v", supHits, err)
		}
		expiring := save(svc, ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "expiring verified",
			Content: "expiringverifiedtoken body", Type: memory.TypePattern, Importance: 6,
			TTLDays: 1,
		})
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: expiring.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "approve-expiring", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET expires_at=? WHERE id=?`, time.Now().UTC().Add(-time.Minute), expiring.ID); err != nil {
			t.Fatal(err)
		}
		expHits, err := svc.Search(sharedB, memory.SearchInput{Query: "expiringverifiedtoken", Limit: 10})
		if err != nil || findSearchID(expHits, expiring.ID) != nil {
			t.Fatalf("expired approved version still shared: %+v err=%v", expHits, err)
		}
	})
}

func TestDualVerificationAuthIdempotencyAndConcurrency(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := verificationService(db, false)
		reviewCtx := access.WithFixedScope(ctx, "reviewer", "proj")
		saved, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "verify concurrency",
			Content: "verifyconcurrency body", Type: memory.TypePattern, Importance: 6,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Disabled service refuses verification writes.
		disabled := memory.NewService(memory.Config{Store: db.Observations()})
		if _, err := disabled.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "disabled",
		}); !errors.Is(err, memory.ErrVerificationDisabled) {
			t.Fatalf("disabled verify err=%v", err)
		}
		// Reviewer identity from a request without a trusted host binding is denied.
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "unbound-reviewer",
		}); !errors.Is(err, memory.ErrVerificationUnauthorized) {
			t.Fatalf("unbound reviewer err=%v want unauthorized", err)
		}
		// Self-review is denied even when the author is listed as reviewer.
		selfSvc := memory.NewService(memory.Config{
			Store: db.Observations(),
			Verification: memory.VerificationConfig{
				Enabled: true, Reviewers: map[string][]string{"proj": {"bot-a", "reviewer"}},
			},
		})
		if _, err := selfSvc.VerifyObservation(access.WithFixedScope(ctx, "bot-a", "proj"), memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "bot-a",
			Decision: memory.VerificationApprove, EventKey: "self-review",
		}); !errors.Is(err, memory.ErrVerificationSelfReview) {
			t.Fatalf("self review err=%v", err)
		}
		// Unauthorized reviewer and cross-project attempts are denied.
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "bot-x",
			Decision: memory.VerificationApprove, EventKey: "unauthorized",
		}); !errors.Is(err, memory.ErrVerificationUnauthorized) {
			t.Fatalf("unauthorized reviewer err=%v", err)
		}
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "other", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "cross-project",
		}); !errors.Is(err, memory.ErrVerificationUnauthorized) {
			t.Fatalf("cross-project err=%v", err)
		}
		// Bound/fixed identity cannot be overridden by request reviewer_id.
		fixedOther := access.WithFixedScope(ctx, "bot-b", "proj")
		if _, err := svc.VerifyObservation(fixedOther, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "spoof",
		}); !errors.Is(err, memory.ErrVerificationUnauthorized) {
			t.Fatalf("spoofed reviewer err=%v", err)
		}

		// 32 concurrent expected_revision=0 writers: exactly one wins rev1.
		const writers = 32
		type result struct {
			res *memory.VerifyResult
			err error
		}
		results := make(chan result, writers)
		gate := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < writers; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-gate
				res, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
					ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
					Decision: memory.VerificationApprove, EventKey: fmt.Sprintf("race-%02d", i),
					ExpectedRevision: 0,
				})
				results <- result{res, err}
			}(i)
		}
		close(gate)
		wg.Wait()
		close(results)
		var winner *memory.VerifyResult
		conflicts := 0
		for r := range results {
			if r.err == nil {
				if winner != nil {
					t.Fatalf("more than one concurrent writer won: %+v and %+v", winner.Event, r.res.Event)
				}
				winner = r.res
				continue
			}
			if !errors.Is(r.err, memory.ErrVerificationConflict) || !errors.Is(r.err, memory.ErrConflict) {
				t.Fatalf("loser error=%v want verification+domain conflict", r.err)
			}
			conflicts++
		}
		if winner == nil || winner.Event.Revision != 1 || conflicts != writers-1 {
			t.Fatalf("race winner=%+v conflicts=%d", winner, conflicts)
		}
		events, err := svc.ListVerifications(ctx, saved.Observation.ID)
		if err != nil || len(events) != 1 || events[0].Revision != 1 {
			t.Fatalf("events after race=%+v err=%v", events, err)
		}

		// Same key + same payload replays the original event (even with the now
		// stale expected_revision=0); same key + different payload conflicts.
		replay, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: winner.Event.EventKey, ExpectedRevision: 0,
		})
		if err != nil || !replay.Replayed || replay.Event.ID != winner.Event.ID || replay.Event.Revision != 1 {
			t.Fatalf("replay=%+v err=%v", replay, err)
		}
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: winner.Event.EventKey,
			Reason: "different payload", ExpectedRevision: 0,
		}); !errors.Is(err, memory.ErrVerificationConflict) {
			t.Fatalf("same key different payload err=%v", err)
		}
		events, err = svc.ListVerifications(ctx, saved.Observation.ID)
		if err != nil || len(events) != 1 {
			t.Fatalf("event count changed after replay/conflict: %+v err=%v", events, err)
		}
		// New key with stale expected_revision conflicts; revoke at revision1 wins revision2.
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationRevoke, EventKey: "stale-rev", ExpectedRevision: 0,
		}); !errors.Is(err, memory.ErrVerificationConflict) {
			t.Fatalf("stale revision err=%v", err)
		}
		revoked, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationRevoke, EventKey: "rev-2", ExpectedRevision: 1,
		})
		if err != nil || revoked.Event.Revision != 2 || revoked.Replayed {
			t.Fatalf("revoke rev2=%+v err=%v", revoked, err)
		}
		events, err = svc.ListVerifications(ctx, saved.Observation.ID)
		if err != nil || len(events) != 2 || events[0].Revision != 1 || events[1].Revision != 2 {
			t.Fatalf("final event history=%+v err=%v", events, err)
		}
	})
}

func TestDualVerificationStrictLegacyPhasedAndTrustedConfirmation(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		legacySvc := verificationService(db, false)
		strictSvc := verificationService(db, true)
		sharedB := sharedContext(ctx, "bot-b", "proj")
		reviewCtx := access.WithFixedScope(ctx, "reviewer", "proj")
		save := func(s *memory.Service, in memory.SaveInput) *memory.Observation {
			t.Helper()
			res, err := s.Save(ctx, in)
			if err != nil {
				t.Fatalf("save: %v", err)
			}
			return res.Observation
		}
		searchHas := func(s *memory.Service, q, id string) bool {
			t.Helper()
			hits, err := s.Search(sharedB, memory.SearchInput{Query: q, Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			return findSearchID(hits, id) != nil
		}
		// Saved under the non-strict legacy policy: server records this trusted
		// legacy eligibility marker. Turning strict on must retain it for phased
		// re-review, including after reopening the database.
		legacy := save(legacySvc, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "legacy phased rule",
			Content: "legacyphasedtoken body", Type: memory.TypeConvention,
			Importance: 7, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if !searchHas(strictSvc, "legacyphasedtoken", legacy.ID) {
			t.Fatal("strict mode dropped compliant legacy baseline share")
		}
		_ = b.open()
		// A fresh strict service over the same DB still sees the marker.
		if !searchHas(verificationService(db, true), "legacyphasedtoken", legacy.ID) {
			t.Fatal("legacy baseline did not survive service re-creation")
		}

		// A new row added while strict is on must not self-declare into the
		// legacy baseline; it needs a trusted host-bound approval event.
		freshStrict := save(strictSvc, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "strict new rule",
			Content: "strictnewtoken body", Type: memory.TypeConvention,
			Importance: 7, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if searchHas(strictSvc, "strictnewtoken", freshStrict.ID) {
			t.Fatal("new strict row bypassed verification")
		}
		if _, err := strictSvc.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: freshStrict.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: "strict-new-unbound", ExpectedRevision: 0,
		}); !errors.Is(err, memory.ErrVerificationUnauthorized) {
			t.Fatalf("unbound approve err=%v want unauthorized", err)
		}
		approved, err := strictSvc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: freshStrict.ID, Project: "proj",
			Decision: memory.VerificationApprove, EventKey: "strict-new-host", ExpectedRevision: 0,
		})
		if err != nil || !approved.Event.Trusted {
			t.Fatalf("trusted host confirmation=%+v err=%v", approved, err)
		}
		if !searchHas(strictSvc, "strictnewtoken", freshStrict.ID) {
			t.Fatal("trusted host confirmation did not directly authorize strict row")
		}

		// Material modification of a legacy row (content hash changed) no
		// longer matches its legacy marker.
		mutated := save(legacySvc, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "legacy mutated rule",
			Content: "legacymutated old", Type: memory.TypePattern,
			Importance: 6, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if !searchHas(strictSvc, "legacymutated", mutated.ID) {
			t.Fatal("legacy mutated baseline missing before change")
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET content=?, content_hash=? WHERE id=?`,
			"legacymutated new", "new-content-hash", mutated.ID); err != nil {
			t.Fatal(err)
		}
		if searchHas(strictSvc, "legacymutated", mutated.ID) {
			t.Fatal("materially modified legacy row kept sharing without verification")
		}

		// Rejecting legacy and revoking approved rows must remain blocked in
		// strict, legacy-compatible, and rolled-back (feature disabled) services,
		// including after reopen.
		if _, err := strictSvc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: legacy.ID, Project: "proj",
			Decision: memory.VerificationReject, EventKey: "strict-legacy-reject", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := strictSvc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: freshStrict.ID, Project: "proj",
			Decision: memory.VerificationRevoke, EventKey: "strict-new-revoke", ExpectedRevision: 1,
		}); err != nil {
			t.Fatal(err)
		}
		disabled := memory.NewService(memory.Config{Store: db.Observations()})
		for _, s := range []*memory.Service{strictSvc, legacySvc, disabled} {
			if searchHas(s, "legacyphasedtoken", legacy.ID) {
				t.Fatal("rejected legacy row reopened after switch/rollback")
			}
			if searchHas(s, "strictnewtoken", freshStrict.ID) {
				t.Fatal("revoked row reopened after switch/rollback")
			}
		}
	})
}

func TestDualVerificationLegacyEmptyContentHashBackfillAndConflict(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := verificationService(db, false)
		reviewCtx := access.WithFixedScope(ctx, "reviewer", "proj")
		mk := func(decision memory.VerificationDecision, token string) *memory.Observation {
			t.Helper()
			res, err := svc.Save(ctx, memory.SaveInput{
				AgentID: "bot-a", Project: "proj", Title: token + " title",
				Content: token + " legacy body", Type: memory.TypePattern,
				Importance: 6, Rationale: "reason-" + token, Structured: `{"k":"` + token + `"}`,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET content_hash=NULL WHERE id=?`, res.Observation.ID); err != nil {
				t.Fatal(err)
			}
			out, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
				ObservationID: res.Observation.ID, Project: "proj",
				Decision: decision, EventKey: "empty-hash-" + token, ExpectedRevision: 0,
			})
			if err != nil {
				t.Fatalf("verify %s legacy empty-hash row: %v", decision, err)
			}
			want := memory.ContentHash(res.Observation.Type, res.Observation.Title, res.Observation.Content, res.Observation.Rationale, res.Observation.Structured)
			if out.Event.ContentHash != want || !out.Event.Trusted {
				t.Fatalf("event content_hash=%q want %q trusted=%v", out.Event.ContentHash, want, out.Event.Trusted)
			}
			var stored string
			if err := db.sql.QueryRowContext(ctx, `SELECT COALESCE(content_hash,'') FROM observations WHERE id=?`, res.Observation.ID).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != want {
				t.Fatalf("backfilled column=%q want %q", stored, want)
			}
			return res.Observation
		}
		approved := mk(memory.VerificationApprove, "approve")
		rejected := mk(memory.VerificationReject, "reject")
		revoked := mk(memory.VerificationRevoke, "revoke")
		for id, want := range map[string]string{
			approved.ID: memory.VerificationStatusApproved,
			rejected.ID: memory.VerificationStatusRejected,
			revoked.ID:  memory.VerificationStatusRevoked,
		} {
			got, err := db.Observations().(memory.UntrackedGetter).GetUntracked(ctx, id)
			if err != nil || got.VerificationStatus != want {
				t.Fatalf("status for %s=%q err=%v want %q", id, got.VerificationStatus, err, want)
			}
		}

		// Concurrent content change between reading and the verification
		// transaction must conflict instead of blessing stale content; a fresh
		// read then backfills the new hash.
		race, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "race hash title",
			Content: "race-hash old", Type: memory.TypePattern, Importance: 6,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET content_hash=NULL WHERE id=?`, race.Observation.ID); err != nil {
			t.Fatal(err)
		}
		oldHash := memory.ContentHash(race.Observation.Type, race.Observation.Title, "race-hash old", "", "")
		if _, err := db.sql.ExecContext(ctx, `UPDATE observations SET content=? WHERE id=?`, "race-hash changed concurrently", race.Observation.ID); err != nil {
			t.Fatal(err)
		}
		store := db.Observations().(memory.VerificationStore)
		if _, _, err := store.RecordVerification(ctx, memory.VerificationRecord{
			ObservationID: race.Observation.ID, Project: "proj", AuthorID: "bot-a",
			ReviewerID: "reviewer", ContentHash: oldHash, Decision: memory.VerificationApprove,
			EventKey: "race-conflict", PayloadHash: "payload", Trusted: true, ExpectedRevision: 0,
		}); !errors.Is(err, memory.ErrVerificationConflict) {
			t.Fatalf("stale content_hash conflict err=%v want verification conflict", err)
		}
		var unbackfilled string
		if err := db.sql.QueryRowContext(ctx, `SELECT COALESCE(content_hash,'') FROM observations WHERE id=?`, race.Observation.ID).Scan(&unbackfilled); err != nil || unbackfilled != "" {
			t.Fatalf("conflicting verification mutated content_hash=%q err=%v", unbackfilled, err)
		}
		if out, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: race.Observation.ID, Project: "proj",
			Decision: memory.VerificationApprove, EventKey: "race-retry", ExpectedRevision: 0,
		}); err != nil || out.VerificationStatus != memory.VerificationStatusApproved {
			t.Fatalf("fresh retry after changed content=%+v err=%v", out, err)
		}
	})
}

func TestDualVerificationDeleteRecreateKeepsHistoryBlocks(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := verificationService(db, false)
		strictSvc := verificationService(db, true)
		sharedB := sharedContext(ctx, "bot-b", "proj")
		reviewCtx := access.WithFixedScope(ctx, "reviewer", "proj")
		searchHas := func(s *memory.Service, q, id string) bool {
			t.Helper()
			hits, err := s.Search(sharedB, memory.SearchInput{Query: q, Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			return findSearchID(hits, id) != nil
		}
		legacy, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "delete legacy reject",
			Content: "deletelegacyreject token", Type: memory.TypeConvention, Importance: 7,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
		})
		if err != nil {
			t.Fatal(err)
		}
		legacyObs := *legacy.Observation
		inference, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "delete inference revoked",
			Content: "deleteinferencerevoked token", Type: memory.TypePattern, Importance: 7,
		})
		if err != nil {
			t.Fatal(err)
		}
		inferenceObs := *inference.Observation
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: legacyObs.ID, Project: "proj",
			Decision: memory.VerificationReject, EventKey: "delete-reject", ExpectedRevision: 0,
		}); err != nil {
			t.Fatal(err)
		}
		approve, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: inferenceObs.ID, Project: "proj",
			Decision: memory.VerificationApprove, EventKey: "delete-approve", ExpectedRevision: 0,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: inferenceObs.ID, Project: "proj",
			Decision: memory.VerificationRevoke, EventKey: "delete-revoke", ExpectedRevision: approve.Event.Revision,
		}); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{legacyObs.ID, inferenceObs.ID} {
			if err := db.Observations().Delete(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		events, err := svc.ExportVerificationEvents(ctx)
		if err != nil || len(events) != 3 {
			t.Fatalf("verification history lost on delete: events=%+v err=%v", events, err)
		}
		var legacyGrant int
		if err := db.sql.QueryRowContext(ctx, `SELECT count(*) FROM observation_verification_legacy WHERE observation_id IN (?,?)`, legacyObs.ID, inferenceObs.ID).Scan(&legacyGrant); err != nil || legacyGrant != 0 {
			t.Fatalf("legacy grants=%d err=%v want 0 after delete", legacyGrant, err)
		}
		// Recreate the deleted IDs with identical content: history must persist
		// (no cascade deletion) and keep both records blocked.
		if added, err := svc.Restore(ctx, &legacyObs); err != nil || !added {
			t.Fatalf("restore legacy: added=%v err=%v", added, err)
		}
		if added, err := svc.Restore(ctx, &inferenceObs); err != nil || !added {
			t.Fatalf("restore inference: added=%v err=%v", added, err)
		}
		disabled := memory.NewService(memory.Config{Store: db.Observations()})
		for _, s := range []*memory.Service{svc, strictSvc, disabled} {
			if searchHas(s, "deletelegacyreject", legacyObs.ID) {
				t.Fatal("rejected deleted/recreated record reopened")
			}
			if searchHas(s, "deleteinferencerevoked", inferenceObs.ID) {
				t.Fatal("revoked deleted/recreated record reopened")
			}
		}
		legacyEvents, err := svc.ListVerifications(ctx, legacyObs.ID)
		if err != nil || len(legacyEvents) != 1 || legacyEvents[0].Decision != memory.VerificationReject {
			t.Fatalf("legacy events after recreate=%+v err=%v", legacyEvents, err)
		}
		inferenceEvents, err := svc.ListVerifications(ctx, inferenceObs.ID)
		if err != nil || len(inferenceEvents) != 2 || inferenceEvents[1].Decision != memory.VerificationRevoke {
			t.Fatalf("inference events after recreate=%+v err=%v", inferenceEvents, err)
		}
	})
}

func TestDualVerificationSnapshotHistoryRestoreUntrustedAndConflict(t *testing.T) {
	b := newDualBackend(t)
	t.Run(b.name(), func(t *testing.T) {
		ctx := context.Background()
		db := b.open()
		svc := verificationService(db, false)
		strictSvc := verificationService(db, true)
		sharedB := sharedContext(ctx, "bot-b", "proj")
		reviewCtx := access.WithFixedScope(ctx, "reviewer", "proj")
		searchHas := func(s *memory.Service, q, id string) bool {
			t.Helper()
			hits, err := s.Search(sharedB, memory.SearchInput{Query: q, Limit: 20})
			if err != nil {
				t.Fatal(err)
			}
			return findSearchID(hits, id) != nil
		}
		row, err := svc.Save(ctx, memory.SaveInput{
			AgentID: "bot-a", Project: "proj", Title: "snapshot imported approve",
			Content: "snapshotimport token", Type: memory.TypePattern, Importance: 7,
		})
		if err != nil {
			t.Fatal(err)
		}
		id := row.Observation.ID
		// Restoring a snapshot approval event always lands untrusted, on both
		// backends, even if the snapshot JSON claimed trusted=true.
		imported := memory.VerificationEvent{
			ID: "snapshot-event-1", ObservationID: id, Project: "proj",
			AuthorID: "bot-a", ReviewerID: "reviewer", ContentHash: row.Observation.ContentHash,
			Decision: memory.VerificationApprove, EventKey: "snapshot-import-approve",
			PayloadHash: "snapshot-payload", Trusted: true, Revision: 1,
			CreatedAt: time.Now().UTC().Truncate(time.Microsecond),
		}
		if n, err := svc.RestoreVerificationEvents(ctx, []memory.VerificationEvent{imported}); err != nil || n != 1 {
			t.Fatalf("restore verification event n=%d err=%v", n, err)
		}
		if n, err := svc.RestoreVerificationEvents(ctx, []memory.VerificationEvent{imported}); err != nil || n != 0 {
			t.Fatalf("repeat restore verification event n=%d err=%v", n, err)
		}
		events, err := svc.ListVerifications(ctx, id)
		if err != nil || len(events) != 1 || events[0].Trusted {
			t.Fatalf("imported event trusted flag not cleared: %+v err=%v", events, err)
		}
		for _, s := range []*memory.Service{svc, strictSvc} {
			if searchHas(s, "snapshotimport", id) {
				t.Fatal("untrusted imported approval self-granted sharing")
			}
		}
		// Payload/history identity conflicts are rejected rather than overwritten.
		conflict := imported
		conflict.Decision = memory.VerificationRevoke
		if _, err := svc.RestoreVerificationEvents(ctx, []memory.VerificationEvent{conflict}); !errors.Is(err, memory.ErrVerificationConflict) {
			t.Fatalf("conflicting snapshot event err=%v want verification conflict", err)
		}
		// A local trusted host-bound approval after the imported audit row
		// becomes revision 2 and directly authorizes sharing.
		approved, err := strictSvc.VerifyObservation(reviewCtx, memory.VerifyInput{
			ObservationID: id, Project: "proj", Decision: memory.VerificationApprove,
			EventKey: "local-trusted-approve", ExpectedRevision: 1,
		})
		if err != nil || approved.Event.Revision != 2 || !approved.Event.Trusted {
			t.Fatalf("local approval after imported event=%+v err=%v", approved, err)
		}
		if !searchHas(strictSvc, "snapshotimport", id) {
			t.Fatal("local trusted approval did not authorize sharing")
		}
		exported, err := svc.ExportVerificationEvents(ctx)
		if err != nil || len(exported) != 2 {
			t.Fatalf("exported verification history=%+v err=%v", exported, err)
		}
	})
}
