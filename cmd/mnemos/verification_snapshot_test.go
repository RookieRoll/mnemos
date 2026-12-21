package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func TestVerificationExportImportPreservesDenialsWithoutSelfGrant(t *testing.T) {
	dir := t.TempDir()
	srcDB := filepath.Join(dir, "source.db")
	dstDB := filepath.Join(dir, "dest.db")
	dump := filepath.Join(dir, "snapshot.json")
	srcBody := fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n[verification]\nenabled = true\n[verification.reviewers]\nproj = [\"reviewer\"]\n", srcDB)
	_, srcCtx := selectedConfig(t, srcBody)
	src, err := loadDeps(srcCtx)
	if err != nil {
		t.Fatal(err)
	}
	save := func(in memory.SaveInput) string {
		t.Helper()
		res, err := src.mem.Save(srcCtx, in)
		if err != nil {
			t.Fatal(err)
		}
		return res.Observation.ID
	}
	legacyID := save(memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "legacy snapshot row", Content: "legacysnap token", Type: memory.TypeConvention, Importance: 7, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
	approvedID := save(memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "approved snapshot row", Content: "approvedsnap token", Type: memory.TypePattern, Importance: 7})
	revokedID := save(memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "revoked snapshot row", Content: "revokedsnap token", Type: memory.TypePattern, Importance: 7})
	rejectedID := save(memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "rejected snapshot row", Content: "rejectedsnap token", Type: memory.TypeConvention, Importance: 7, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
	reviewCtx := access.WithFixedScope(context.Background(), "reviewer", "proj")
	approve, err := src.mem.VerifyObservation(reviewCtx, memory.VerifyInput{ObservationID: approvedID, Project: "proj", Decision: memory.VerificationApprove, EventKey: "snap-approve", ExpectedRevision: 0})
	if err != nil {
		t.Fatal(err)
	}
	approveRev, err := src.mem.VerifyObservation(reviewCtx, memory.VerifyInput{ObservationID: revokedID, Project: "proj", Decision: memory.VerificationApprove, EventKey: "snap-approve-revoked", ExpectedRevision: 0})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := src.mem.VerifyObservation(reviewCtx, memory.VerifyInput{ObservationID: revokedID, Project: "proj", Decision: memory.VerificationRevoke, EventKey: "snap-revoke", ExpectedRevision: approveRev.Event.Revision}); err != nil {
		t.Fatal(err)
	}
	if _, err := src.mem.VerifyObservation(reviewCtx, memory.VerifyInput{ObservationID: rejectedID, Project: "proj", Decision: memory.VerificationReject, EventKey: "snap-reject", ExpectedRevision: 0}); err != nil {
		t.Fatal(err)
	}
	_ = approve
	src.close()
	if err := runExport(srcCtx, []string{dump}); err != nil {
		t.Fatalf("export: %v", err)
	}
	var exported snapshot
	raw, err := os.ReadFile(dump)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &exported); err != nil {
		t.Fatal(err)
	}
	if exported.SchemaVersion != 2 || len(exported.Verifications) != 4 {
		t.Fatalf("snapshot schema=%d verification_events=%d want 2/4", exported.SchemaVersion, len(exported.Verifications))
	}
	// Legacy eligibility markers are server policy state, never exported.
	if string(raw) == "" || len(exported.Observations) != 4 {
		t.Fatalf("unexpected exported snapshot: obs=%d", len(exported.Observations))
	}

	dstBody := fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n[verification]\nenabled = true\nrequire_for_new_sharing = true\n[verification.reviewers]\nproj = [\"reviewer\"]\n", dstDB)
	_, dstCtx := selectedConfig(t, dstBody)
	dst, err := loadDeps(dstCtx)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a real restore into the destination database through the CLI
	// path while that database's strict service exists (restore must not
	// create legacy grants from imported rows).
	captureStdout(t, func() {
		if err := runImport(dstCtx, []string{dump}); err != nil {
			t.Fatalf("import: %v", err)
		}
	})
	// Re-import is idempotent for history as well as observations.
	captureStdout(t, func() {
		if err := runImport(dstCtx, []string{dump}); err != nil {
			t.Fatalf("repeat import: %v", err)
		}
	})
	events, err := dst.mem.ExportVerificationEvents(dstCtx)
	if err != nil || len(events) != 4 {
		t.Fatalf("imported verification events=%d err=%v want 4", len(events), err)
	}
	for _, ev := range events {
		if ev.Trusted {
			t.Fatalf("imported event self-granted trusted authority: %+v", ev)
		}
	}
	shared := access.WithSharedProjectRead(access.WithFixedScope(context.Background(), "bot-b", "proj"))
	disabled := memory.NewService(memory.Config{Store: dst.db.Observations()})
	searchHas := func(s *memory.Service, q, id string) bool {
		t.Helper()
		hits, err := s.Search(shared, memory.SearchInput{Query: q, Limit: 20})
		if err != nil {
			t.Fatal(err)
		}
		for i := range hits {
			if hits[i].Observation.ID == id {
				return true
			}
		}
		return false
	}
	// Strict mode: no legacy grant from import, and imported approve is
	// untrusted audit history; revoked/rejected stay blocked.
	for _, tc := range []struct{ q, id string }{
		{"legacysnap", legacyID}, {"approvedsnap", approvedID}, {"revokedsnap", revokedID}, {"rejectedsnap", rejectedID},
	} {
		if searchHas(dst.mem, tc.q, tc.id) {
			t.Fatalf("strict destination shared imported row %s", tc.id)
		}
	}
	// Even with strict rolled back/feature disabled, revoked/rejected history
	// persists and blocks; only compliant legacy fallback remains compatible.
	for _, tc := range []struct{ q, id string }{
		{"revokedsnap", revokedID}, {"rejectedsnap", rejectedID},
	} {
		if searchHas(disabled, tc.q, tc.id) {
			t.Fatalf("disabled destination reopened denied row %s", tc.id)
		}
	}
	if !searchHas(disabled, "legacysnap", legacyID) {
		t.Fatal("old legacy row compatibility lost after import")
	}
	// Old snapshots omit verifications and may carry observation status field
	// text; import must accept them and must not turn those fields into trusted
	// approval under strict mode.
	oldSnap := map[string]any{
		"schema_version": 2,
		"observations": []map[string]any{{
			"ID": "old-snapshot-row", "AgentID": "bot-a", "Project": "proj",
			"Title": "old snapshot row", "Content": "oldsnap token", "Type": "pattern",
			"Importance": 6, "SourceKind": "user", "TrustTier": "curated",
			"VerificationStatus": "approved", "VerifiedBy": "reviewer", "VerificationRevision": 1,
		}},
	}
	oldPath := writeEvolutionSnapshot(t, &snapshot{})
	oldBytes, _ := json.Marshal(oldSnap)
	if err := os.WriteFile(oldPath, oldBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	captureStdout(t, func() {
		if err := runImport(dstCtx, []string{oldPath}); err != nil {
			t.Fatalf("old snapshot import: %v", err)
		}
	})
	oldID := "old-snapshot-row"
	if searchHas(dst.mem, "oldsnap", oldID) {
		t.Fatal("old snapshot forged verification fields or legacy grant bypassed strict mode")
	}
	dst.close()
	// Reopen destination and verify history persistence across restart.
	reopened, err := loadDeps(dstCtx)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	if ev, err := reopened.mem.ListVerifications(dstCtx, revokedID); err != nil || len(ev) != 2 || ev[1].Decision != memory.VerificationRevoke {
		t.Fatalf("revoked history after reopen=%+v err=%v", ev, err)
	}
	if searchHas(reopened.mem, "revokedsnap", revokedID) || searchHas(reopened.mem, "rejectedsnap", rejectedID) {
		t.Fatal("denied history did not survive reopen")
	}
}

// TestImportVerificationConflictRollsBackObservations ensures observation
// records and verification history are restored in one transaction: an event
// conflict or invalid event must not leave imported rows visible (even with
// strict sharing off) or let a failed import revive revoked history.
func TestImportVerificationConflictRollsBackObservations(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "atomic-import.db")
	body := fmt.Sprintf("[storage]\npath = %q\n[embedding]\nprovider = \"none\"\n", dbPath)
	_, ctx := selectedConfig(t, body)
	d, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	// Pre-seed a non-observation verification conflict row (table is append-only
	// history and has no foreign key).
	if _, err := d.db.SQL().ExecContext(ctx,
		`INSERT INTO observation_verifications(id,observation_id,project,author_id,reviewer_id,content_hash,decision,reason,evidence_ref,event_key,payload_hash,trusted,created_at,revision)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		"evt-import-conflict", "existing-row", "proj", "bot-a", "reviewer", "existing-hash",
		"reject", "existing deny", "", "existing-key", "existing-payload", 0, now, 1); err != nil {
		t.Fatalf("seed existing verification history: %v", err)
	}
	d.close()

	obs := memory.Observation{
		ID: "import-atomic-row", AgentID: "bot-a", Project: "proj", Title: "import atomic",
		Content: "import atomic body", Type: memory.TypePattern, Importance: 5,
		CreatedAt: now, ValidFrom: now, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
	}
	conflicting := memory.VerificationEvent{
		ID: "evt-import-conflict", ObservationID: obs.ID, Project: "proj", AuthorID: "bot-a",
		ReviewerID: "reviewer", ContentHash: "new-hash", Decision: memory.VerificationReject,
		EventKey: "new-key", PayloadHash: "new-payload", Trusted: true, CreatedAt: now, Revision: 1,
	}
	snap := snapshot{SchemaVersion: 2, Observations: []memory.Observation{obs}, Verifications: []memory.VerificationEvent{conflicting}}
	if err := runImport(ctx, []string{writeEvolutionSnapshot(t, &snap)}); err == nil {
		t.Fatal("conflicting verification history import succeeded")
	}
	reopened, err := loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var count int
	if err := reopened.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE id=?`, obs.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed import left observation rows=%d err=%v", count, err)
	}
	var trusted int
	var observationID string
	if err := reopened.db.SQL().QueryRowContext(ctx, `SELECT observation_id,trusted FROM observation_verifications WHERE id=?`, "evt-import-conflict").Scan(&observationID, &trusted); err != nil || observationID != "existing-row" || trusted != 0 {
		t.Fatalf("conflicting import mutated existing history: observation=%q trusted=%d err=%v", observationID, trusted, err)
	}
	reopened.close()

	// Event-key conflict discovered only after the observation insert (same
	// project/reviewer/key with a different event identity) also rolls the
	// whole observation/event transaction back.
	invalidObs := obs
	invalidObs.ID = "import-invalid-row"
	invalid := memory.VerificationEvent{
		ID: "evt-import-key-conflict", ObservationID: invalidObs.ID, Project: "proj", AuthorID: "bot-a",
		ReviewerID: "reviewer", ContentHash: "hash", Decision: memory.VerificationRevoke,
		EventKey: "existing-key", PayloadHash: "payload", Trusted: true, CreatedAt: now, Revision: 1,
	}
	invalidSnap := snapshot{SchemaVersion: 2, Observations: []memory.Observation{invalidObs}, Verifications: []memory.VerificationEvent{invalid}}
	if err := runImport(ctx, []string{writeEvolutionSnapshot(t, &invalidSnap)}); err == nil {
		t.Fatal("conflicting snapshot verification event import succeeded")
	}
	reopened, err = loadDeps(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.close()
	if err := reopened.db.SQL().QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE id=?`, invalidObs.ID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("conflicting import left observation rows=%d err=%v", count, err)
	}
}
