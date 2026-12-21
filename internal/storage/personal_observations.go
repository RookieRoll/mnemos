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
	"github.com/polyxmedia/mnemos/internal/cue"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// Personal observations never touch the shared observations/evidence/cues/
// links tables. These helpers keep every personal read and write on the
// dedicated private tables, reusing the shared observation scanner.

func writePersonalObservationTx(ctx context.Context, tx *sql.Tx, o *memory.Observation) error {
	if o == nil || o.ID == "" {
		return fmt.Errorf("storage: personal observation ID is required")
	}
	if o.Scope != memory.ScopePersonal {
		return fmt.Errorf("storage: personal observation requires personal scope")
	}
	if o.Project != "" || o.SessionID != "" {
		return fmt.Errorf("storage: personal observation cannot carry project or session: %w", access.ErrDenied)
	}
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
		return fmt.Errorf("storage: encode personal tags: %w", err)
	}
	parents, err := json.Marshal(coalesceSliceStr(o.DerivedFrom))
	if err != nil {
		return fmt.Errorf("storage: encode personal parents: %w", err)
	}
	var collision int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM observations WHERE id=?`, o.ID).Scan(&collision); err != nil {
		return fmt.Errorf("storage: check personal ID namespace: %w", err)
	}
	if collision > 0 {
		return fmt.Errorf("storage: personal observation ID collides with project data: %w", memory.ErrConflict)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO personal_observations(
		id,agent_id,title,content,obs_type,tags,importance,access_count,last_accessed_at,
		created_at,valid_from,valid_until,invalidated_at,expires_at,content_hash,
		structured,rationale,embedding,embedding_model,last_exported_at,
		source_kind,trust_tier,derived_from,pinned,topic_key,content_hash_normalized
	) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		o.ID, o.AgentID, o.Title, o.Content, string(o.Type), string(tags), o.Importance,
		o.AccessCount, nullableTime(o.LastAccessedAt), o.CreatedAt.UTC(), o.ValidFrom.UTC(),
		nullableTime(o.ValidUntil), nullableTime(o.InvalidatedAt), nullableTime(o.ExpiresAt),
		nullableStr(o.ContentHash), nullableStr(o.Structured), nullableStr(o.Rationale),
		encodeVector(o.Embedding), nullableStr(o.EmbeddingModel), nullableTime(o.LastExportedAt),
		string(o.SourceKind), string(o.TrustTier), string(parents), pinnedInt(o.Pinned),
		nullableStr(o.TopicKey), nullableStr(o.ContentHashNormalized)); err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("storage: personal observation already exists: %w", memory.ErrConflict)
		}
		return fmt.Errorf("storage: insert personal observation: %w", err)
	}
	return writePersonalEvidenceTx(ctx, tx, o.ID, o.Evidence)
}

func writePersonalEvidenceTx(ctx context.Context, tx *sql.Tx, id string, refs []memory.EvidenceReference) error {
	for _, ref := range refs {
		var checked any
		if ref.CheckedAt != nil {
			checked = ref.CheckedAt.UTC().Format(time.RFC3339Nano)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO personal_observation_evidence(observation_id,evidence_key,locator,relation,revision,selector,fingerprint,status,checked_at) VALUES(?,?,?,?,?,?,?,?,?) ON CONFLICT(observation_id,evidence_key) DO NOTHING`,
			id, ref.Key, ref.Locator, ref.Relation, ref.Revision, ref.Selector, ref.Fingerprint, ref.Status, checked); err != nil {
			return fmt.Errorf("storage: insert personal evidence: %w", err)
		}
	}
	return nil
}

func writePersonalCuesTx(ctx context.Context, tx *sql.Tx, d *dbHandle, observationID string, cues []string, now time.Time) error {
	for _, raw := range cues {
		parsed, err := cue.Parse(raw)
		if err != nil {
			return fmt.Errorf("storage: invalid cue: %w", err)
		}
		if _, err := tx.ExecContext(ctx, d.insertIgnoreSQL(`INSERT OR IGNORE INTO personal_observation_cues(observation_id,cue,created_at) VALUES(?,?,?)`), observationID, parsed.String(), now.UTC()); err != nil {
			return fmt.Errorf("storage: write personal cue for %s: %w", observationID, err)
		}
	}
	return nil
}

func getPersonalObservation(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, db *dbHandle, id, agentID string) (*memory.Observation, error) {
	query := db.selectPersonalObsSQL() + ` WHERE po.id=?`
	args := []any{id}
	if agentID != "" {
		query += ` AND po.agent_id=?`
		args = append(args, agentID)
	}
	o, err := scanObs(q.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, memory.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("storage: get personal observation: %w", err)
	}
	return o, nil
}

func scanPersonalList(rows *sql.Rows) ([]memory.Observation, error) { return scanObsList(rows) }

func personalSearchTokens(query string) ([]string, string) {
	exact := strings.ToLower(strings.TrimSpace(query))
	return strings.Fields(exact), exact
}

// lexicalScoreSQL builds the bound-parameter SQL expression equivalent to
// personalLexicalScore for prefix-qualified observation columns. SQLite and
// PostgreSQL use the same expression so a domain can rank its candidates by
// the final cross-domain comparable score BEFORE applying LIMIT.
func lexicalScoreSQL(prefix string, tokens []string, exact string) (string, []any) {
	col := func(name string) string {
		if prefix == "" {
			return name
		}
		return prefix + "." + name
	}
	parts := make([]string, 0, len(tokens)+1)
	args := make([]any, 0, len(tokens)*3+1)
	for _, tok := range tokens {
		pat := "%" + escapeLike(tok) + "%"
		parts = append(parts, `(CASE WHEN LOWER(`+col("title")+`) LIKE ? ESCAPE '\' THEN 6.0 ELSE 0 END + CASE WHEN LOWER(`+col("content")+`) LIKE ? ESCAPE '\' THEN 2.0 ELSE 0 END + CASE WHEN LOWER(CAST(`+col("tags")+` AS TEXT)) LIKE ? ESCAPE '\' THEN 1.0 ELSE 0 END)`)
		args = append(args, pat, pat, pat)
	}
	parts = append(parts, `CASE WHEN LOWER(TRIM(`+col("title")+`)) = ? THEN 8.0 ELSE 0 END`)
	args = append(args, exact)
	return strings.Join(parts, " + "), args
}

// personalLexicalScore is the shared SQLite/PostgreSQL lexical relevance scale
// (title 6, body 2, tags 1 per query token, plus an exact-title bonus). It is
// used for personal ranking and for cross-domain combined ranking so personal
// rows and shared project/global rows are ordered on a comparable scale.
func personalLexicalScore(o memory.Observation, tokens []string, exact string) float64 {
	score := 0.0
	lowerTitle := strings.ToLower(o.Title)
	lowerContent := strings.ToLower(o.Content)
	lowerTags := strings.ToLower(strings.Join(o.Tags, " "))
	for _, tok := range tokens {
		if strings.Contains(lowerTitle, tok) {
			score += 6.0
		}
		if strings.Contains(lowerContent, tok) {
			score += 2.0
		}
		if strings.Contains(lowerTags, tok) {
			score += 1.0
		}
	}
	if exact != "" && strings.ToLower(strings.TrimSpace(o.Title)) == exact {
		score += 8.0
	}
	return score
}

func personalSearch(ctx context.Context, db *dbHandle, in memory.SearchInput, limit int, asOf time.Time) ([]memory.SearchResult, error) {
	if strings.TrimSpace(in.AgentID) == "" {
		return nil, nil
	}
	tokens, exact := personalSearchTokens(in.Query)
	if len(tokens) == 0 {
		return nil, nil
	}
	var sb strings.Builder
	sb.WriteString(db.selectPersonalObsSQL())
	sb.WriteString(` WHERE po.agent_id = ?`)
	args := []any{in.AgentID}
	for _, tok := range tokens {
		sb.WriteString(` AND LOWER(po.title || ' ' || po.content || ' ' || CAST(po.tags AS TEXT)) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeLike(tok)+"%")
	}
	if in.TopicKey != "" {
		sb.WriteString(` AND po.topic_key = ?`)
		args = append(args, in.TopicKey)
	}
	if in.Type != "" {
		sb.WriteString(` AND po.obs_type = ?`)
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		sb.WriteString(` AND po.importance >= ?`)
		args = append(args, in.MinImportance)
	}
	if !in.IncludeStale {
		sb.WriteString(` AND po.valid_from <= ? AND (po.invalidated_at IS NULL OR po.invalidated_at > ?)`)
		args = append(args, asOf.UTC(), asOf.UTC())
		sb.WriteString(` AND (po.valid_until IS NULL OR po.valid_until > ?)`)
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (po.expires_at IS NULL OR po.expires_at > ?)`)
		args = append(args, asOf.UTC())
	}
	if !in.IncludeRaw {
		sb.WriteString(` AND po.trust_tier != 'raw'`)
	}
	for _, tag := range in.Tags {
		sb.WriteString(` AND ` + db.tagExistsPredicate("po"))
		args = append(args, tag)
	}
	// Rank by relevance BEFORE applying LIMIT; otherwise newer weak matches can
	// evict an older exact-title row before scoring. The tie-breakers make
	// repeated calls/limits produce stable prefixes. The expression is shared
	// with the unified cross-domain candidate ranking.
	scoreExpr, scoreArgs := lexicalScoreSQL("po", tokens, exact)
	args = append(args, scoreArgs...)
	sb.WriteString(` ORDER BY (` + scoreExpr + `) DESC, po.created_at DESC, po.id ASC LIMIT ?`)
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("search personal observations: %w", err)
	}
	defer rows.Close()
	list, err := scanPersonalList(rows)
	if err != nil {
		return nil, err
	}
	out := make([]memory.SearchResult, 0, len(list))
	for i := range list {
		o := list[i]
		score := personalLexicalScore(o, tokens, exact)
		out = append(out, memory.SearchResult{
			Observation: o, Score: score, BM25: score,
			Snippet: personalSnippet(o.Content, tokens, 160),
		})
	}
	return out, nil
}

func personalSnippet(content string, tokens []string, maxRunes int) string {
	text := content
	low := strings.ToLower(text)
	best := -1
	for _, tok := range tokens {
		if idx := strings.Index(low, tok); idx >= 0 && (best < 0 || idx < best) {
			best = idx
		}
	}
	runes := []rune(text)
	if len(runes) <= maxRunes {
		return text
	}
	if best < 0 {
		return string(runes[:maxRunes]) + "…"
	}
	start := len([]rune(text[:best])) - maxRunes/3
	if start < 0 {
		start = 0
	}
	end := start + maxRunes
	if end > len(runes) {
		end = len(runes)
	}
	s := string(runes[start:end])
	if start > 0 {
		s = "…" + s
	}
	if end < len(runes) {
		s += "…"
	}
	return s
}

func mergeScopedSearchResults(base, extra []memory.SearchResult, limit int, query string) []memory.SearchResult {
	if len(base) == 0 && len(extra) == 0 {
		return nil
	}
	tokens, exact := personalSearchTokens(query)
	byID := make(map[string]int, len(base))
	merged := make([]memory.SearchResult, 0, len(base)+len(extra))
	add := func(r memory.SearchResult) {
		score := personalLexicalScore(r.Observation, tokens, exact)
		r.BM25 = score
		r.Score = score
		if idx, ok := byID[r.Observation.ID]; ok {
			if score > personalLexicalScore(merged[idx].Observation, tokens, exact) {
				merged[idx] = r
			}
			return
		}
		byID[r.Observation.ID] = len(merged)
		merged = append(merged, r)
	}
	for _, r := range base {
		add(r)
	}
	for _, r := range extra {
		add(r)
	}
	sort.SliceStable(merged, func(i, j int) bool {
		if merged[i].BM25 != merged[j].BM25 {
			return merged[i].BM25 > merged[j].BM25
		}
		if !merged[i].Observation.CreatedAt.Equal(merged[j].Observation.CreatedAt) {
			return merged[i].Observation.CreatedAt.After(merged[j].Observation.CreatedAt)
		}
		return merged[i].Observation.ID < merged[j].Observation.ID
	})
	if limit > 0 && len(merged) > limit {
		merged = merged[:limit]
	}
	return merged
}

func personalListEmbeddings(ctx context.Context, db *dbHandle, in memory.SearchInput, asOf time.Time) ([]memory.Observation, error) {
	if strings.TrimSpace(in.AgentID) == "" {
		return nil, nil
	}
	var sb strings.Builder
	sb.WriteString(db.selectPersonalObsSQL())
	sb.WriteString(` WHERE po.agent_id = ? AND po.embedding IS NOT NULL`)
	args := []any{in.AgentID}
	if in.TopicKey != "" {
		sb.WriteString(` AND po.topic_key = ?`)
		args = append(args, in.TopicKey)
	}
	if in.Type != "" {
		sb.WriteString(` AND po.obs_type = ?`)
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		sb.WriteString(` AND po.importance >= ?`)
		args = append(args, in.MinImportance)
	}
	if !in.IncludeStale {
		sb.WriteString(` AND po.valid_from <= ? AND (po.invalidated_at IS NULL OR po.invalidated_at > ?)`)
		args = append(args, asOf.UTC(), asOf.UTC())
		sb.WriteString(` AND (po.valid_until IS NULL OR po.valid_until > ?)`)
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (po.expires_at IS NULL OR po.expires_at > ?)`)
		args = append(args, asOf.UTC())
	}
	if !in.IncludeRaw {
		sb.WriteString(` AND po.trust_tier != 'raw'`)
	}
	for _, tag := range in.Tags {
		sb.WriteString(` AND ` + db.tagExistsPredicate("po"))
		args = append(args, tag)
	}
	sb.WriteString(` ORDER BY po.created_at DESC, po.id`)
	rows, err := db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list personal embeddings: %w", err)
	}
	defer rows.Close()
	return scanPersonalList(rows)
}

func personalReadFilter(in memory.ScopedReadInput) (string, []any, error) {
	if strings.TrimSpace(in.AgentID) == "" {
		return "", nil, fmt.Errorf("storage: personal read needs agent: %w", memory.ErrInvalidReadInput)
	}
	at := in.AsOf
	if at.IsZero() {
		at = in.Now
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	where := `po.agent_id = ?`
	args := []any{in.AgentID}
	if !in.IncludeRaw {
		where += ` AND po.trust_tier != 'raw'`
	}
	if !in.IncludeStale {
		where += ` AND po.valid_from <= ? AND (po.invalidated_at IS NULL OR po.invalidated_at > ?) AND (po.valid_until IS NULL OR po.valid_until > ?) AND (po.expires_at IS NULL OR po.expires_at > ?)`
		args = append(args, at.UTC(), at.UTC(), at.UTC(), at.UTC())
	}
	return where, args, nil
}

func personalNeighborsForSearch(ctx context.Context, db *dbHandle, ids []string, in memory.SearchInput, perParent int) ([]memory.Neighbour, error) {
	if len(ids) == 0 || strings.TrimSpace(in.AgentID) == "" {
		return nil, nil
	}
	at := graphSearchInstant(in)
	ph := placeholders(len(ids))
	var query strings.Builder
	query.WriteString(`SELECT e.parent_id, ` + db.personalObservationProjection("o") + `
		FROM (
		  SELECT l.source_id AS parent_id, l.target_id AS nb_id FROM personal_observation_links l WHERE l.link_type = ? AND l.source_id IN (` + ph + `)
		  UNION
		  SELECT l.target_id, l.source_id FROM personal_observation_links l WHERE l.link_type = ? AND l.target_id IN (` + ph + `)
		  UNION
		  SELECT c.id, je.value FROM personal_observations c, ` + db.derivedFromElem("c") + ` WHERE c.id IN (` + ph + `)
		  UNION
		  SELECT je.value, d.id FROM personal_observations d, ` + db.derivedFromElem("d") + ` WHERE je.value IN (` + ph + `)
		) e JOIN personal_observations o ON o.id = e.nb_id
		WHERE o.agent_id = ?`)
	args := []any{string(memory.LinkRefines)}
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
	args = append(args, in.AgentID)
	if !in.IncludeRaw {
		query.WriteString(` AND o.trust_tier != 'raw'`)
	}
	if !in.IncludeStale {
		query.WriteString(` AND o.valid_from <= ? AND o.invalidated_at IS NULL AND (o.valid_until IS NULL OR o.valid_until > ?) AND (o.expires_at IS NULL OR o.expires_at > ?)`)
		args = append(args, at.UTC(), at.UTC(), at.UTC())
	}
	if in.Type != "" {
		query.WriteString(` AND o.obs_type = ?`)
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		query.WriteString(` AND o.importance >= ?`)
		args = append(args, in.MinImportance)
	}
	if in.TopicKey != "" {
		query.WriteString(` AND o.topic_key = ?`)
		args = append(args, in.TopicKey)
	}
	for _, tag := range in.Tags {
		query.WriteString(` AND ` + db.tagExistsPredicate("o"))
		args = append(args, tag)
	}
	query.WriteString(` ORDER BY e.parent_id, o.created_at, o.id`)
	rows, err := db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list personal neighbours: %w", err)
	}
	defer rows.Close()
	counts := map[string]int{}
	var out []memory.Neighbour
	for rows.Next() {
		var parentID string
		o := &memory.Observation{}
		d := newObsScanDest(o)
		if err := rows.Scan(append([]any{&parentID}, d.args()...)...); err != nil {
			return nil, fmt.Errorf("scan personal neighbour: %w", err)
		}
		if err := d.finalise(); err != nil {
			return nil, err
		}
		if perParent > 0 && counts[parentID] >= perParent {
			continue
		}
		counts[parentID]++
		out = append(out, memory.Neighbour{ParentID: parentID, Observation: *o})
	}
	return out, rows.Err()
}

func personalContradictorsForSearch(ctx context.Context, db *dbHandle, ids []string, in memory.SearchInput) ([]memory.Contradictor, error) {
	if len(ids) == 0 || strings.TrimSpace(in.AgentID) == "" {
		return nil, nil
	}
	at := graphSearchInstant(in)
	ph := placeholders(len(ids))
	var query strings.Builder
	query.WriteString(`SELECT e.candidate_id, ` + db.personalObservationProjection("o") + `
		FROM (
		  SELECT source_id AS candidate_id, target_id AS other_id FROM personal_observation_links WHERE link_type = ? AND source_id IN (` + ph + `)
		  UNION
		  SELECT target_id AS candidate_id, source_id AS other_id FROM personal_observation_links WHERE link_type = ? AND target_id IN (` + ph + `)
		) e JOIN personal_observations o ON o.id = e.other_id
		WHERE o.agent_id = ?`)
	args := []any{string(memory.LinkContradicts)}
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, string(memory.LinkContradicts))
	for _, id := range ids {
		args = append(args, id)
	}
	args = append(args, in.AgentID)
	if !in.IncludeRaw {
		query.WriteString(` AND o.trust_tier != 'raw'`)
	}
	if !in.IncludeStale {
		query.WriteString(` AND o.valid_from <= ? AND o.invalidated_at IS NULL AND (o.valid_until IS NULL OR o.valid_until > ?) AND (o.expires_at IS NULL OR o.expires_at > ?)`)
		args = append(args, at.UTC(), at.UTC(), at.UTC())
	}
	if in.Type != "" {
		query.WriteString(` AND o.obs_type = ?`)
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		query.WriteString(` AND o.importance >= ?`)
		args = append(args, in.MinImportance)
	}
	if in.TopicKey != "" {
		query.WriteString(` AND o.topic_key = ?`)
		args = append(args, in.TopicKey)
	}
	for _, tag := range in.Tags {
		query.WriteString(` AND ` + db.tagExistsPredicate("o"))
		args = append(args, tag)
	}
	query.WriteString(` ORDER BY e.candidate_id, e.other_id`)
	rows, err := db.QueryContext(ctx, query.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("list personal contradictors: %w", err)
	}
	defer rows.Close()
	var out []memory.Contradictor
	for rows.Next() {
		var candidateID string
		o := &memory.Observation{}
		d := newObsScanDest(o)
		if err := rows.Scan(append([]any{&candidateID}, d.args()...)...); err != nil {
			return nil, fmt.Errorf("scan personal contradictor: %w", err)
		}
		if err := d.finalise(); err != nil {
			return nil, err
		}
		out = append(out, memory.Contradictor{CandidateID: candidateID, Observation: *o})
	}
	return out, rows.Err()
}
