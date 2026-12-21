package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

func (s *obsStore) OpenPersonalSession(ctx context.Context, owner, goal string) (*memory.PersonalSession, error) {
	sess, err := (&PersonalSessionStore{db: s.db}).Open(ctx, owner, goal)
	if err != nil {
		return nil, err
	}
	return personalSessionToMemory(sess), nil
}

func (s *obsStore) GetPersonalSession(ctx context.Context, id string) (*memory.PersonalSession, error) {
	sess, err := (&PersonalSessionStore{db: s.db}).Get(ctx, id)
	if err != nil {
		return nil, err
	}
	return personalSessionToMemory(sess), nil
}

func (s *obsStore) ClosePersonalSession(ctx context.Context, id, owner, status, summary, reflection string, tags []string) error {
	err := (&PersonalSessionStore{db: s.db}).Close(ctx, id, owner, status, summary, reflection, tags)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("storage: personal session not found or not owned: %w", memory.ErrNotFound)
	}
	return err
}

func (s *obsStore) SavePersonalCheckpoint(ctx context.Context, owner, sessionID string, expected int64, requestID, requestHash string, payload *string, at time.Time) (int64, bool, bool, error) {
	rev, applied, replayed, err := (&PersonalCheckpointStore{db: s.db}).Save(ctx, owner, sessionID, expected, requestID, requestHash, payload, at)
	if IsPersonalCheckpointConflict(err) {
		return 0, false, false, fmt.Errorf("%w: %v", memory.ErrPersonalCheckpointConflict, err)
	}
	return rev, applied, replayed, err
}

func (s *obsStore) GetPersonalCheckpoint(ctx context.Context, owner, sessionID string) (*memory.PersonalCheckpoint, error) {
	cp, err := (&PersonalCheckpointStore{db: s.db}).Get(ctx, owner, sessionID)
	if err != nil {
		return nil, err
	}
	out := &memory.PersonalCheckpoint{SessionID: cp.SessionID, OwnerID: cp.OwnerID, Revision: cp.Revision, Payload: cp.Payload, Visibility: cp.Visibility, UpdatedAt: cp.UpdatedAt, LastRequestID: cp.LastRequestID, LastRequestHash: cp.LastRequestHash}
	return out, nil
}

func personalSessionToMemory(sess *PersonalSession) *memory.PersonalSession {
	if sess == nil {
		return nil
	}
	out := &memory.PersonalSession{ID: sess.ID, OwnerID: sess.OwnerID, Goal: sess.Goal, Summary: sess.Summary, Reflection: sess.Reflection, Status: sess.Status, OutcomeTags: sess.OutcomeTags, StartedAt: sess.StartedAt, EndedAt: sess.EndedAt}
	return out
}
