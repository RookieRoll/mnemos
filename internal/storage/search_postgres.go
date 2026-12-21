package storage

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// pgTokens splits a raw query on Unicode whitespace (unicode.IsSpace) and drops
// FTS operator punctuation so user input cannot alter the query structure.
func pgTokens(q string) []string {
	var out []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, cur.String())
			cur.Reset()
		}
	}
	for _, r := range q {
		switch {
		case unicode.IsSpace(r):
			flush()
		case r == '"' || r == '(' || r == ')' || r == '*':
			// drop operator-ish characters from user input; ':' stays so Windows
			// drive paths remain literal in ILIKE (TS skips unsafe tokens).
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out
}

func escapeLike(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(s)
}

// pgTokenRegex builds a case-insensitive alternation that matches any token as
// a literal substring. Tokens contain no whitespace (pgTokens splits on every
// unicode.IsSpace rune), so a space-joined field haystack cannot match across
// field boundaries.
func pgTokenRegex(tokens []string) string {
	quoted := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		quoted = append(quoted, regexp.QuoteMeta(tok))
	}
	re := strings.Join(quoted, "|")
	if len(quoted) > 1 {
		re = "(" + re + ")"
	}
	return re
}

// pgExpandToken repeats every rune three times, matching the expanded-index
// haystack expression. A token of one or two runes then still yields a trigram
// while substring containment is preserved in both directions.
func pgExpandToken(tok string) string {
	if tok == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(tok) * 3)
	for _, r := range tok {
		b.WriteRune(r)
		b.WriteRune(r)
		b.WriteRune(r)
	}
	return b.String()
}

// pgSearchPredicate builds the match predicate for a space-joined field
// haystack. With pg_trgm enabled, ordinary tokens use the raw concatenated
// expression index; one- or two-rune tokens use a triple-expanded companion
// index so they still yield trigrams; LIKE metacharacter tokens stay raw so
// their escaped ILIKE recheck is cheap. Without pg_trgm it keeps the original
// regex predicate.
func pgSearchPredicate(fields []string, vectorCol string, tokens []string, tsq string, trgm bool) (string, []any) {
	if trgm {
		raw := strings.Join(fields, " || ' ' || ")
		rawHaystack := "(" + raw + ")"
		expandedHaystack := "regexp_replace(" + raw + `, '(.|\n)', '\1\1\1', 'g')`
		parts := make([]string, 0, len(tokens)+1)
		args := make([]any, 0, len(tokens)+1)
		for _, tok := range tokens {
			if strings.ContainsAny(tok, `%_\`) || utf8.RuneCountInString(tok) >= 3 {
				parts = append(parts, rawHaystack+` ILIKE ? ESCAPE '\'`)
				args = append(args, "%"+escapeLike(tok)+"%")
			} else {
				parts = append(parts, expandedHaystack+` ILIKE ? ESCAPE '\'`)
				args = append(args, "%"+escapeLike(pgExpandToken(tok))+"%")
			}
		}
		if tsq != "" {
			parts = append(parts, vectorCol+` @@ to_tsquery('simple', ?)`)
			args = append(args, tsq)
		}
		return "(" + strings.Join(parts, " OR ") + ")", args
	}
	cond := "(" + strings.Join(fields, " || ' ' || ") + ") ~* ?"
	args := []any{pgTokenRegex(tokens)}
	if tsq != "" {
		cond += " OR " + vectorCol + ` @@ to_tsquery('simple', ?)`
		args = append(args, tsq)
	}
	return "(" + cond + ")", args
}

func pgTSQuery(tokens []string) string {
	var terms []string
	for _, tok := range tokens {
		clean := strings.Map(func(r rune) rune {
			switch r {
			case '&', '|', '!', '(', ')', '<', '>', ':', '\'', '\\', '*', '%', '_', '?', ' ':
				return -1
			}
			return r
		}, tok)
		// Any character stripped above makes the full-text term a distortion of
		// the user's literal token (a_b -> ab, 100% -> 100); leave that token to
		// the escaped ILIKE branch and emit no full-text OR condition for it.
		if clean != "" && clean == tok {
			terms = append(terms, clean+":*")
		}
	}
	return strings.Join(terms, " | ")
}

func pgSnippet(title, content string, tokens []string, maxRunes int) string {
	text := content
	lowText := strings.ToLower(text)
	best := -1
	for _, tok := range tokens {
		needle := strings.ToLower(tok)
		if needle == "" {
			continue
		}
		if idx := strings.Index(lowText, needle); idx >= 0 && (best < 0 || idx < best) {
			best = idx
		}
	}
	if best < 0 {
		lowTitle := strings.ToLower(title)
		for _, tok := range tokens {
			if needle := strings.ToLower(tok); needle != "" && strings.Contains(lowTitle, needle) {
				text = title + ": " + content
				best = 0
				break
			}
		}
	}
	if maxRunes <= 0 {
		maxRunes = 160
	}
	runes := []rune(text)
	if best < 0 {
		if len(runes) <= maxRunes {
			return string(runes)
		}
		return string(runes[:maxRunes]) + "…"
	}
	prefixLen := utf8.RuneCountInString(text[:best])
	start := prefixLen - maxRunes/3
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

func (s *obsStore) searchPostgres(ctx context.Context, in memory.SearchInput, limit int, asOf, authAt time.Time) ([]memory.SearchResult, error) {
	if in.Scope == memory.ScopePersonal {
		return personalSearch(ctx, s.db, in, limit, asOf)
	}
	tokens := pgTokens(in.Query)
	if len(tokens) == 0 {
		return nil, nil
	}
	var scoreParts []string
	var args []any
	for _, tok := range tokens {
		pat := "%" + escapeLike(tok) + "%"
		scoreParts = append(scoreParts, `(CASE WHEN o.title ILIKE ? ESCAPE '\' THEN 6.0 ELSE 0 END + CASE WHEN o.content ILIKE ? ESCAPE '\' THEN 2.0 ELSE 0 END + CASE WHEN o.tags::text ILIKE ? ESCAPE '\' THEN 1.0 ELSE 0 END)`)
		args = append(args, pat, pat, pat)
	}
	tsq := pgTSQuery(tokens)
	if tsq != "" {
		scoreParts = append(scoreParts, `ts_rank_cd(o.search_vector, to_tsquery('simple', ?)) * 3.0`)
		args = append(args, tsq)
	}
	var sb strings.Builder
	predicate, matchArgs := pgSearchPredicate([]string{"o.title", "o.content", "o.tags::text"}, "o.search_vector", tokens, tsq, s.db.trgm)
	sb.WriteString(`SELECT ` + s.db.observationProjection("o") + `, (` + strings.Join(scoreParts, " + ") + `) AS score, '' AS snip FROM observations o WHERE ` + predicate)
	args = append(args, matchArgs...)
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
		sb.WriteString(` AND o.valid_from <= ? AND (o.invalidated_at IS NULL OR o.invalidated_at > ?)`)
		args = append(args, asOf.UTC(), asOf.UTC())
		sb.WriteString(` AND (o.valid_until IS NULL OR o.valid_until > ?)`)
		args = append(args, asOf.UTC())
		sb.WriteString(` AND (o.expires_at IS NULL OR o.expires_at > ?)`)
		args = append(args, asOf.UTC())
	}
	if !in.IncludeRaw {
		sb.WriteString(` AND o.trust_tier != 'raw'`)
	}
	for _, tag := range in.Tags {
		sb.WriteString(` AND ` + s.db.tagExistsPredicate("o"))
		args = append(args, tag)
	}
	if in.Scope == memory.ScopeCombined {
		// Rank project candidates by the same final comparable lexical score as
		// personal candidates before LIMIT; ts_rank/BM25 ordering here would
		// truncate an older strong match before the unified merge.
		tokens, exact := personalSearchTokens(in.Query)
		orderExpr, orderArgs := lexicalScoreSQL("o", tokens, exact)
		sb.WriteString(` ORDER BY (` + orderExpr + `) DESC, o.created_at DESC, o.id ASC LIMIT ?`)
		args = append(args, orderArgs...)
		args = append(args, limit)
	} else {
		sb.WriteString(` ORDER BY score DESC, o.created_at DESC, o.id LIMIT ?`)
		args = append(args, limit)
	}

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
		if snippet == "" {
			snippet = pgSnippet(o.Title, o.Content, tokens, 160)
		}
		results = append(results, memory.SearchResult{
			Observation: *o,
			Score:       score,
			BM25:        score,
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

func (s *obsStore) listByTitleSimilarityPostgres(ctx context.Context, agentID, title string, limit int) ([]memory.Observation, error) {
	tokens := pgTokens(title)
	if len(tokens) == 0 {
		return nil, nil
	}
	var sb strings.Builder
	args := []any{agentID}
	sb.WriteString(`SELECT ` + s.db.observationProjection("o") + ` FROM observations o WHERE o.agent_id = ? AND o.scope = 'project' AND (`)
	var conds []string
	for _, tok := range tokens {
		pat := "%" + escapeLike(tok) + "%"
		conds = append(conds, `o.title ILIKE ? ESCAPE '\'`)
		args = append(args, pat)
	}
	tsq := pgTSQuery(tokens)
	if tsq != "" {
		conds = append(conds, `o.search_vector @@ to_tsquery('simple', ?)`)
		args = append(args, tsq)
	}
	sb.WriteString(strings.Join(conds, " OR ") + `) ORDER BY `)
	// Score title matches ahead of body-only matches.
	var scoreArgs []any
	var scoreParts []string
	for _, tok := range tokens {
		pat := "%" + escapeLike(tok) + "%"
		scoreParts = append(scoreParts, `CASE WHEN o.title ILIKE ? ESCAPE '\' THEN 6.0 ELSE 0 END`)
		scoreArgs = append(scoreArgs, pat)
	}
	if tsq != "" {
		scoreParts = append(scoreParts, `ts_rank_cd(o.search_vector, to_tsquery('simple', ?)) * 3.0`)
		scoreArgs = append(scoreArgs, tsq)
	}
	// Placeholders in SELECT/WHERE precede ORDER BY in the SQL text, so put
	// WHERE args first, then ORDER BY args, then the limit.
	args = append(args, scoreArgs...)
	sb.WriteString(strings.Join(scoreParts, " + ") + ` DESC, o.created_at DESC, o.id LIMIT ?`)
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("similarity search: %w", err)
	}
	defer rows.Close()
	return scanObsList(rows)
}
