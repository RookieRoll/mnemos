package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/native"
)

// Native returns the native-note index backed by this DB.
func (d *DB) Native() native.Store { return &nativeStore{db: d.sql} }

type nativeStore struct{ db *dbHandle }

func (s *nativeStore) ClearRoot(ctx context.Context, root string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM native_docs WHERE root=?`, root); err != nil {
		return fmt.Errorf("storage: clear native root: %w", err)
	}
	return nil
}

// nameWeight and descriptionWeight make a note whose name or description
// matches outrank one that merely mentions the word in its body. Name and
// description are what a note's author wrote to say what it is about.
const (
	nameWeight        = 6.0
	descriptionWeight = 4.0
	bodyWeight        = 1.0
)

func (s *nativeStore) FileStates(ctx context.Context, root string) (map[string]native.FileState, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, size, modified_at FROM native_docs WHERE root = ?`, root)
	if err != nil {
		return nil, fmt.Errorf("native file states: %w", err)
	}
	defer rows.Close()

	out := map[string]native.FileState{}
	for rows.Next() {
		var path string
		var state native.FileState
		if err := rows.Scan(&path, &state.Size, &state.ModifiedAt); err != nil {
			return nil, fmt.Errorf("scan native file state: %w", err)
		}
		state.ModifiedAt = state.ModifiedAt.UTC()
		out[path] = state
	}
	return out, rows.Err()
}

func (s *nativeStore) Apply(ctx context.Context, docs []native.Doc, removed []string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("native apply: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, path := range removed {
		if _, err := tx.ExecContext(ctx, `DELETE FROM native_docs WHERE path = ?`, path); err != nil {
			return fmt.Errorf("native remove %s: %w", path, err)
		}
	}
	for _, d := range docs {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO native_docs
				(id, path, root, project, name, description, doc_type, body, size, modified_at, indexed_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(root,path) DO UPDATE SET
				root=excluded.root, project=excluded.project, name=excluded.name,
				description=excluded.description, doc_type=excluded.doc_type, body=excluded.body,
				size=excluded.size, modified_at=excluded.modified_at, indexed_at=excluded.indexed_at`,
			d.ID, d.Path, d.Root, d.Project, d.Name, d.Description, d.DocType, d.Body,
			d.Size, d.ModifiedAt.UTC(), now.UTC()); err != nil {
			return fmt.Errorf("native upsert %s: %w", d.Path, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("native apply: commit: %w", err)
	}
	return nil
}

const nativeColumns = `d.id, d.path, d.root, d.project, d.name, d.description, d.doc_type, d.body, d.size, d.modified_at`

func scanNativeDoc(dest *native.Doc) []any {
	return []any{
		&dest.ID, &dest.Path, &dest.Root, &dest.Project, &dest.Name,
		&dest.Description, &dest.DocType, &dest.Body, &dest.Size, &dest.ModifiedAt,
	}
}

func (s *nativeStore) Search(ctx context.Context, query string, roots []string, project string, crossProject bool, limit int) ([]native.Hit, error) {
	if len(roots) == 0 {
		return nil, nil
	}
	var querySQL string
	var args []any
	var pgSearchTokens []string
	if s.db.isPostgres() {
		pgSearchTokens = pgTokens(query)
		if len(pgSearchTokens) == 0 {
			return nil, nil
		}
		var scoreParts, matchParts []string
		for _, tok := range pgSearchTokens {
			pat := "%" + escapeLike(tok) + "%"
			scoreParts = append(scoreParts, `(CASE WHEN d.name ILIKE ? ESCAPE '\' THEN 6.0 ELSE 0 END + CASE WHEN d.description ILIKE ? ESCAPE '\' THEN 4.0 ELSE 0 END + CASE WHEN d.body ILIKE ? ESCAPE '\' THEN 1.0 ELSE 0 END)`)
			args = append(args, pat, pat, pat)
		}
		tsq := pgTSQuery(pgSearchTokens)
		if tsq != "" {
			scoreParts = append(scoreParts, `ts_rank_cd(d.search_vector, to_tsquery('simple', ?)) * 6.0`)
			args = append(args, tsq)
		}
		for _, tok := range pgSearchTokens {
			pat := "%" + escapeLike(tok) + "%"
			matchParts = append(matchParts, `(d.name ILIKE ? ESCAPE '\' OR d.description ILIKE ? ESCAPE '\' OR d.body ILIKE ? ESCAPE '\')`)
			args = append(args, pat, pat, pat)
		}
		if tsq != "" {
			matchParts = append(matchParts, `d.search_vector @@ to_tsquery('simple', ?)`)
			args = append(args, tsq)
		}
		filter := ""
		if !crossProject {
			filter = " AND d.project=?"
		}
		querySQL = `
		SELECT ` + nativeColumns + `,
		       -(` + strings.Join(scoreParts, " + ") + `) AS score,
		       '' AS snip
		  FROM native_docs d
		 WHERE (` + strings.Join(matchParts, " OR ") + `)
		   AND d.root IN (` + placeholders(len(roots)) + `)` + filter + `
		 ORDER BY score ASC LIMIT ?`
		args = append(args, stringArgs(roots)...)
		if !crossProject {
			args = append(args, project)
		}
		args = append(args, limit)
	} else {
		args = []any{nameWeight, descriptionWeight, bodyWeight, ftsEscape(query)}
		literalFilter := ""
		for _, pat := range literalLikePatterns(query) {
			literalFilter += ` AND (d.name LIKE ? ESCAPE '\' OR d.description LIKE ? ESCAPE '\' OR d.body LIKE ? ESCAPE '\')`
			args = append(args, pat, pat, pat)
		}
		args = append(args, stringArgs(roots)...)
		filter := ""
		if !crossProject {
			filter = " AND d.project=?"
			args = append(args, project)
		}
		args = append(args, limit)
		querySQL = `
		SELECT ` + nativeColumns + `,
		       bm25(native_docs_fts, ?, ?, ?) AS score,
		       snippet(native_docs_fts, 2, '', '', '…', 24) AS snip
		  FROM native_docs_fts
		  JOIN native_docs d ON d.rowid = native_docs_fts.rowid
		 WHERE native_docs_fts MATCH ?` + literalFilter + `
		   AND d.root IN (` + placeholders(len(roots)) + `)` + filter + `
		 ORDER BY score LIMIT ?`
	}
	rows, err := s.db.QueryContext(ctx, querySQL, args...)
	if err != nil {
		return nil, fmt.Errorf("native search: %w", err)
	}
	defer rows.Close()

	var out []native.Hit
	for rows.Next() {
		var h native.Hit
		dest := append(scanNativeDoc(&h.Doc), &h.Score, &h.Snippet)
		if err := rows.Scan(dest...); err != nil {
			return nil, fmt.Errorf("scan native hit: %w", err)
		}
		h.Score = -h.Score // bm25() is negative, lower is better
		if h.Snippet == "" && len(pgSearchTokens) > 0 {
			h.Snippet = pgSnippet(h.Name, h.Body, pgSearchTokens, 120)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

func (s *nativeStore) Get(ctx context.Context, id string, roots []string, project string, crossProject bool) (*native.Doc, error) {
	if len(roots) == 0 {
		return nil, native.ErrNotFound
	}
	args := append([]any{id}, stringArgs(roots)...)
	filter := ""
	if !crossProject {
		filter = " AND d.project=?"
		args = append(args, project)
	}
	var doc native.Doc
	err := s.db.QueryRowContext(ctx, `
		SELECT `+nativeColumns+` FROM native_docs d
		 WHERE d.id = ? AND d.root IN (`+placeholders(len(roots))+`)`+filter, args...).
		Scan(scanNativeDoc(&doc)...)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, native.ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("native get: %w", err)
	}
	return &doc, nil
}

func (s *nativeStore) Counts(ctx context.Context, roots []string) (notes, repos int, err error) {
	if len(roots) == 0 {
		return 0, 0, nil
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COUNT(DISTINCT project) FROM native_docs
		 WHERE root IN (`+placeholders(len(roots))+`)`, stringArgs(roots)...).Scan(&notes, &repos)
	if err != nil {
		return 0, 0, fmt.Errorf("native counts: %w", err)
	}
	return notes, repos, nil
}

func stringArgs(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
