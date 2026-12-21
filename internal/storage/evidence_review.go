package storage

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"runtime"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func openSQLiteReadOnly(path string) (*sql.DB, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("absolute database path: %w", err)
	}
	uriPath := filepath.ToSlash(abs)
	if runtime.GOOS == "windows" {
		uriPath = "/" + uriPath
	}
	u := url.URL{Scheme: "file", Path: uriPath}
	u.RawQuery = url.Values{"mode": {"ro"}, "_pragma": {"query_only(1)", "temp_store(MEMORY)"}}.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, fmt.Errorf("read-only open: %w", err)
	}
	return db, nil
}

// EvidenceReviewItem identifies a source reference flagged for manual review.
type EvidenceReviewItem struct {
	ObservationID string `json:"observation_id"`
	memory.EvidenceReference
}

// ReadEvidenceReview lists changed and unavailable references of active curated
// observations for the exact project and agent. It never loads source material.
func ReadEvidenceReview(ctx context.Context, path, project, agent string, at time.Time, limit int) ([]EvidenceReviewItem, error) {
	db, err := openSQLiteReadOnly(path)
	if err != nil {
		return nil, fmt.Errorf("storage: evidence review: %w", err)
	}
	defer db.Close()
	return readEvidenceReview(ctx, db, project, agent, at, limit)
}

// ReadEvidenceReview reads evidence review items from an open backend,
// including PostgreSQL, without writing to the store.
func (d *DB) ReadEvidenceReview(ctx context.Context, project, agent string, at time.Time, limit int) ([]EvidenceReviewItem, error) {
	return readEvidenceReview(ctx, d.sql, project, agent, at, limit)
}

// ReadEvidenceReviewPostgres reads review items over an independent read-only
// PostgreSQL connection: no migration, extension or index setup is performed.
func ReadEvidenceReviewPostgres(ctx context.Context, opts Options, project, agent string, at time.Time, limit int) ([]EvidenceReviewItem, error) {
	db, err := OpenPostgresReadOnly(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("storage: evidence review: %w", err)
	}
	defer db.Close()
	return readEvidenceReview(ctx, db, project, agent, at, limit)
}

type evidenceReviewQueryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readEvidenceReview(ctx context.Context, db evidenceReviewQueryer, project, agent string, at time.Time, limit int) ([]EvidenceReviewItem, error) {
	at = at.UTC()
	rows, err := db.QueryContext(ctx, `
		SELECT o.id, e.evidence_key, e.locator, e.relation, e.revision,
		       e.selector, e.fingerprint, e.status, e.checked_at
		  FROM observations o JOIN observation_evidence e ON e.observation_id = o.id
		 WHERE o.project = ? AND o.scope = 'project' AND o.agent_id = ? AND o.trust_tier != 'raw'
		   AND o.valid_from <= ? AND `+liveObsSQL("o")+`
		   AND e.status IN ('changed', 'unavailable')
		 ORDER BY o.id, e.evidence_key LIMIT ?`, project, agent, at, at, at, limit)
	if err != nil {
		return nil, fmt.Errorf("storage: query evidence review: %w", err)
	}
	defer rows.Close()
	items := make([]EvidenceReviewItem, 0)
	for rows.Next() {
		var item EvidenceReviewItem
		var checked sql.NullString
		if err := rows.Scan(&item.ObservationID, &item.Key, &item.Locator, &item.Relation,
			&item.Revision, &item.Selector, &item.Fingerprint, &item.Status, &checked); err != nil {
			return nil, fmt.Errorf("storage: scan evidence review: %w", err)
		}
		if checked.Valid {
			stamp, err := time.Parse(time.RFC3339Nano, checked.String)
			if err != nil {
				return nil, fmt.Errorf("storage: parse evidence review check time: %w", err)
			}
			item.CheckedAt = &stamp
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("storage: read evidence review rows: %w", err)
	}
	return items, nil
}
