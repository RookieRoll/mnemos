package memory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
)

// PersonalSession is an owner-only session bound to the personal scope.
type PersonalSession struct {
	ID          string     `json:"id"`
	OwnerID     string     `json:"owner_id"`
	Goal        string     `json:"goal,omitempty"`
	Summary     string     `json:"summary,omitempty"`
	Reflection  string     `json:"reflection,omitempty"`
	Status      string     `json:"status"`
	OutcomeTags []string   `json:"outcome_tags,omitempty"`
	StartedAt   time.Time  `json:"started_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
}

// PersonalCheckpoint is the owner-only checkpoint bound to one personal session.
type PersonalCheckpoint struct {
	SessionID       string    `json:"session_id"`
	OwnerID         string    `json:"owner_id"`
	Revision        int64     `json:"revision"`
	Payload         *string   `json:"payload,omitempty"`
	Visibility      string    `json:"visibility"`
	UpdatedAt       time.Time `json:"updated_at"`
	LastRequestID   string    `json:"last_request_id,omitempty"`
	LastRequestHash string    `json:"last_request_hash,omitempty"`
}

// ErrPersonalCheckpointConflict marks a revision or request replay conflict.
var ErrPersonalCheckpointConflict = errors.New("memory: personal checkpoint conflict")

type PersonalScopeStore interface {
	OpenPersonalSession(ctx context.Context, owner, goal string) (*PersonalSession, error)
	GetPersonalSession(ctx context.Context, id string) (*PersonalSession, error)
	ClosePersonalSession(ctx context.Context, id, owner, status, summary, reflection string, tags []string) error
	SavePersonalCheckpoint(ctx context.Context, owner, sessionID string, expected int64, requestID, requestHash string, payload *string, at time.Time) (int64, bool, bool, error)
	GetPersonalCheckpoint(ctx context.Context, owner, sessionID string) (*PersonalCheckpoint, error)
}

func (s *Service) personalStore() (PersonalScopeStore, error) {
	p, ok := s.store.(PersonalScopeStore)
	if !ok {
		return nil, fmt.Errorf("memory: personal scope storage unavailable")
	}
	return p, nil
}

func personalOwnerMatches(ctx context.Context, owner string) error {
	taskSubject, ok := access.TrustedNoProjectSubject(ctx)
	if !ok {
		return fmt.Errorf("%w: personal domain requires explicit trusted no-project task state", access.ErrDenied)
	}
	subject, ok := access.TrustedSubjectFromContext(ctx)
	if !ok || strings.TrimSpace(owner) == "" || subject != owner || taskSubject != owner {
		return fmt.Errorf("%w: personal domain requires matching trusted subject", access.ErrDenied)
	}
	return nil
}

func (s *Service) OpenPersonalSession(ctx context.Context, owner, goal string) (*PersonalSession, error) {
	if err := personalOwnerMatches(ctx, owner); err != nil {
		return nil, err
	}
	p, err := s.personalStore()
	if err != nil {
		return nil, err
	}
	return p.OpenPersonalSession(ctx, owner, goal)
}

func (s *Service) GetPersonalSession(ctx context.Context, owner, id string) (*PersonalSession, error) {
	if err := personalOwnerMatches(ctx, owner); err != nil {
		return nil, err
	}
	p, err := s.personalStore()
	if err != nil {
		return nil, err
	}
	sess, err := p.GetPersonalSession(ctx, id)
	if err != nil {
		return nil, err
	}
	if sess.OwnerID != owner {
		return nil, fmt.Errorf("memory: personal session denied: %w", ErrNotFound)
	}
	return sess, nil
}

func (s *Service) ClosePersonalSession(ctx context.Context, owner, id, status, summary, reflection string, tags []string) error {
	if err := personalOwnerMatches(ctx, owner); err != nil {
		return err
	}
	p, err := s.personalStore()
	if err != nil {
		return err
	}
	return p.ClosePersonalSession(ctx, id, owner, status, summary, reflection, tags)
}

func (s *Service) SavePersonalCheckpoint(ctx context.Context, owner, sessionID string, expected int64, requestID, requestHash string, payload *string) (int64, bool, bool, error) {
	if err := personalOwnerMatches(ctx, owner); err != nil {
		return 0, false, false, err
	}
	p, err := s.personalStore()
	if err != nil {
		return 0, false, false, err
	}
	return p.SavePersonalCheckpoint(ctx, owner, sessionID, expected, requestID, requestHash, payload, s.clock().UTC())
}

func (s *Service) GetPersonalCheckpoint(ctx context.Context, owner, sessionID string) (*PersonalCheckpoint, error) {
	if err := personalOwnerMatches(ctx, owner); err != nil {
		return nil, err
	}
	p, err := s.personalStore()
	if err != nil {
		return nil, err
	}
	return p.GetPersonalCheckpoint(ctx, owner, sessionID)
}
