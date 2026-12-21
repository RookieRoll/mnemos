package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func writeObservationTx(ctx context.Context, tx *sql.Tx, d *dbHandle, o *memory.Observation) error {
	if o.AgentID == "" {
		o.AgentID = "default"
	}
	if o.SourceKind == "" {
		o.SourceKind = memory.SourceUser
	}
	if o.TrustTier == "" {
		o.TrustTier = memory.TrustCurated
	}
	tags, err := json.Marshal(coalesceSliceStr(o.Tags))
	if err != nil {
		return fmt.Errorf("storage: encode tags: %w", err)
	}
	parents, err := json.Marshal(coalesceSliceStr(o.DerivedFrom))
	if err != nil {
		return fmt.Errorf("storage: encode parents: %w", err)
	}
	// Personal observations live only in personal_observations and its private
	// dependent tables; the shared observations table never carries them.
	if o.Scope == memory.ScopePersonal {
		return writePersonalObservationTx(ctx, tx, o)
	}
	// content_hash_normalized is the derived near-duplicate key. It is written
	// exactly as the memory layer computed it and never inferred here: an empty
	// value stays NULL, which is also what every pre-0012 row carries, so a
	// NULL never matches a near-duplicate probe.
	var personalCollision int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM personal_observations WHERE id = ?`, o.ID).Scan(&personalCollision); err != nil {
		return fmt.Errorf("storage: check observation ID namespace: %w", err)
	}
	if personalCollision > 0 {
		return fmt.Errorf("storage: observation ID collides with a personal record: %w", memory.ErrConflict)
	}
	scopeDB := memory.Scope(o.Scope).DBValue()
	_, err = tx.ExecContext(ctx, `INSERT INTO observations (`+obsColumns+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.ID, nullableStr(o.SessionID), o.AgentID, nullableStr(o.Project), o.Title, o.Content, string(o.Type), string(tags), o.Importance,
		o.AccessCount, nullableTime(o.LastAccessedAt), o.CreatedAt.UTC(), o.ValidFrom.UTC(), nullableTime(o.ValidUntil), nullableTime(o.InvalidatedAt), nullableTime(o.ExpiresAt), nullableStr(o.ContentHash), nullableStr(o.Structured), nullableStr(o.Rationale), encodeVector(o.Embedding), nullableStr(o.EmbeddingModel), nullableTime(o.LastExportedAt), string(o.SourceKind), string(o.TrustTier), string(parents), pinnedInt(o.Pinned), nullableStr(o.TopicKey), nullableStr(o.ContentHashNormalized), scopeDB)
	if err != nil {
		return fmt.Errorf("storage: insert observation version: %w", err)
	}
	return writeEvidenceTx(ctx, tx, o.ID, o.Evidence)
}

func writeEvidenceTx(ctx context.Context, tx *sql.Tx, id string, refs []memory.EvidenceReference) error {
	for _, ref := range refs {
		var checked any
		if ref.CheckedAt != nil {
			checked = ref.CheckedAt.UTC().Format(time.RFC3339Nano)
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO observation_evidence(observation_id,evidence_key,locator,relation,revision,selector,fingerprint,status,checked_at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(observation_id,evidence_key) DO NOTHING`, id, ref.Key, ref.Locator, ref.Relation, ref.Revision, ref.Selector, ref.Fingerprint, ref.Status, checked)
		if err != nil {
			return fmt.Errorf("storage: insert evidence: %w", err)
		}
	}
	return nil
}

func startEvolutionWrite(ctx context.Context, db *sql.DB) (*sql.Tx, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: begin evolution: %w", err)
	}
	// Open configures BEGIN IMMEDIATE for writable transactions. A deferred
	// BEGIN followed by a no-op UPDATE can still lose a schema/read-to-write
	// upgrade race; SQLITE_BUSY then bypasses the configured busy timeout.
	return tx, nil
}

func (s *obsStore) insertWithEvidence(ctx context.Context, o *memory.Observation) error {
	refs, err := memory.NormalizeEvidence(o.Evidence, true)
	if err != nil {
		return err
	}
	o.Evidence = refs
	topic, err := memory.NormalizeTopic(o.TopicKey)
	if err != nil {
		return err
	}
	o.TopicKey = topic
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := writeObservationTx(ctx, tx, s.db, o); err != nil {
		return err
	}
	if err := recordLegacyGrantTx(ctx, tx, o); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit observation: %w", err)
	}
	return nil
}

func normalizeRestoreOwner(o memory.Observation) (memory.Observation, error) {
	return memory.NormalizeRestoreObservation(o)
}

// sameOwnerIdentity is the restore identity check. It deliberately ignores
// content_hash_normalized: an older dump has no such field, and comparing it
// would make a faithful restore of pre-0012 data conflict with nothing. The
// derived key is carried through verbatim when present and never used to decide
// identity.
func sameOwnerIdentity(a, b memory.Observation) bool {
	// Old snapshots have no new metadata; skipping must not erase a later topic.
	if b.TopicKey == "" && len(b.Evidence) == 0 {
		b.TopicKey = a.TopicKey
	}
	return a.ID == b.ID && a.AgentID == b.AgentID && a.Project == b.Project && a.Scope == b.Scope && a.SessionID == b.SessionID && a.Title == b.Title && a.Content == b.Content && a.Type == b.Type && a.CreatedAt.Equal(b.CreatedAt) && a.ValidFrom.Equal(b.ValidFrom) && a.TopicKey == b.TopicKey && a.ContentHash == b.ContentHash && a.Rationale == b.Rationale && a.Structured == b.Structured && a.SourceKind == b.SourceKind && reflect.DeepEqual(coalesceSliceStr(a.Tags), coalesceSliceStr(b.Tags)) && reflect.DeepEqual(coalesceSliceStr(a.DerivedFrom), coalesceSliceStr(b.DerivedFrom))
}

func (s *obsStore) restoreWithEvidence(ctx context.Context, input *memory.Observation) (bool, error) {
	o, err := normalizeRestoreOwner(*input)
	if err != nil {
		return false, err
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	existing, err := scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+" WHERE id=? AND scope='project'", o.ID))
	inserted := false
	if err == nil {
		if !sameOwnerIdentity(*existing, o) {
			return false, fmt.Errorf("storage: restored owner %q differs: %w", o.ID, memory.ErrConflict)
		}
		if len(o.Evidence) > 0 && !sameEvidenceIdentity(existing.Evidence, o.Evidence) {
			return false, fmt.Errorf("storage: restored evidence identity differs: %w", memory.ErrConflict)
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		if err := writeObservationTx(ctx, tx, s.db, &o); err != nil {
			return false, err
		}
		inserted = true
	} else {
		return false, fmt.Errorf("storage: read restore owner: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("storage: commit restore owner: %w", err)
	}
	return inserted, nil
}

func sameEvidenceIdentity(a, b []memory.EvidenceReference) bool {
	if len(a) != len(b) {
		return false
	}
	keys := map[string]bool{}
	for _, r := range a {
		keys[r.Key] = true
	}
	for _, r := range b {
		if !keys[r.Key] {
			return false
		}
	}
	return true
}

// SaveEvolution atomically resolves scoped deduplication, replacement replay,
// evidence ownership, and lifecycle writes under a single SQLite reservation.
//
// Dedup runs in the order the design fixes: the exact content hash first, then
// the near-duplicate layers bounded by in.NearDupWindow (normalized content
// hash, then session and title). A near-duplicate hit bumps the survivor's
// access signal, retains the merged-away body verbatim in
// observation_near_dups, and returns the survivor — no second live row. A
// normalized-identical row outside the window is reported as a hint and the
// save inserts.
func (s *obsStore) SaveEvolution(ctx context.Context, in memory.EvolutionSave) (*memory.SaveResult, error) {
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if in.Event != nil {
		if in.Event.Domain == "" || in.Event.SubjectID == "" || in.Event.Key == "" || in.Event.PayloadHash == "" || (in.Event.ProjectID == "" && in.Event.Domain != "observation.personal.save") {
			return nil, fmt.Errorf("storage: invalid observation save event")
		}
		if err := lockScopedReceipt(ctx, tx, s.db, in.Event.Domain, in.Event.SubjectID, in.Event.ProjectID, in.Event.Key); err != nil {
			return nil, err
		}
		var priorHash, resultJSON string
		err := tx.QueryRowContext(ctx, `SELECT payload_hash,result_json FROM scoped_event_receipts WHERE domain=? AND subject_id=? AND project_id=? AND event_key=?`, in.Event.Domain, in.Event.SubjectID, in.Event.ProjectID, in.Event.Key).Scan(&priorHash, &resultJSON)
		if err == nil {
			if priorHash != in.Event.PayloadHash {
				return nil, fmt.Errorf("%w: %w", ErrScopedEventConflict, memory.ErrConflict)
			}
			var result memory.SaveResult
			if err := json.Unmarshal([]byte(resultJSON), &result); err != nil {
				return nil, fmt.Errorf("storage: decode observation save replay: %w", err)
			}
			// Replayed receipts must not re-expose a stale cross-author hint:
			// the referenced row may since have been demoted, invalidated,
			// expired or deleted. Same-author hints remain within the caller's
			// own visibility boundary.
			if result.Observation != nil && len(result.ConflictHints) > 0 {
				own := result.Observation.AgentID
				kept := make([]memory.ConflictHint, 0, len(result.ConflictHints))
				for _, h := range result.ConflictHints {
					if h.AgentID == own {
						kept = append(kept, h)
					}
				}
				if len(kept) == 0 {
					result.ConflictHints = nil
				} else {
					result.ConflictHints = kept
				}
			}
			if in.Event.Domain == "observation.personal.save" && result.Observation != nil && result.Observation.ID != "" {
				stored, loadErr := getPersonalObservation(ctx, tx, s.db, result.Observation.ID, in.Event.SubjectID)
				if loadErr != nil {
					return nil, loadErr
				}
				result.Observation = stored
			}
			result.Replayed = true
			return &result, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("storage: read observation save receipt: %w", err)
		}
	}
	o := in.Observation
	if o.Scope == memory.ScopePersonal {
		return s.savePersonalEvolutionTx(ctx, tx, in, o)
	}
	if err := lockObservationDedupScope(ctx, tx, s.db, o.AgentID, o.Project, o.TopicKey); err != nil {
		return nil, err
	}
	if in.ReplacesID != "" {
		if err := lockReplacementTarget(ctx, tx, s.db, in.ReplacesID); err != nil {
			return nil, err
		}
	}
	// A waiting save sampled Now before it acquired every write/dedup/target
	// lock. Once all locks are held, re-sample the same injectable clock so SQL
	// and Go exact, near-duplicate, replacement eligibility, expiry and window
	// decisions share the post-lock time, and bump/provenance/receipt updates
	// cannot move timestamps backwards behind a prior committer. The
	// observation's own lifecycle fields stay untouched.
	if in.Clock != nil {
		in.Now = in.Clock().UTC()
	}
	// nearDupHint is set when a normalized-identical observation exists outside
	// the merge window: the save still inserts, and the result names the
	// candidate without touching it.
	var nearDupHint string
	var conflictHints []memory.ConflictHint
	if in.ReplacesID != "" {
		rows, err := tx.QueryContext(ctx, "SELECT source_id,COALESCE(replacement_hash,'') FROM observation_links WHERE target_id=? AND link_type='supersedes'", in.ReplacesID)
		if err != nil {
			return nil, fmt.Errorf("storage: read successor: %w", err)
		}
		var successor, hash string
		count := 0
		for rows.Next() {
			if err := rows.Scan(&successor, &hash); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("storage: scan successor: %w", err)
			}
			count++
		}
		scanErr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("storage: scan successor: %w", scanErr)
		}
		if count > 0 {
			if count != 1 || hash == "" || hash != in.RequestHash {
				return nil, fmt.Errorf("storage: competing replacement: %w", memory.ErrConflict)
			}
			existing, err := scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+" WHERE id=? AND scope=? AND agent_id=? AND COALESCE(project,'')=?", successor, memory.Scope(o.Scope).DBValue(), o.AgentID, o.Project))
			if err != nil {
				return nil, fmt.Errorf("storage: read replay result: %w", err)
			}
			return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: existing, Deduped: true})
		}
		old, err := scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+" WHERE id=? AND scope=?", in.ReplacesID, memory.Scope(o.Scope).DBValue()))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("storage: replacement target unavailable: %w", memory.ErrConflict)
		}
		if err != nil {
			return nil, fmt.Errorf("storage: read target: %w", err)
		}
		if err := memory.ReplacementPolicy(o, old, in.Now, in.UnpinReplacement, in.TopicExplicit); err != nil {
			return nil, err
		}
	} else {
		rows, err := tx.QueryContext(ctx, s.db.selectObsSQL()+` WHERE agent_id=? AND COALESCE(project,'')=? AND scope=? AND content_hash=? AND COALESCE(topic_key,'')=? AND invalidated_at IS NULL AND (valid_until IS NULL OR valid_until>?) AND (expires_at IS NULL OR expires_at>?) ORDER BY created_at,id`, o.AgentID, o.Project, memory.Scope(o.Scope).DBValue(), o.ContentHash, o.TopicKey, in.Now, in.Now)
		if err != nil {
			return nil, fmt.Errorf("storage: read dedup candidates: %w", err)
		}
		candidates, scanErr := scanObsList(rows)
		_ = rows.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("storage: scan dedup candidates: %w", scanErr)
		}
		for _, existing := range candidates {
			from := (*time.Time)(nil)
			if in.ValidFromExplicit || !o.ValidFrom.Equal(o.CreatedAt) {
				from = &o.ValidFrom
			}
			if memory.SameSaveFactTime(existing, from, o.ValidUntil, in.Now) && sameEvidenceIdentity(existing.Evidence, o.Evidence) && existing.SourceKind == o.SourceKind && existing.TrustTier == o.TrustTier {
				if _, err := tx.ExecContext(ctx, "UPDATE observations SET access_count=access_count+1,last_accessed_at=? WHERE id=?", in.Now, existing.ID); err != nil {
					return nil, fmt.Errorf("storage: bump dedup access: %w", err)
				}
				if err := writeCuesTx(ctx, tx, s.db, existing.ID, in.Cues, in.Now); err != nil {
					return nil, err
				}
				return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: &existing, Deduped: true})
			}
		}
		// Near-duplicate layers, in design order and only after the exact hash
		// missed. Lookup, merge, and commit stay in this transaction: a fold is
		// one write decision, never a read here and an insert there.
		if hit, err := resolveNearDupTx(ctx, tx, s.db, o, in.NearDupWindow, in.Now); err != nil {
			return nil, err
		} else if hit != nil {
			merge, err := foldNearDupTx(ctx, tx, hit.survivor.ID, o, hit.reason, in.Now)
			if err != nil {
				return nil, err
			}
			if err := writeCuesTx(ctx, tx, s.db, hit.survivor.ID, in.Cues, in.Now); err != nil {
				return nil, err
			}
			return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: hit.survivor, Deduped: true, NearDup: merge})
		}
		// Miss path only: report a normalized-identical row outside the window
		// as a hint. The save below still inserts; nothing is merged.
		hint, err := nearDupOutsideWindowTx(ctx, tx, s.db, o, in.NearDupWindow, in.Now)
		if err != nil {
			return nil, err
		}
		if hint != nil {
			nearDupHint = hint.ID
		}
		conflictHints, err = listConflictHintsTx(ctx, tx, s.db, o, in.Now)
		if err != nil {
			return nil, err
		}
	}
	if err := writeObservationTx(ctx, tx, s.db, o); err != nil {
		return nil, err
	}
	if err := recordLegacyGrantTx(ctx, tx, o); err != nil {
		return nil, err
	}
	if err := writeCuesTx(ctx, tx, s.db, o.ID, in.Cues, in.Now); err != nil {
		return nil, err
	}
	if in.ReplacesID != "" {
		if err := linkAndInvalidateTx(ctx, tx, o.ID, in.ReplacesID, in.Now, o.ValidFrom, in.RequestHash, false); err != nil {
			return nil, err
		}
	}
	return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: o, NearDupHint: nearDupHint, ConflictHints: conflictHints})
}

// savePersonalEvolutionTx handles the private observation domain without
// touching any shared observation/evidence/cue/link table. Near-duplicate
// folding and conflict hints are intentionally disabled for personal rows.
func (s *obsStore) savePersonalEvolutionTx(ctx context.Context, tx *sql.Tx, in memory.EvolutionSave, o *memory.Observation) (*memory.SaveResult, error) {
	if o.Scope != memory.ScopePersonal || o.Project != "" || o.SessionID != "" {
		return nil, fmt.Errorf("storage: personal save requires no project or session: %w", access.ErrDenied)
	}
	if err := lockObservationDedupScope(ctx, tx, s.db, o.AgentID, "", o.TopicKey); err != nil {
		return nil, err
	}
	if in.ReplacesID != "" {
		if err := lockReplacementTarget(ctx, tx, s.db, in.ReplacesID); err != nil {
			return nil, err
		}
	}
	if in.Clock != nil {
		in.Now = in.Clock().UTC()
	}
	if in.ReplacesID != "" {
		rows, err := tx.QueryContext(ctx, `SELECT source_id,COALESCE(replacement_hash,'') FROM personal_observation_links WHERE target_id=? AND link_type='supersedes'`, in.ReplacesID)
		if err != nil {
			return nil, fmt.Errorf("storage: read personal successor: %w", err)
		}
		var successor, hash string
		count := 0
		for rows.Next() {
			if err := rows.Scan(&successor, &hash); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("storage: scan personal successor: %w", err)
			}
			count++
		}
		scanErr := rows.Err()
		_ = rows.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("storage: read personal successor: %w", scanErr)
		}
		if count > 0 {
			if count != 1 || hash == "" || hash != in.RequestHash {
				return nil, fmt.Errorf("storage: competing personal replacement: %w", memory.ErrConflict)
			}
			existing, err := getPersonalObservation(ctx, tx, s.db, successor, o.AgentID)
			if err != nil {
				return nil, fmt.Errorf("storage: read personal replay result: %w", err)
			}
			return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: existing, Deduped: true})
		}
		old, err := getPersonalObservation(ctx, tx, s.db, in.ReplacesID, "")
		if errors.Is(err, memory.ErrNotFound) {
			return nil, fmt.Errorf("storage: personal replacement target unavailable: %w", memory.ErrConflict)
		}
		if err != nil {
			return nil, fmt.Errorf("storage: read personal replacement target: %w", err)
		}
		if old.AgentID != o.AgentID {
			return nil, fmt.Errorf("storage: personal replacement ownership mismatch: %w", memory.ErrConflict)
		}
		if err := memory.ReplacementPolicy(o, old, in.Now, in.UnpinReplacement, in.TopicExplicit); err != nil {
			return nil, err
		}
	} else {
		rows, err := tx.QueryContext(ctx, s.db.selectPersonalObsSQL()+` WHERE po.agent_id=? AND po.content_hash=? AND COALESCE(po.topic_key,'')=? AND po.invalidated_at IS NULL AND (po.valid_until IS NULL OR po.valid_until>?) AND (po.expires_at IS NULL OR po.expires_at>?) ORDER BY po.created_at,po.id`,
			o.AgentID, o.ContentHash, o.TopicKey, in.Now, in.Now)
		if err != nil {
			return nil, fmt.Errorf("storage: read personal dedup candidates: %w", err)
		}
		candidates, scanErr := scanPersonalList(rows)
		_ = rows.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("storage: scan personal dedup candidates: %w", scanErr)
		}
		for _, existing := range candidates {
			from := (*time.Time)(nil)
			if in.ValidFromExplicit || !o.ValidFrom.Equal(o.CreatedAt) {
				from = &o.ValidFrom
			}
			if memory.SameSaveFactTime(existing, from, o.ValidUntil, in.Now) && sameEvidenceIdentity(existing.Evidence, o.Evidence) && existing.SourceKind == o.SourceKind && existing.TrustTier == o.TrustTier {
				if _, err := tx.ExecContext(ctx, `UPDATE personal_observations SET access_count=access_count+1,last_accessed_at=? WHERE id=?`, in.Now, existing.ID); err != nil {
					return nil, fmt.Errorf("storage: bump personal dedup access: %w", err)
				}
				if err := writePersonalCuesTx(ctx, tx, s.db, existing.ID, in.Cues, in.Now); err != nil {
					return nil, err
				}
				return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: &existing, Deduped: true})
			}
		}
	}
	if err := writePersonalObservationTx(ctx, tx, o); err != nil {
		return nil, err
	}
	if err := writePersonalCuesTx(ctx, tx, s.db, o.ID, in.Cues, in.Now); err != nil {
		return nil, err
	}
	if in.ReplacesID != "" {
		if err := linkAndInvalidateTx(ctx, tx, o.ID, in.ReplacesID, in.Now, o.ValidFrom, in.RequestHash, true); err != nil {
			return nil, err
		}
	}
	return commitEvolutionSave(ctx, tx, in, &memory.SaveResult{Observation: o})
}

// lockReplacementTarget serializes concurrent explicit replacements of the
// same target on PostgreSQL, even when writers choose different topics.
func lockReplacementTarget(ctx context.Context, tx *sql.Tx, d *dbHandle, targetID string) error {
	if d == nil || !d.isPostgres() {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "obs-replace\x1f"+targetID); err != nil {
		return fmt.Errorf("storage: lock replacement target: %w", err)
	}
	return nil
}

// lockObservationDedupScope serializes the check-then-insert exact/near dedup
// path on PostgreSQL. The common scope of all dedup rules (exact content hash,
// normalized content hash and session/title) is agent+project+topic, so locking
// it also orders waiters after the prior commit before their probes run.
// SQLite already serializes writers.
func lockObservationDedupScope(ctx context.Context, tx *sql.Tx, d *dbHandle, agent, project, topicKey string) error {
	if d == nil || !d.isPostgres() {
		return nil
	}
	key := "obs-dedup\x1f" + agent + "\x1f" + project + "\x1f" + topicKey
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, key); err != nil {
		return fmt.Errorf("storage: lock observation dedup scope: %w", err)
	}
	return nil
}

func commitEvolutionSave(ctx context.Context, tx *sql.Tx, in memory.EvolutionSave, result *memory.SaveResult) (*memory.SaveResult, error) {
	if in.Event != nil {
		stored := result
		if in.Event.Domain == "observation.personal.save" || (result.Observation != nil && result.Observation.Scope == memory.ScopePersonal) {
			// Never duplicate private observation text into the shared event
			// receipt table; replay loads the current private row by ID.
			compact := *result
			if result.Observation != nil {
				compact.Observation = &memory.Observation{ID: result.Observation.ID, Scope: memory.ScopePersonal}
			}
			compact.ConflictHints = nil
			compact.NearDupHint = ""
			stored = &compact
		}
		encoded, err := json.Marshal(stored)
		if err != nil {
			return nil, fmt.Errorf("storage: encode observation save result: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO scoped_event_receipts(domain,subject_id,project_id,event_key,payload_hash,result_json,created_at) VALUES(?,?,?,?,?,?,?)`, in.Event.Domain, in.Event.SubjectID, in.Event.ProjectID, in.Event.Key, in.Event.PayloadHash, string(encoded), in.Now.UTC()); err != nil {
			return nil, fmt.Errorf("storage: save observation event receipt: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("%w: storage: commit evolution save: %w", memory.ErrCommitOutcomeUnknown, err)
	}
	return result, nil
}

func linkAndInvalidateTx(ctx context.Context, tx *sql.Tx, newID, oldID string, now, effective time.Time, hash string, personal bool) error {
	linkTable, obsTable := "observation_links", "observations"
	scopeClause := " AND scope='project'"
	if personal {
		linkTable, obsTable = "personal_observation_links", "personal_observations"
		scopeClause = ""
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO "+linkTable+"(source_id,target_id,link_type,created_at,replacement_hash) VALUES(?,?,'supersedes',?,?)", newID, oldID, now, nullableStr(hash))
	if err != nil {
		return fmt.Errorf("storage: write supersession: %w", err)
	}
	result, err := tx.ExecContext(ctx, "UPDATE "+obsTable+" SET invalidated_at=?,valid_until=? WHERE id=? AND invalidated_at IS NULL"+scopeClause, now, effective, oldID)
	if err != nil {
		return fmt.Errorf("storage: invalidate superseded version: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("storage: count invalidation: %w", err)
	}
	if n != 1 {
		return fmt.Errorf("storage: target changed: %w", memory.ErrConflict)
	}
	return nil
}

// SupersedeAtomic applies the same scope/trust/pin/lifecycle policy to existing
// versions, without leaving a link behind if invalidation fails.
func (s *obsStore) SupersedeAtomic(ctx context.Context, newID, oldID string, at time.Time) error {
	if newID == oldID {
		return fmt.Errorf("storage: self supersession: %w", memory.ErrConflict)
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	personal := false
	subject := ""
	if sub, ok := access.PersonalScopeFromContext(ctx); ok {
		personal, subject = true, sub
	} else if scope, sub, _, ok := memory.ReadScopeFromContext(ctx); ok && scope == memory.ScopePersonal && sub != "" {
		personal, subject = true, sub
	}
	linkTable := "observation_links"
	if personal {
		linkTable = "personal_observation_links"
	}
	var count int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+linkTable+" WHERE source_id=? AND target_id=? AND link_type='supersedes'", newID, oldID).Scan(&count); err != nil {
		return fmt.Errorf("storage: read existing supersession: %w", err)
	}
	if count > 0 {
		return tx.Commit()
	}
	if err := tx.QueryRowContext(ctx, `WITH RECURSIVE ancestors(id) AS (SELECT target_id FROM `+linkTable+` WHERE source_id=? AND link_type='supersedes' UNION SELECT l.target_id FROM `+linkTable+` l JOIN ancestors a ON l.source_id=a.id WHERE l.link_type='supersedes') SELECT count(*) FROM ancestors WHERE id=?`, oldID, newID).Scan(&count); err != nil {
		return fmt.Errorf("storage: check supersession cycle: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("storage: supersession cycle: %w", memory.ErrConflict)
	}
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM "+linkTable+" WHERE target_id=? AND link_type='supersedes'", oldID).Scan(&count); err != nil {
		return fmt.Errorf("storage: check successor: %w", err)
	}
	if count > 0 {
		return fmt.Errorf("storage: conflicting successor: %w", memory.ErrConflict)
	}
	var next, old *memory.Observation
	if personal {
		if strings.TrimSpace(subject) == "" {
			return fmt.Errorf("storage: personal supersession requires trusted subject: %w", access.ErrDenied)
		}
		next, err = getPersonalObservation(ctx, tx, s.db, newID, subject)
		if errors.Is(err, memory.ErrNotFound) {
			return memory.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: read source version: %w", err)
		}
		old, err = getPersonalObservation(ctx, tx, s.db, oldID, subject)
		if errors.Is(err, memory.ErrNotFound) {
			return memory.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: read target version: %w", err)
		}
	} else {
		next, err = scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+" WHERE id=? AND scope='project'", newID))
		if errors.Is(err, sql.ErrNoRows) {
			return memory.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: read source version: %w", err)
		}
		old, err = scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+" WHERE id=? AND scope='project'", oldID))
		if errors.Is(err, sql.ErrNoRows) {
			return memory.ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("storage: read target version: %w", err)
		}
	}
	if !next.Live(at) {
		return fmt.Errorf("storage: superseding version is not live: %w", memory.ErrConflict)
	}
	if err := memory.ReplacementPolicy(next, old, at, false, next.TopicKey != ""); err != nil {
		return err
	}
	updateQuery := "UPDATE observations SET pinned=?,expires_at=?,topic_key=? WHERE id=? AND scope='project'"
	if personal {
		updateQuery = "UPDATE personal_observations SET pinned=?,expires_at=?,topic_key=? WHERE id=? AND agent_id=?"
		if _, err := tx.ExecContext(ctx, updateQuery, pinnedInt(next.Pinned), nullableTime(next.ExpiresAt), nullableStr(next.TopicKey), next.ID, subject); err != nil {
			return fmt.Errorf("storage: inherit replacement policy: %w", err)
		}
	} else if _, err := tx.ExecContext(ctx, updateQuery, pinnedInt(next.Pinned), nullableTime(next.ExpiresAt), nullableStr(next.TopicKey), next.ID); err != nil {
		return fmt.Errorf("storage: inherit replacement policy: %w", err)
	}
	if err := linkAndInvalidateTx(ctx, tx, newID, oldID, at, at, "", personal); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit existing supersession: %w", err)
	}
	return nil
}

// CheckEvidenceState updates only the latest caller marker after validating its
// immutable fingerprint baseline in the same write transaction.
func (s *obsStore) CheckEvidenceState(ctx context.Context, in memory.EvidenceCheckInput, at time.Time) (*memory.EvidenceReference, error) {
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	personal, explicitPersonal, subject := false, false, ""
	if sub, ok := access.PersonalScopeFromContext(ctx); ok {
		personal, explicitPersonal, subject = true, true, sub
	} else if scope, sub, _, ok := memory.ReadScopeFromContext(ctx); ok && scope == memory.ScopePersonal {
		personal, explicitPersonal, subject = true, true, sub
	} else if scope, sub, _, ok := memory.ReadScopeFromContext(ctx); ok && scope == memory.ScopeCombined && sub != "" {
		personal, subject = true, sub
	}
	evidenceTable := "observation_evidence"
	if personal {
		var owned int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM personal_observations WHERE id=? AND agent_id=?`, in.ObservationID, subject).Scan(&owned)
		if err != nil {
			return nil, fmt.Errorf("storage: check personal evidence owner: %w", err)
		}
		if owned == 0 {
			if explicitPersonal {
				return nil, memory.ErrNotFound
			}
			personal, evidenceTable = false, "observation_evidence"
		} else {
			evidenceTable = "personal_observation_evidence"
		}
	}
	ref := &memory.EvidenceReference{Key: in.EvidenceKey, Status: in.Status}
	err = tx.QueryRowContext(ctx, "SELECT locator,relation,revision,selector,fingerprint FROM "+evidenceTable+" WHERE observation_id=? AND evidence_key=?", in.ObservationID, in.EvidenceKey).Scan(&ref.Locator, &ref.Relation, &ref.Revision, &ref.Selector, &ref.Fingerprint)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, memory.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: read evidence: %w", err)
	}
	if in.Status == "matched" && ref.Fingerprint == "" {
		return nil, fmt.Errorf("storage: matched check needs fingerprint baseline: %w", memory.ErrInvalidEvolutionInput)
	}
	_, err = tx.ExecContext(ctx, "UPDATE "+evidenceTable+" SET status=?,checked_at=? WHERE observation_id=? AND evidence_key=?", in.Status, at.UTC().Format(time.RFC3339Nano), in.ObservationID, in.EvidenceKey)
	if err != nil {
		return nil, fmt.Errorf("storage: update latest evidence marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: commit evidence check: %w", err)
	}
	stamp := at.UTC()
	ref.CheckedAt = &stamp
	return ref, nil
}
