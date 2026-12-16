package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// ErrScopedEventConflict means a stable scoped event key was reused with a
// different payload hash.
var ErrScopedEventConflict = errors.New("storage: scoped event payload conflict")

// ScopedEvent identifies one source mutation within a stable domain, subject,
// and project. Event keys must be stable across retries and process restarts.
type ScopedEvent struct {
	Domain, SubjectID, ProjectID, Key, PayloadHash string
}

// ApplyScopedEvent atomically applies a first-seen mutation with its receipt.
// Replays with the same payload return the original result without rerunning
// apply; a different payload for the same key returns ErrScopedEventConflict.
func (d *DB) ApplyScopedEvent(ctx context.Context, event ScopedEvent, apply func(*sql.Tx) (string, error)) (string, bool, error) {
	if event.Domain == "" || event.SubjectID == "" || event.ProjectID == "" || event.Key == "" || event.PayloadHash == "" || apply == nil {
		return "", false, fmt.Errorf("storage: invalid scoped event")
	}
	tx, err := d.sql.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("storage: begin scoped event: %w", err)
	}
	defer tx.Rollback()
	var priorHash, result string
	err = tx.QueryRowContext(ctx, `SELECT payload_hash,result_json FROM scoped_event_receipts WHERE domain=? AND subject_id=? AND project_id=? AND event_key=?`, event.Domain, event.SubjectID, event.ProjectID, event.Key).Scan(&priorHash, &result)
	if err == nil {
		if priorHash != event.PayloadHash {
			return "", false, ErrScopedEventConflict
		}
		return result, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("storage: read scoped event receipt: %w", err)
	}
	result, err = apply(tx)
	if err != nil {
		return "", false, fmt.Errorf("storage: apply scoped event mutation: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO scoped_event_receipts(domain,subject_id,project_id,event_key,payload_hash,result_json,created_at) VALUES(?,?,?,?,?,?,?)`, event.Domain, event.SubjectID, event.ProjectID, event.Key, event.PayloadHash, result, time.Now().UTC()); err != nil {
		return "", false, fmt.Errorf("storage: save scoped event receipt: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("storage: commit scoped event: %w", err)
	}
	return result, false, nil
}
