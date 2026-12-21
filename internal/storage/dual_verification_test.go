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
		if findSearchID(strictHits, inference.ID) != nil || findSearchID(strictHits, userCurated.ID) != nil {
			t.Fatalf("strict mode leaked unverified rows: %+v", strictHits)
		}

		// Approve the agent_inference/curated row through the independent entry.
		approved, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		revokePeer, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		rev, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		rejected, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		approvedStrict, err := strict.VerifyObservation(ctx, memory.VerifyInput{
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
		firstApprove, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		// Self-review is denied even when the author is listed as reviewer.
		selfSvc := memory.NewService(memory.Config{
			Store: db.Observations(),
			Verification: memory.VerificationConfig{
				Enabled: true, Reviewers: map[string][]string{"proj": {"bot-a", "reviewer"}},
			},
		})
		if _, err := selfSvc.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "bot-a",
			Decision: memory.VerificationApprove, EventKey: "self-review",
		}); !errors.Is(err, memory.ErrVerificationSelfReview) {
			t.Fatalf("self review err=%v", err)
		}
		// Unauthorized reviewer and cross-project attempts are denied.
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "bot-x",
			Decision: memory.VerificationApprove, EventKey: "unauthorized",
		}); !errors.Is(err, memory.ErrVerificationUnauthorized) {
			t.Fatalf("unauthorized reviewer err=%v", err)
		}
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
				res, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		replay, err := svc.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationApprove, EventKey: winner.Event.EventKey, ExpectedRevision: 0,
		})
		if err != nil || !replay.Replayed || replay.Event.ID != winner.Event.ID || replay.Event.Revision != 1 {
			t.Fatalf("replay=%+v err=%v", replay, err)
		}
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
		if _, err := svc.VerifyObservation(ctx, memory.VerifyInput{
			ObservationID: saved.Observation.ID, Project: "proj", ReviewerID: "reviewer",
			Decision: memory.VerificationRevoke, EventKey: "stale-rev", ExpectedRevision: 0,
		}); !errors.Is(err, memory.ErrVerificationConflict) {
			t.Fatalf("stale revision err=%v", err)
		}
		revoked, err := svc.VerifyObservation(ctx, memory.VerifyInput{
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
