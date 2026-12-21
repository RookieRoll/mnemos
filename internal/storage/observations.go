package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// Observations returns the observation store backed by this DB.
func (d *DB) Observations() memory.Store { return &obsStore{db: d.sql, path: d.path} }

var _ memory.GraphSearchReader = (*obsStore)(nil)

// FencedObservations returns the observation store's transaction-fenced
// maintenance surface for dream passes.
func (d *DB) FencedObservations() memory.FencedMaintenance {
	return &obsStore{db: d.sql, path: d.path}
}

// obsStore carries the database path next to the handle because Stats reports
// the on-disk size, which is a filesystem fact rather than a SQL one.
type obsStore struct {
	db   *dbHandle
	path string
}

const obsColumns = `
	id, session_id, agent_id, project,
	title, content, obs_type, tags, importance,
	access_count, last_accessed_at,
	created_at, valid_from, valid_until,
	invalidated_at, expires_at,
	content_hash, structured, rationale,
	embedding, embedding_model, last_exported_at,
	source_kind, trust_tier, derived_from,
	pinned, topic_key, content_hash_normalized, scope`

func liveObsSQL(alias string) string {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	return prefix + `invalidated_at IS NULL
	   AND (` + prefix + `valid_until IS NULL OR ` + prefix + `valid_until > ?)
	   AND (` + prefix + `expires_at  IS NULL OR ` + prefix + `expires_at  > ?)`
}

func (s *obsStore) Insert(ctx context.Context, o *memory.Observation) error {
	return s.insertWithEvidence(ctx, o)
}

// Restore inserts an observation verbatim, preserving its ID, bi-temporal
// timestamps (including invalidated_at), provenance, access count, content
// hash, and embedding exactly as exported. Unlike Insert (the Save path), it
// writes every column and uses INSERT OR IGNORE, so re-importing an already
// present ID (or a skill-style uniqueness clash) is skipped rather than
// erroring. It never clamps the trust tier, so a quarantined raw observation
// comes back raw. Returns true when a row was actually written.
func (s *obsStore) Restore(ctx context.Context, o *memory.Observation) (bool, error) {
	return s.restoreWithEvidence(ctx, o)
}

// Export returns every observation, all tiers and validity states included,
// in a single drained query. Unlike Get it does not bump access counts, so an
// export never mutates the store, and unlike iterating ids + Get it never
// holds a cursor open across a second query, which would deadlock the
// single-connection pool. Used by the fidelity export path.
func (s *obsStore) Export(ctx context.Context) ([]memory.Observation, error) {
	rows, err := s.db.QueryContext(ctx, s.db.selectObsSQL()+` WHERE scope = 'project' ORDER BY created_at ASC`)
	if err != nil {
		return nil, fmt.Errorf("export observations: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}

func (s *obsStore) Get(ctx context.Context, id string) (*memory.Observation, error) {
	row := s.db.QueryRowContext(ctx, s.db.selectObsSQL()+` WHERE id = ? AND scope = 'project'`, id)
	o, err := scanObs(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, memory.ErrNotFound
		}
		return nil, err
	}
	if err := s.BumpAccess(ctx, id); err != nil {
		return nil, err
	}
	return o, nil
}

// GetUntracked reads one project observation without changing access metadata.
// Personal metadata rows are never reachable through this legacy entrypoint.
func (s *obsStore) GetUntracked(ctx context.Context, id string) (*memory.Observation, error) {
	o, err := scanObs(s.db.QueryRowContext(ctx, s.db.selectObsSQL()+` WHERE id = ? AND scope = 'project'`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, memory.ErrNotFound
		}
		return nil, fmt.Errorf("get observation without touch: %w", err)
	}
	return o, nil
}

// GetScopedUntracked reads one observation only for an explicit scope after the
// service layer resolved the trusted subject and project.
func (s *obsStore) GetScopedUntracked(ctx context.Context, id string, scope memory.Scope, agentID, project string) (*memory.Observation, error) {
	switch scope {
	case memory.ScopePersonal:
		return getPersonalObservation(ctx, s.db, s.db, id, agentID)
	case memory.ScopeProject, memory.ScopeGlobal:
		o, err := scanObs(s.db.QueryRowContext(ctx, s.db.selectObsSQL()+` WHERE id = ? AND scope = 'project'`, id))
		if errors.Is(err, sql.ErrNoRows) {
			return nil, memory.ErrNotFound
		}
		if err != nil {
			return nil, fmt.Errorf("get scoped observation without touch: %w", err)
		}
		return o, nil
	case memory.ScopeCombined:
		o, err := scanObs(s.db.QueryRowContext(ctx, s.db.selectObsSQL()+` WHERE id = ? AND scope = 'project'`, id))
		if err == nil {
			return o, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("get scoped observation without touch: %w", err)
		}
		return getPersonalObservation(ctx, s.db, s.db, id, agentID)
	default:
		return nil, memory.ErrNotFound
	}
}

func (s *obsStore) BumpAccess(ctx context.Context, id string) error {
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE personal_observations SET access_count = access_count + 1,
			        last_accessed_at = CURRENT_TIMESTAMP WHERE id = ? AND agent_id = ?`, id, subject); err != nil {
			return fmt.Errorf("bump personal access: %w", err)
		}
		return nil
	}
	if scope, subject, _, ok := memory.ReadScopeFromContext(ctx); ok && scope == memory.ScopePersonal {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE personal_observations SET access_count = access_count + 1,
			        last_accessed_at = CURRENT_TIMESTAMP WHERE id = ? AND agent_id = ?`, id, subject); err != nil {
			return fmt.Errorf("bump personal access: %w", err)
		}
		return nil
	}
	if scope, subject, _, ok := memory.ReadScopeFromContext(ctx); ok && scope == memory.ScopeCombined {
		if _, err := s.db.ExecContext(ctx,
			`UPDATE personal_observations SET access_count = access_count + 1,
			        last_accessed_at = CURRENT_TIMESTAMP WHERE id = ? AND agent_id = ?`, id, subject); err != nil {
			return fmt.Errorf("bump personal access: %w", err)
		}
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE observations SET access_count = access_count + 1,
		        last_accessed_at = CURRENT_TIMESTAMP WHERE id = ? AND scope = 'project'`, id)
	if err != nil {
		return fmt.Errorf("bump access: %w", err)
	}
	return nil
}

func (s *obsStore) Delete(ctx context.Context, id string) error {
	var res sql.Result
	var err error
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		res, err = s.db.ExecContext(ctx, `DELETE FROM personal_observations WHERE id = ? AND agent_id = ?`, id, subject)
	} else {
		res, err = s.db.ExecContext(ctx, `DELETE FROM observations WHERE id = ? AND scope = 'project'`, id)
	}
	if err != nil {
		return fmt.Errorf("delete: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return memory.ErrNotFound
	}
	return nil
}

// SetTrustTier updates an observation's trust_tier. No bi-temporal effect:
// trust is a retrieval filter, not a fact-time property. The service layer
// enforces that tier is valid and that the caller supplied a why_better
// justification before promoting.
func (s *obsStore) SetTrustTier(ctx context.Context, id string, tier memory.TrustTier) error {
	query := `UPDATE observations SET trust_tier = ? WHERE id = ? AND scope = 'project'`
	args := []any{string(tier), id}
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		query = `UPDATE personal_observations SET trust_tier = ? WHERE id = ? AND agent_id = ?`
		args = []any{string(tier), id, subject}
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("set trust tier: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return memory.ErrNotFound
	}
	return nil
}

// SetPinned sets or unsets the pinned core-memory flag. Pinning clears any
// existing expiry (so core memory cannot be pruned by TTL); unpinning leaves
// expiry unset.
func (s *obsStore) SetPinned(ctx context.Context, id string, pinned bool) error {
	var query string
	if pinned {
		query = `UPDATE observations SET pinned = 1, expires_at = NULL WHERE id = ?`
	} else {
		query = `UPDATE observations SET pinned = 0 WHERE id = ?`
	}
	args := []any{id}
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		query = strings.Replace(query, "UPDATE observations", "UPDATE personal_observations", 1)
		query += ` AND agent_id = ?`
		args = append(args, subject)
	} else {
		query += ` AND scope = 'project'`
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("set pinned: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return memory.ErrNotFound
	}
	return nil
}

func (s *obsStore) Invalidate(ctx context.Context, id string, validUntil time.Time) error {
	// Explicit Go-side timestamp preserves sub-second precision — important
	// for bi-temporal queries and replay filtering.
	now := time.Now().UTC()
	query := `
		UPDATE observations
		   SET valid_until    = COALESCE(valid_until, ?),
		       invalidated_at = ?
		 WHERE id = ? AND invalidated_at IS NULL AND scope = 'project'`
	args := []any{validUntil.UTC(), now, id}
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		query = `
		UPDATE personal_observations
		   SET valid_until    = COALESCE(valid_until, ?),
		       invalidated_at = ?
		 WHERE id = ? AND invalidated_at IS NULL AND agent_id = ?`
		args = []any{validUntil.UTC(), now, id, subject}
	}
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("invalidate: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return memory.ErrNotFound
	}
	return nil
}

// retireIDsPerStatement bounds one retirement IN list. SQLite's host-parameter
// ceiling is 32766 on current builds and was 999 on older ones, and every live
// row a wholesale retirement selected lands in that list, so a large store could
// otherwise fail the command with "too many SQL variables". 900 ids plus the
// handful of timestamp and selector parameters stay under the historical 999
// limit, and the chunks are statements inside one transaction, so atomicity and
// the reported count are unaffected.
const retireIDsPerStatement = 900

// RetireObservations sets valid_until on every listed observation in one
// transaction and returns how many rows it actually changed. It is the narrow
// half of memory.RetirementStore: it sees ids and a fact-time boundary, so it
// can re-check the lifecycle columns only. memory.Service.Retire prefers
// RetireObservationsGuarded, which also re-applies the caller's selectors and
// names the rows it wrote, and falls back to this method for a store that offers
// only the narrow form.
//
// Retirement writes only valid_until: created_at, invalidated_at, content_hash
// and the indexed text stay as they were, and no row is deleted, so a query
// with AsOf before the retirement instant still returns the observation. The
// statement touches no FTS-indexed column, so the selective AFTER UPDATE
// trigger in migration 0010 never retokenizes the row.
//
// The predicate is the live shape at the retirement instant, so an id that
// stopped being live between the service's read-only selection and this write is
// skipped rather than re-stamped: an already invalidated row is left alone, a
// row whose valid_until is already at or before the retirement instant is left
// alone, and a row that was not yet effective is left alone too — stamping
// valid_until on a row whose valid_from is later would invert the fact-time
// interval. valid_from is NOT NULL by schema, so the plain comparison is the
// whole null contract. That is what keeps a concurrent supersession or a re-run
// from overwriting an earlier fact-time boundary. The returned count is the
// number of rows actually retired, never the number of ids passed in.
func (s *obsStore) RetireObservations(ctx context.Context, ids []string, validUntil time.Time) (int64, error) {
	retired, err := s.retireObservations(ctx, ids, memory.RetireInput{}, validUntil)
	if err != nil {
		return 0, err
	}
	return int64(len(retired)), nil
}

// RetireObservationsGuarded is the stronger retirement write behind
// memory.GuardedRetirementStore. It repeats every selector from in inside the
// UPDATE, so a row that gained an access, rose above the importance threshold,
// changed project, or fell on the wrong side of the age cutoff between the
// selection read and this write is skipped instead of stamped: the
// select-then-write window cannot retire a row the selectors no longer match.
//
// It returns the ids it actually wrote, which is what lets the service build the
// run's count and sample from the write rather than from the earlier read. The
// ids come back in statement order, which SQLite does not specify; callers that
// need a stable order re-order against their own selection.
func (s *obsStore) RetireObservationsGuarded(ctx context.Context, ids []string, in memory.RetireInput, validUntil time.Time) ([]string, error) {
	return s.retireObservations(ctx, ids, in, validUntil)
}

// retireObservations is the one retirement write: one transaction, chunked
// UPDATE ... RETURNING statements, and an id list that is the write's own
// account of what it changed.
func (s *obsStore) retireObservations(ctx context.Context, ids []string, in memory.RetireInput, validUntil time.Time) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	at := validUntil.UTC()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var retired []string
	for start := 0; start < len(ids); start += retireIDsPerStatement {
		end := start + retireIDsPerStatement
		if end > len(ids) {
			end = len(ids)
		}
		query, args := retireStatement(ids[start:end], in, at)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("storage: %w", err)
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("storage: scan retired id: %w", err)
			}
			retired = append(retired, id)
		}
		scanErr := rows.Err()
		closeErr := rows.Close()
		if scanErr != nil {
			return nil, fmt.Errorf("storage: read retired ids: %w", scanErr)
		}
		if closeErr != nil {
			return nil, fmt.Errorf("storage: close retired rows: %w", closeErr)
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: %w", err)
	}
	return retired, nil
}

// retireStatement compiles one chunk of the retirement UPDATE. The predicate
// re-checks the live shape at the retirement instant and then every selector the
// caller supplied; RETURNING id makes the statement report the rows it actually
// stamped, so the caller's count and sample come from the write itself.
func retireStatement(chunk []string, in memory.RetireInput, at time.Time) (string, []any) {
	var sb strings.Builder
	sb.WriteString(`UPDATE observations
		   SET valid_until = ?
		 WHERE id IN (` + placeholders(len(chunk)) + `)
		   AND scope = 'project'
		   AND invalidated_at IS NULL
		   AND (valid_until IS NULL OR valid_until > ?)
		   AND valid_from <= ?`)
	args := make([]any, 0, len(chunk)+6)
	args = append(args, at)
	for _, id := range chunk {
		args = append(args, id)
	}
	// valid_until and valid_from are compared against the same instant, which is
	// both the fact-time boundary being written and the clock the selection used.
	args = append(args, at, at)
	if in.Project != "" {
		sb.WriteString(` AND project = ?`)
		args = append(args, in.Project)
	}
	if in.ImportanceMax > 0 {
		sb.WriteString(` AND importance <= ?`)
		args = append(args, in.ImportanceMax)
	}
	if in.NoAccess {
		sb.WriteString(` AND access_count = 0`)
	}
	if !in.OlderThan.IsZero() {
		sb.WriteString(` AND created_at < ?`)
		args = append(args, in.OlderThan.UTC())
	}
	sb.WriteString(` RETURNING id`)
	return sb.String(), args
}

// RetireObservations is the bulk fact-time retirement capability the
// maintenance CLI depends on. The assertion keeps a future refactor of
// obsStore from silently dropping it: memory.Service.Retire refuses a store
// without it rather than falling back to per-row invalidation. The guarded
// assertion keeps the stronger write — the one that re-checks the selectors and
// reports the retired ids — from being lost behind the narrow interface.
var _ memory.RetirementStore = (*obsStore)(nil)
var _ memory.GuardedRetirementStore = (*obsStore)(nil)

func (s *obsStore) Search(ctx context.Context, in memory.SearchInput) ([]memory.SearchResult, error) {
	in = applyReadScopeContext(ctx, in)
	limit := in.Limit
	if limit <= 0 {
		limit = 20
	}
	authAt := searchAuthTime(ctx)
	asOf := recordValidityInstant(in.AsOf, authAt)
	if strings.TrimSpace(in.Query) == "" {
		return nil, fmt.Errorf("search: query is required")
	}
	if s.db.isPostgres() {
		return s.searchPostgres(ctx, in, limit, asOf, authAt)
	}
	if in.Scope == memory.ScopePersonal {
		return personalSearch(ctx, s.db, in, limit, asOf)
	}

	args := []any{ftsEscape(in.Query)}
	var sb strings.Builder
	sb.WriteString(`SELECT ` + s.db.observationProjection("o") + `,
	       bm25(observations_fts) AS score,
	       snippet(observations_fts, 1, '', '', '…', 16) AS snip
	  FROM observations_fts
	  JOIN observations o ON o.rowid = observations_fts.rowid
	 WHERE observations_fts MATCH ?`)

	args = appendSearchScopePredicate(&sb, args, "o", ctx, in, authAt)
	if in.TopicKey != "" {
		sb.WriteString(` AND o.topic_key = ?`)
		args = append(args, in.TopicKey)
	}
	if in.Type != "" {
		sb.WriteString(` AND o.obs_type = ?`)
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		sb.WriteString(` AND o.importance >= ?`)
		args = append(args, in.MinImportance)
	}
	if !in.IncludeStale {
		// Bi-temporal: invalidated_at is system time (when WE recorded the
		// invalidation); valid_until is fact time. For a historical AsOf
		// query we want everything that was true at AsOf, even if it was
		// invalidated in our system afterwards.
		sb.WriteString(` AND o.valid_from <= ? AND (o.invalidated_at IS NULL OR o.invalidated_at > ?)`)
		args = append(args, asOf.UTC())
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (o.valid_until IS NULL OR o.valid_until > ?)`)
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (o.expires_at  IS NULL OR o.expires_at  > ?)`)
		args = append(args, asOf.UTC())
	}
	if !in.IncludeRaw {
		// Quarantine: raw-tier observations come from untrusted sources
		// (tool output, agent inference not yet confirmed). Excluded
		// from default search; opt in with IncludeRaw=true.
		sb.WriteString(` AND o.trust_tier != 'raw'`)
	}
	for _, tag := range in.Tags {
		sb.WriteString(` AND ` + s.db.tagExistsPredicate("o"))
		args = append(args, tag)
	}
	if filterSQL, filterArgs := sqliteLiteralFilter(in.Query, "observations_fts", "o.rowid", []string{"o.title", "o.content", "o.tags"}); filterSQL != "" {
		sb.WriteString(filterSQL)
		args = append(args, filterArgs...)
	}

	orderBy := ` ORDER BY score, o.created_at DESC, o.id LIMIT ?`
	if in.Scope == memory.ScopeCombined {
		tokens, exact := personalSearchTokens(in.Query)
		scoreExpr, scoreArgs := lexicalScoreSQL("o", tokens, exact)
		orderBy = ` ORDER BY (` + scoreExpr + `) DESC, o.created_at DESC, o.id ASC LIMIT ?`
		args = append(args, scoreArgs...)
	}
	sb.WriteString(orderBy)
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	defer rows.Close()

	results := make([]memory.SearchResult, 0, limit)
	for rows.Next() {
		o, score, snippet, err := scanObsWithScore(rows)
		if err != nil {
			return nil, err
		}
		// FTS5 bm25() returns a negative score by convention (lower = better).
		// Flip to positive "relevance".
		bm25 := -score
		results = append(results, memory.SearchResult{
			Observation: *o,
			Score:       bm25,
			BM25:        bm25,
			Snippet:     snippet,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if in.Scope == memory.ScopeCombined {
		extra, err := personalSearch(ctx, s.db, in, limit, asOf)
		if err != nil {
			return nil, err
		}
		results = mergeScopedSearchResults(results, extra, limit, in.Query)
	}
	return results, nil
}

func (s *obsStore) Link(ctx context.Context, sourceID, targetID string, linkType memory.LinkType) error {
	personal := false
	subject := ""
	if sub, ok := access.PersonalScopeFromContext(ctx); ok {
		personal, subject = true, sub
	}
	tx, err := startEvolutionWrite(ctx, s.db.DB)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range []string{sourceID, targetID} {
		var n int
		var err error
		if personal {
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM personal_observations WHERE id = ? AND agent_id = ?`, id, subject).Scan(&n)
		} else {
			err = tx.QueryRowContext(ctx, `SELECT count(*) FROM observations WHERE id = ? AND scope = 'project'`, id).Scan(&n)
		}
		if err != nil {
			return fmt.Errorf("link: check endpoint: %w", err)
		}
		if n == 0 {
			return memory.ErrNotFound
		}
	}
	linkSQL := `
		INSERT OR IGNORE INTO observation_links(source_id, target_id, link_type, created_at)
		VALUES (?, ?, ?, ?)`
	if personal {
		linkSQL = `
		INSERT OR IGNORE INTO personal_observation_links(source_id, target_id, link_type, created_at)
		VALUES (?, ?, ?, ?)`
	}
	if _, err := tx.ExecContext(ctx, s.db.insertIgnoreSQL(linkSQL), sourceID, targetID, string(linkType), time.Now().UTC()); err != nil {
		return fmt.Errorf("link: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("link: commit: %w", err)
	}
	return nil
}

// ListLinks returns edges of the given link type where both endpoints are
// still live. Callers pass agentID to scope to their agent; empty means
// all agents. The source and target titles come back inline so monitors
// don't need a second round-trip per edge. Ordered by link created_at
// descending so the newest contradictions rise first.
func (s *obsStore) ListLinks(ctx context.Context, linkType memory.LinkType, agentID string, limit int) ([]memory.LinkEdge, error) {
	if limit <= 0 {
		limit = 1000
	}
	now := time.Now().UTC()
	query := `
			SELECT l.source_id, src.title, src.agent_id, src.created_at, src.trust_tier,
			       l.target_id, tgt.title, tgt.agent_id, tgt.created_at, tgt.trust_tier,
			       l.created_at
			  FROM observation_links l
			  JOIN observations src ON src.id = l.source_id
			  JOIN observations tgt ON tgt.id = l.target_id
			 WHERE l.link_type = ?
			   AND src.scope = 'project' AND tgt.scope = 'project'
			   AND ` + liveObsSQL("src") + `
			   AND ` + liveObsSQL("tgt")
	args := []any{string(linkType), now, now, now, now}
	if agentID != "" {
		query += ` AND tgt.agent_id = ?`
		args = append(args, agentID)
	}
	query += ` ORDER BY l.created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list links: %w", err)
	}
	defer rows.Close()

	var out []memory.LinkEdge
	for rows.Next() {
		var e memory.LinkEdge
		var srcTier, tgtTier string
		if err := rows.Scan(
			&e.SourceID, &e.SourceTitle, &e.SourceAgent, &e.SourceCreatedAt, &srcTier,
			&e.TargetID, &e.TargetTitle, &e.TargetAgent, &e.TargetCreatedAt, &tgtTier,
			&e.LinkedAt,
		); err != nil {
			return nil, fmt.Errorf("scan link: %w", err)
		}
		e.LinkType = linkType
		e.SourceCreatedAt = e.SourceCreatedAt.UTC()
		e.TargetCreatedAt = e.TargetCreatedAt.UTC()
		e.LinkedAt = e.LinkedAt.UTC()
		e.SourceTrustTier = memory.TrustTier(srcTier)
		e.TargetTrustTier = memory.TrustTier(tgtTier)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ListPinned returns live, unquarantined pinned observations in scope,
// ordered by importance desc then created_at asc.
func (s *obsStore) ListPinned(ctx context.Context, agentID, project string, limit int) ([]memory.Observation, error) {
	if limit <= 0 {
		limit = 50
	}
	now := time.Now().UTC()
	scope, subject, scopeProject, hasScope := memory.ReadScopeFromContext(ctx)
	if hasScope && scope != "" && scope != memory.ScopeProject {
		if subject != "" {
			agentID = subject
		}
		project = scopeProject
	}
	loadProject := func() ([]memory.Observation, error) {
		var sb strings.Builder
		sb.WriteString(s.db.selectObsSQL() + ` WHERE pinned = 1 AND trust_tier != 'raw' AND ` + liveObsSQL(""))
		args := []any{now, now}
		if hasScope && (scope == memory.ScopeGlobal || scope == memory.ScopeCombined) {
			args = appendSearchScopePredicate(&sb, args, "", ctx, memory.SearchInput{AgentID: agentID, Project: project, Scope: scope}, now)
		} else if hasScope && scope == memory.ScopePersonal {
			return nil, nil
		} else {
			sb.WriteString(` AND scope = 'project'`)
			if agentID != "" {
				sb.WriteString(` AND agent_id = ?`)
				args = append(args, agentID)
			}
			if project != "" {
				sb.WriteString(` AND (project = ? OR project IS NULL OR project = '')`)
				args = append(args, project)
			}
		}
		sb.WriteString(` ORDER BY importance DESC, created_at ASC LIMIT ?`)
		args = append(args, limit)
		rows, err := s.db.QueryContext(ctx, sb.String(), args...)
		if err != nil {
			return nil, fmt.Errorf("list pinned: %w", err)
		}
		defer rows.Close()
		return scanObsList(rows)
	}
	loadPersonal := func() ([]memory.Observation, error) {
		if hasScope && scope == memory.ScopeGlobal {
			return nil, nil
		}
		rows, err := s.db.QueryContext(ctx, s.db.selectPersonalObsSQL()+` WHERE po.agent_id = ? AND po.pinned = 1 AND po.trust_tier != 'raw' AND po.invalidated_at IS NULL AND (po.valid_until IS NULL OR po.valid_until > ?) AND (po.expires_at IS NULL OR po.expires_at > ?) AND po.valid_from <= ? ORDER BY po.importance DESC, po.created_at ASC, po.id ASC LIMIT ?`,
			agentID, now, now, now, limit)
		if err != nil {
			return nil, fmt.Errorf("list personal pinned: %w", err)
		}
		defer rows.Close()
		return scanPersonalList(rows)
	}
	var out []memory.Observation
	if hasScope && scope == memory.ScopePersonal {
		list, err := loadPersonal()
		if err != nil {
			return nil, err
		}
		return list, nil
	}
	projectList, err := loadProject()
	if err != nil {
		return nil, err
	}
	out = projectList
	if hasScope && scope == memory.ScopeCombined {
		personalList, err := loadPersonal()
		if err != nil {
			return nil, err
		}
		out = append(out, personalList...)
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Pinned != out[j].Pinned {
				return out[i].Pinned
			}
			if out[i].Importance != out[j].Importance {
				return out[i].Importance > out[j].Importance
			}
			if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
				return out[i].CreatedAt.Before(out[j].CreatedAt)
			}
			return out[i].ID < out[j].ID
		})
		if len(out) > limit {
			out = out[:limit]
		}
	}
	return out, nil
}

// ListByTrustTier returns live observations at the given tier, oldest
// first. The StaleRawObservationMonitor uses this to surface raw-tier
// observations that have been sitting in quarantine too long without a
// promotion decision either way.
func (s *obsStore) ListByTrustTier(ctx context.Context, agentID string, tier memory.TrustTier, limit int) ([]memory.Observation, error) {
	if limit <= 0 {
		limit = 100
	}
	now := time.Now().UTC()
	args := []any{string(tier), now, now}
	query := s.db.selectObsSQL() + ` WHERE trust_tier = ? AND scope = 'project' AND ` + liveObsSQL("")
	if agentID != "" {
		query += ` AND agent_id = ?`
		args = append(args, agentID)
	}
	query += ` ORDER BY created_at ASC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list by trust_tier: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}

func (s *obsStore) Prune(ctx context.Context, now time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM observations WHERE pinned = 0 AND scope = 'project' AND expires_at IS NOT NULL AND expires_at <= ?`,
		now.UTC())
	if err != nil {
		return 0, fmt.Errorf("prune: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// Stats returns the aggregate counts that back mnemos_stats, plus the
// database's on-disk size. The counts are one query each; the size comes from
// the filesystem and can never fail the call, because a diagnostics field must
// not turn into an outage.
func (s *obsStore) Stats(ctx context.Context) (memory.Stats, error) {
	var st memory.Stats
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM observations WHERE scope = 'project'`).
		Scan(&st.Observations); err != nil {
		return st, fmt.Errorf("count observations: %w", err)
	}
	now := time.Now().UTC()
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM observations WHERE scope = 'project' AND `+liveObsSQL(""), now, now).
		Scan(&st.LiveObservations); err != nil {
		return st, fmt.Errorf("count live: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions`).
		Scan(&st.Sessions); err != nil {
		return st, fmt.Errorf("count sessions: %w", err)
	}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM skills`).
		Scan(&st.Skills); err != nil {
		return st, fmt.Errorf("count skills: %w", err)
	}
	st.TopTags = collectTopTags(ctx, s.db)
	st.RecentSessions = collectRecentSessions(ctx, s.db, 5)
	st.StorageBytes = s.db.storageBytes(ctx)
	return st, nil
}

func (s *obsStore) ListByTitleSimilarity(ctx context.Context, agentID, title string, limit int) ([]memory.Observation, error) {
	if limit <= 0 {
		limit = 10
	}
	if s.db.isPostgres() {
		return s.listByTitleSimilarityPostgres(ctx, agentID, title, limit)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT `+s.db.observationProjection("o")+`
		  FROM observations o
		  JOIN observations_fts fts ON fts.rowid = o.rowid
		 WHERE o.agent_id = ? AND o.scope = 'project' AND observations_fts MATCH ?
		 ORDER BY bm25(observations_fts) LIMIT ?`,
		agentID, ftsEscape(title), limit)
	if err != nil {
		return nil, fmt.Errorf("similarity search: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}

// DecayImportance lowers importance on observations idle past staleDays,
// skipping pinned rows: core memory is exempt from the dream pass's idle
// decay, part of the pinned lifecycle (docs/ARCHITECTURE.md).
func (s *obsStore) DecayImportance(ctx context.Context, staleDays int, amount int) (int64, error) {
	if staleDays <= 0 || amount <= 0 {
		return 0, nil
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -staleDays)
	res, err := s.db.ExecContext(ctx, `
		UPDATE observations
		   SET importance = `+s.db.maxScalar("1", "importance - ?")+`
		 WHERE importance > 1
		   AND pinned = 0
		   AND scope = 'project'
		   AND COALESCE(last_accessed_at, created_at) < ?`,
		amount, cutoff)
	if err != nil {
		return 0, fmt.Errorf("decay: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

func (s *obsStore) FindByContentHash(ctx context.Context, agentID, project, hash string) (*memory.Observation, error) {
	if hash == "" {
		return nil, nil
	}
	args := []any{nullableStr(agentID), hash}
	query := s.db.selectObsSQL() + ` WHERE agent_id = COALESCE(?, agent_id) AND scope = 'project' AND content_hash = ? AND COALESCE(topic_key,'') = '' AND NOT EXISTS (SELECT 1 FROM observation_evidence e WHERE e.observation_id = observations.id)`
	if project != "" {
		query += ` AND project = ?`
		args = append(args, project)
	}
	now := time.Now().UTC()
	query += ` AND ` + liveObsSQL("") + ` LIMIT 1`
	args = append(args, now, now)
	row := s.db.QueryRowContext(ctx, query, args...)
	o, err := scanObs(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return o, nil
}

func (s *obsStore) ListBySession(ctx context.Context, sessionID string) ([]memory.Observation, error) {
	// Returns ALL observations for a session, including invalidated ones.
	// Replay needs this so it can flag which session-observations were
	// superseded after the fact.
	rows, err := s.db.QueryContext(ctx,
		s.db.selectObsSQL()+` WHERE session_id = ? AND scope = 'project' ORDER BY created_at ASC`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list by session: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}

func (s *obsStore) ListByProject(ctx context.Context, agentID, project string, obsType memory.ObsType, limit int) ([]memory.Observation, error) {
	if limit <= 0 {
		limit = 20
	}
	now := time.Now().UTC()
	args := []any{now, now}
	query := s.db.selectObsSQL() + ` WHERE scope = 'project' AND ` + liveObsSQL("")
	if project != "" {
		query += ` AND project = ?`
		args = append(args, project)
	}
	if agentID != "" {
		query += ` AND agent_id = ?`
		args = append(args, agentID)
	}
	if obsType != "" {
		query += ` AND obs_type = ?`
		args = append(args, string(obsType))
	}
	query += ` ORDER BY importance DESC, created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list by project: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}

func (s *obsStore) UpdateEmbedding(ctx context.Context, id, model string, vec []float32) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE observations SET embedding = ?, embedding_model = ? WHERE id = ? AND scope = 'project'`,
		encodeVector(vec), nullableStr(model), id)
	if err != nil {
		return fmt.Errorf("update embedding: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return memory.ErrNotFound
	}
	return nil
}

func (s *obsStore) ListMissingEmbeddings(ctx context.Context, limit int) ([]memory.Observation, error) {
	if limit <= 0 {
		limit = 100
	}
	now := time.Now().UTC()
	rows, err := s.db.QueryContext(ctx,
		s.db.selectObsSQL()+` WHERE embedding IS NULL AND scope = 'project' AND `+liveObsSQL("")+` ORDER BY created_at DESC LIMIT ?`,
		now, now, limit)
	if err != nil {
		return nil, fmt.Errorf("list missing embeddings: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}

// ListEmbeddings returns live observations in the query's scope that carry a
// stored embedding vector. The vector-recall path brute-forces cosine over
// this set, so there is deliberately no LIMIT: the scope filters (agent,
// project, type, importance, tags) are what bound the scan. Ordered by
// created_at descending then id so iteration is deterministic across calls.
// The Query field is ignored; this is a scoped scan, not a text search.
//
// ponytail: unbounded scoped read; the recall benchmark documents the
// measured ~10k-row ceiling. Revisit with a LIMIT or an index only if it bites.
func (s *obsStore) ListEmbeddings(ctx context.Context, in memory.SearchInput) ([]memory.Observation, error) {
	in = applyReadScopeContext(ctx, in)
	authAt := searchAuthTime(ctx)
	asOf := recordValidityInstant(in.AsOf, authAt)
	if in.Scope == memory.ScopePersonal {
		return personalListEmbeddings(ctx, s.db, in, asOf)
	}
	var sb strings.Builder
	sb.WriteString(s.db.selectObsSQL() + ` WHERE embedding IS NOT NULL`)
	args := []any{}
	args = appendSearchScopePredicate(&sb, args, "", ctx, in, authAt)
	if in.TopicKey != "" {
		sb.WriteString(` AND topic_key = ?`)
		args = append(args, in.TopicKey)
	}
	if in.Type != "" {
		sb.WriteString(` AND obs_type = ?`)
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		sb.WriteString(` AND importance >= ?`)
		args = append(args, in.MinImportance)
	}
	if !in.IncludeStale {
		sb.WriteString(` AND valid_from <= ? AND (invalidated_at IS NULL OR invalidated_at > ?)`)
		args = append(args, asOf.UTC())
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (valid_until IS NULL OR valid_until > ?)`)
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (expires_at  IS NULL OR expires_at  > ?)`)
		args = append(args, asOf.UTC())
	}
	if !in.IncludeRaw {
		sb.WriteString(` AND trust_tier != 'raw'`)
	}
	for _, tag := range in.Tags {
		sb.WriteString(` AND ` + s.db.tagExistsPredicate(""))
		args = append(args, tag)
	}
	sb.WriteString(` ORDER BY created_at DESC, id`)

	rows, err := s.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list embeddings: %w", err)
	}
	defer rows.Close()
	list, err := scanObsList(rows)
	if err != nil {
		return nil, err
	}
	if in.Scope == memory.ScopeCombined {
		extra, err := personalListEmbeddings(ctx, s.db, in, asOf)
		if err != nil {
			return nil, err
		}
		seen := make(map[string]bool, len(list)+len(extra))
		for _, o := range list {
			seen[o.ID] = true
		}
		for _, o := range extra {
			if !seen[o.ID] {
				list = append(list, o)
			}
		}
	}
	return list, nil
}

func (s *obsStore) MarkExported(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE observations SET last_exported_at = ? WHERE id = ? AND scope = 'project'`, at.UTC(), id)
	if err != nil {
		return fmt.Errorf("mark exported: %w", err)
	}
	return nil
}

// ListNeighborsFor returns live observations reachable from the given
// candidate IDs along the expansion edge set: `refines` link rows and
// `derived_from` provenance references, each followed in both directions
// (so a candidate's refinements, its refiners, its derivation parents,
// and the observations derived from it all surface). Results are ordered
// deterministically (parent, neighbour created_at, neighbour id) and
// capped at perParent entries per parent (no cap when perParent <= 0), so
// graph expansion is reproducible run to run.
func (s *obsStore) ListNeighborsFor(ctx context.Context, ids []string, perParent int) ([]memory.Neighbour, error) {
	return s.ListNeighborsForSearch(ctx, ids, defaultGraphSearchInput(ctx), perParent)
}

// ListNeighborsForSearch pushes the search scope, sharing visibility, time
// validity and expansion filters into SQL before the per-parent cap is applied.
func (s *obsStore) ListNeighborsForSearch(ctx context.Context, ids []string, in memory.SearchInput, perParent int) ([]memory.Neighbour, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if in.Scope == memory.ScopePersonal {
		return personalNeighborsForSearch(ctx, s.db, ids, in, perParent)
	}
	authAt := searchAuthTime(ctx)
	at := recordValidityInstant(in.AsOf, authAt)
	ph := placeholders(len(ids))
	var query strings.Builder
	query.WriteString(`
		SELECT e.parent_id, ` + s.db.observationProjection("o") + `
		  FROM (
		        SELECT l.source_id AS parent_id, l.target_id AS nb_id
		          FROM observation_links l
		         WHERE l.link_type = ? AND l.source_id IN (` + ph + `)
		        UNION
		        SELECT l.target_id, l.source_id
		          FROM observation_links l
		         WHERE l.link_type = ? AND l.target_id IN (` + ph + `)
		        UNION
		        SELECT c.id, je.value
		          FROM observations c, ` + s.db.derivedFromElem("c") + `
		         WHERE c.id IN (` + ph + `)
		        UNION
		        SELECT je.value, d.id
		          FROM observations d, ` + s.db.derivedFromElem("d") + `
		         WHERE je.value IN (` + ph + `)
		       ) e
		  JOIN observations o ON o.id = e.nb_id
		 WHERE 1=1`)
	args := make([]any, 0, 4*len(ids)+24)
	args = append(args, string(memory.LinkRefines))
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, string(memory.LinkRefines))
	for _, id := range ids {
		args = append(args, id)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	for _, id := range ids {
		args = append(args, id)
	}
	args = appendSearchScopePredicate(&query, args, "o", ctx, in, authAt)
	args = appendGraphValidityPredicate(&query, args, "o", in, at)
	args = appendNeighborSearchPredicate(&query, args, s.db, "o", in)
	query.WriteString(`
		 ORDER BY e.parent_id, o.created_at, o.id`)

	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list neighbours: %w", err)
	}
	defer rows.Close()

	counts := map[string]int{}
	var out []memory.Neighbour
	for rows.Next() {
		var parentID string
		o := &memory.Observation{}
		d := newObsScanDest(o)
		if err := rows.Scan(append([]any{&parentID}, d.args()...)...); err != nil {
			return nil, fmt.Errorf("scan neighbour: %w", err)
		}
		if err := d.finalise(); err != nil {
			return nil, err
		}
		if perParent > 0 && counts[parentID] >= perParent {
			continue
		}
		counts[parentID]++
		out = append(out, memory.Neighbour{
			ParentID:    parentID,
			Observation: *o,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if in.Scope == memory.ScopeCombined {
		extra, err := personalNeighborsForSearch(ctx, s.db, ids, in, perParent)
		if err != nil {
			return nil, err
		}
		out = append(out, extra...)
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].ParentID != out[j].ParentID {
				return out[i].ParentID < out[j].ParentID
			}
			if !out[i].Observation.CreatedAt.Equal(out[j].Observation.CreatedAt) {
				return out[i].Observation.CreatedAt.Before(out[j].Observation.CreatedAt)
			}
			return out[i].Observation.ID < out[j].Observation.ID
		})
		if perParent > 0 {
			counts = map[string]int{}
			trimmed := out[:0]
			for _, r := range out {
				if counts[r.ParentID] >= perParent {
					continue
				}
				counts[r.ParentID]++
				trimmed = append(trimmed, r)
			}
			out = trimmed
		}
	}
	return out, nil
}

// ListContradictors returns live `contradicts` refutations of the given
// candidate IDs, following the edge in both directions: the candidate may
// sit at either endpoint. Each entry pairs the candidate with the live
// refuting observation; its trust tier carries how much weight the
// refutation deserves. Ordered by (candidate id, refuter id).
func (s *obsStore) ListContradictors(ctx context.Context, ids []string) ([]memory.Contradictor, error) {
	return s.ListContradictorsForSearch(ctx, ids, defaultGraphSearchInput(ctx))
}

// ListContradictorsForSearch pushes fixed-scope sharing visibility and the
// search validity window into SQL before results are returned.
func (s *obsStore) ListContradictorsForSearch(ctx context.Context, ids []string, in memory.SearchInput) ([]memory.Contradictor, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if in.Scope == memory.ScopePersonal {
		return personalContradictorsForSearch(ctx, s.db, ids, in)
	}
	authAt := searchAuthTime(ctx)
	at := recordValidityInstant(in.AsOf, authAt)
	ph := placeholders(len(ids))
	var query strings.Builder
	query.WriteString(`
		SELECT e.candidate_id, ` + s.db.observationProjection("o") + `
		  FROM (
		        SELECT source_id AS candidate_id, target_id AS other_id
		          FROM observation_links
		         WHERE link_type = ? AND source_id IN (` + ph + `)
		        UNION
		        SELECT target_id AS candidate_id, source_id AS other_id
		          FROM observation_links
		         WHERE link_type = ? AND target_id IN (` + ph + `)
		       ) e
		  JOIN observations o ON o.id = e.other_id
		 WHERE 1=1`)
	args := make([]any, 0, 2*len(ids)+16)
	args = append(args, string(memory.LinkContradicts))
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, string(memory.LinkContradicts))
	for _, id := range ids {
		args = append(args, id)
	}
	args = appendContradictionScopePredicate(&query, args, "o", ctx, in, authAt)
	args = appendGraphValidityPredicate(&query, args, "o", in, at)
	query.WriteString(`
		 ORDER BY e.candidate_id, e.other_id`)

	rows, err := s.db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list contradictors: %w", err)
	}
	defer rows.Close()

	var out []memory.Contradictor
	for rows.Next() {
		var candidateID string
		o := &memory.Observation{}
		d := newObsScanDest(o)
		if err := rows.Scan(append([]any{&candidateID}, d.args()...)...); err != nil {
			return nil, fmt.Errorf("scan contradictor: %w", err)
		}
		if err := d.finalise(); err != nil {
			return nil, err
		}
		out = append(out, memory.Contradictor{
			CandidateID: candidateID,
			Observation: *o,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if in.Scope == memory.ScopeCombined {
		extra, err := personalContradictorsForSearch(ctx, s.db, ids, in)
		if err != nil {
			return nil, err
		}
		out = append(out, extra...)
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].CandidateID != out[j].CandidateID {
				return out[i].CandidateID < out[j].CandidateID
			}
			return out[i].Observation.ID < out[j].Observation.ID
		})
	}
	return out, nil
}

// --- scanners -----------------------------------------------------------

type obsScanDest struct {
	o                         *memory.Observation
	sessID, project           *sql.NullString
	contentHash, structured   *sql.NullString
	rationale, embeddingModel *sql.NullString
	lastAcc, validUntil       *sql.NullTime
	invalidatedAt, expiresAt  *sql.NullTime
	lastExportedAt            *sql.NullTime
	tagsJSON                  *string
	embedding                 *[]byte
	sourceKind, trustTier     *string
	derivedFromJSON           *string
	pinned                    *int64
	topicKey                  *sql.NullString
	normalizedHash            *sql.NullString
	scope                     *string
	evidenceJSON              *string
	verificationJSON          *string
	verificationLegacy        *int64
}

type verificationProjectionJSON struct {
	Decision    string `json:"decision"`
	ReviewerID  string `json:"reviewer_id"`
	ContentHash string `json:"content_hash"`
	Revision    int    `json:"revision"`
	Project     string `json:"project"`
	AuthorID    string `json:"author_id"`
	Trusted     int    `json:"trusted"`
}

func newObsScanDest(o *memory.Observation) obsScanDest {
	return obsScanDest{
		o:                  o,
		sessID:             &sql.NullString{},
		project:            &sql.NullString{},
		contentHash:        &sql.NullString{},
		structured:         &sql.NullString{},
		rationale:          &sql.NullString{},
		embeddingModel:     &sql.NullString{},
		lastAcc:            &sql.NullTime{},
		validUntil:         &sql.NullTime{},
		invalidatedAt:      &sql.NullTime{},
		expiresAt:          &sql.NullTime{},
		lastExportedAt:     &sql.NullTime{},
		tagsJSON:           new(string),
		embedding:          new([]byte),
		sourceKind:         new(string),
		trustTier:          new(string),
		derivedFromJSON:    new(string),
		pinned:             new(int64),
		topicKey:           &sql.NullString{},
		normalizedHash:     &sql.NullString{},
		scope:              new(string),
		evidenceJSON:       new(string),
		verificationJSON:   new(string),
		verificationLegacy: new(int64),
	}
}

func (d obsScanDest) args() []any {
	return []any{
		&d.o.ID, d.sessID, &d.o.AgentID, d.project,
		&d.o.Title, &d.o.Content, &d.o.Type, d.tagsJSON, &d.o.Importance,
		&d.o.AccessCount, d.lastAcc,
		&d.o.CreatedAt, &d.o.ValidFrom, d.validUntil,
		d.invalidatedAt, d.expiresAt,
		d.contentHash, d.structured, d.rationale,
		d.embedding, d.embeddingModel, d.lastExportedAt,
		d.sourceKind, d.trustTier, d.derivedFromJSON,
		d.pinned, d.topicKey, d.normalizedHash, d.scope, d.evidenceJSON,
		d.verificationJSON, d.verificationLegacy,
	}
}

func (d obsScanDest) finalise() error {
	d.o.SessionID = d.sessID.String
	d.o.Project = d.project.String
	d.o.ContentHash = d.contentHash.String
	d.o.Structured = d.structured.String
	d.o.Rationale = d.rationale.String
	d.o.EmbeddingModel = d.embeddingModel.String
	d.o.LastAccessedAt = nullableTimePtr(*d.lastAcc)
	d.o.ValidUntil = nullableTimePtr(*d.validUntil)
	d.o.InvalidatedAt = nullableTimePtr(*d.invalidatedAt)
	d.o.ExpiresAt = nullableTimePtr(*d.expiresAt)
	d.o.LastExportedAt = nullableTimePtr(*d.lastExportedAt)
	d.o.Embedding = decodeVector(*d.embedding)
	_ = json.Unmarshal([]byte(*d.tagsJSON), &d.o.Tags)
	d.o.SourceKind = memory.SourceKind(*d.sourceKind)
	d.o.TrustTier = memory.TrustTier(*d.trustTier)
	_ = json.Unmarshal([]byte(*d.derivedFromJSON), &d.o.DerivedFrom)
	d.o.Pinned = *d.pinned != 0
	d.o.TopicKey = d.topicKey.String
	d.o.ContentHashNormalized = d.normalizedHash.String
	if *d.scope == string(memory.ScopePersonal) {
		d.o.Scope = memory.ScopePersonal
	}
	if err := json.Unmarshal([]byte(*d.evidenceJSON), &d.o.Evidence); err != nil {
		return fmt.Errorf("storage: decode evidence metadata: %w", err)
	}
	if len(d.o.Evidence) == 0 {
		d.o.Evidence = nil
	}
	d.o.LegacyBaseline = *d.verificationLegacy != 0
	if raw := *d.verificationJSON; raw != "" {
		var v verificationProjectionJSON
		if err := json.Unmarshal([]byte(raw), &v); err != nil {
			return fmt.Errorf("storage: decode verification projection: %w", err)
		}
		if v.Decision != "" {
			d.o.VerificationRevision = v.Revision
			switch v.Decision {
			case "approve":
				if v.Trusted != 0 && v.ContentHash == d.o.ContentHash &&
					v.Project == d.o.Project &&
					v.AuthorID == d.o.AgentID {
					d.o.VerificationStatus = memory.VerificationStatusApproved
					d.o.VerifiedBy = v.ReviewerID
				} else {
					d.o.VerificationStatus = memory.VerificationStatusStale
				}
			case "reject":
				d.o.VerificationStatus = memory.VerificationStatusRejected
			case "revoke":
				d.o.VerificationStatus = memory.VerificationStatusRevoked
			default:
				d.o.VerificationStatus = v.Decision
			}
		}
	}
	return nil
}

func scanObs(row scanner) (*memory.Observation, error) {
	o := &memory.Observation{}
	d := newObsScanDest(o)
	if err := row.Scan(d.args()...); err != nil {
		return nil, err
	}
	if err := d.finalise(); err != nil {
		return nil, err
	}
	return o, nil
}

func scanObsWithScore(row scanner) (*memory.Observation, float64, string, error) {
	o := &memory.Observation{}
	d := newObsScanDest(o)
	var score float64
	var snippet string
	args := append(d.args(), &score, &snippet)
	if err := row.Scan(args...); err != nil {
		return nil, 0, "", fmt.Errorf("scan: %w", err)
	}
	if err := d.finalise(); err != nil {
		return nil, 0, "", err
	}
	return o, score, snippet, nil
}

func scanObsList(rows *sql.Rows) ([]memory.Observation, error) {
	var out []memory.Observation
	for rows.Next() {
		o, err := scanObs(rows)
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		out = append(out, *o)
	}
	return out, rows.Err()
}

// --- helpers ------------------------------------------------------------

// pinnedInt maps the pinned flag to its SQLite INTEGER form (the column is
// INTEGER CHECK (pinned IN (0, 1))). The conversion is explicit so the
// driver never sees a bool and the CHECK stays trivially honest.
func pinnedInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// placeholders renders n bind markers ("?,?,?") for an IN clause.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// prefixed returns the column list with a table alias prefixed to each name.
func prefixed(alias, columns string) string {
	var out []string
	for _, raw := range strings.Split(columns, ",") {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		out = append(out, alias+"."+name)
	}
	return strings.Join(out, ", ")
}

func coalesceSliceStr(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func collectTopTags(ctx context.Context, db *dbHandle) []memory.TagCount {
	tagFilter := `scope = 'project' AND tags <> '[]'`
	if db.isPostgres() {
		tagFilter = `scope = 'project' AND tags <> '[]'::jsonb`
	}
	rows, err := db.QueryContext(ctx, `SELECT tags FROM observations WHERE `+tagFilter)
	if err != nil {
		return nil
	}
	defer rows.Close()

	counts := map[string]int64{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var tags []string
		if err := json.Unmarshal([]byte(raw), &tags); err != nil {
			continue
		}
		for _, t := range tags {
			counts[t]++
		}
	}

	out := make([]memory.TagCount, 0, len(counts))
	for tag, c := range counts {
		out = append(out, memory.TagCount{Tag: tag, Count: c})
	}
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j].Count > out[i].Count {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	if len(out) > 10 {
		out = out[:10]
	}
	return out
}

func collectRecentSessions(ctx context.Context, db *dbHandle, limit int) []memory.RecentSession {
	rows, err := db.QueryContext(ctx,
		`SELECT id, project, goal, started_at, ended_at
		   FROM sessions ORDER BY started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []memory.RecentSession
	for rows.Next() {
		var rs memory.RecentSession
		var project, goal sql.NullString
		var endedAt sql.NullTime
		if err := rows.Scan(&rs.ID, &project, &goal, &rs.StartedAt, &endedAt); err != nil {
			continue
		}
		rs.Project = project.String
		rs.Goal = goal.String
		rs.EndedAt = nullableTimePtr(endedAt)
		out = append(out, rs)
	}
	return out
}
