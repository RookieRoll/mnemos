package vault

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/polyxmedia/mnemos/internal/storage"
)

// PGStoreCounter is the read-only PostgreSQL observation counter used by
// `mnemos vault status`. It never migrates or writes to the database.
type PGStoreCounter struct {
	DSN         string
	ExportedIDs []string
}

// CountObservationsSince counts pending observation changes against the
// manifest snapshot, matching StoreCounter's semantics.
func (c PGStoreCounter) CountObservationsSince(ctx context.Context, since time.Time) (int, error) {
	dsn := strings.TrimSpace(c.DSN)
	if dsn == "" {
		return 0, fmt.Errorf("vault: observation counter: empty postgres dsn")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return 0, fmt.Errorf("vault: observation counter: invalid postgres dsn: %w", storage.ScrubDSNError(err, dsn))
	}
	db := sql.OpenDB(stdlib.GetConnector(*cfg))
	defer db.Close()
	db.SetMaxOpenConns(1)
	queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	query := `SELECT COUNT(*) FROM observations WHERE created_at > $1 OR (invalidated_at IS NOT NULL AND invalidated_at > $2)`
	args := []any{since.UTC(), since.UTC()}
	if c.ExportedIDs != nil {
		ids, err := json.Marshal(c.ExportedIDs)
		if err != nil {
			return 0, fmt.Errorf("vault: observation counter: encode snapshot: %w", err)
		}
		query = `SELECT COUNT(*) FROM observations
			WHERE (invalidated_at IS NOT NULL AND invalidated_at > $1)
			OR (invalidated_at IS NULL
			AND (valid_until IS NULL OR valid_until > $2)
			AND (expires_at IS NULL OR expires_at > $3)
			AND id NOT IN (SELECT jsonb_array_elements_text($4::jsonb)))`
		now := time.Now().UTC()
		args = []any{since.UTC(), now, now, string(ids)}
	}
	var count int
	if err := db.QueryRowContext(queryCtx, query, args...).Scan(&count); err != nil {
		return 0, fmt.Errorf("vault: observation counter: count pending observations: %w", storage.ScrubDSNError(err, dsn))
	}
	return count, nil
}
