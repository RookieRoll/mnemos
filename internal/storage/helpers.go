package storage

import (
	"database/sql"
	"strings"
	"time"
)

func nullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableTime(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC()
}

func nullableTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// jsonQuote turns a tag into the substring we search for inside the
// JSON-encoded tags column (e.g. tag "go" → `"go"`).
func jsonQuote(s string) string {
	b := strings.Builder{}
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func rawQueryTerms(q string) []string {
	return strings.FieldsFunc(q, func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n'
	})
}

func stripFtsOperators(s string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '"', '(', ')', ':', '*':
			return -1
		}
		return r
	}, s)
}

// sqliteLiteralFilter keeps the original token-level OR: plain tokens use an
// FTS branch, while each literal token (% _ \) is constrained only by its own
// substring branch. SQLite FTS tokenizes those characters away, so e.g. 100%
// must not match 100 and a_b must not match ab, without requiring two distinct
// literal tokens to appear together in one row.
func sqliteLiteralFilter(query, ftsTable, rowidExpr string, columns []string) (string, []any) {
	var patterns, plain []string
	for _, raw := range rawQueryTerms(query) {
		tok := stripFtsOperators(raw)
		if tok == "" {
			continue
		}
		trimmed := strings.Trim(raw, "?,.;!\"'()*")
		if trimmed != "" && strings.ContainsAny(trimmed, `%_\`) {
			patterns = append(patterns, "%"+escapeLike(trimmed)+"%")
			continue
		}
		plain = append(plain, tok)
	}
	if len(patterns) == 0 {
		return "", nil
	}
	branches := make([]string, 0, len(patterns)+1)
	var args []any
	if len(plain) > 0 {
		branches = append(branches, rowidExpr+" IN (SELECT rowid FROM "+ftsTable+" WHERE "+ftsTable+" MATCH ?)")
		args = append(args, ftsEscape(strings.Join(plain, " ")))
	}
	for _, pat := range patterns {
		likes := make([]string, 0, len(columns))
		for _, col := range columns {
			likes = append(likes, col+" LIKE ? ESCAPE '\\'")
			args = append(args, pat)
		}
		branches = append(branches, "("+strings.Join(likes, " OR ")+")")
	}
	return " AND (" + strings.Join(branches, " OR ") + ")", args
}

// ftsEscape prepares a raw user query for FTS5 MATCH. Bare words are ORed;
// FTS5 operators from the caller are dropped to avoid injection. Each token
// is wrapped as a prefix query to match partial words.
func ftsEscape(q string) string {
	var out []string
	for _, raw := range rawQueryTerms(q) {
		tok := stripFtsOperators(raw)
		if tok == "" {
			continue
		}
		out = append(out, `"`+strings.ReplaceAll(tok, `"`, `""`)+`"`+`*`)
	}
	if len(out) == 0 {
		return `""`
	}
	return strings.Join(out, " OR ")
}
