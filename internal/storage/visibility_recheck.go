package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// RecheckReadVisible remains the compatibility entry point for custom
// recheckers that do not distinguish historical validity from current
// authorization. The supplied instant is treated as the current live instant.
func (s *obsStore) RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error) {
	return s.RecheckReadVisibleAt(ctx, id, scope, agentID, project, includeRaw, includeStale, time.Time{}, at)
}

// RecheckReadVisibleAt re-reads one row against the current scope predicate
// and current persisted grant/verification state. asOf is the original
// historical validity instant (zero for a live query), while now is the
// current authorization instant: own-record expiry/invalidation is evaluated
// at asOf (or now when live), but grant expiry, verification revocations and
// permissions are always current and are never resurrected by as_of or
// include_stale.
func (s *obsStore) RecheckReadVisibleAt(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, asOf, now time.Time) (bool, error) {
	if now.IsZero() {
		now = searchAuthTime(ctx)
	}
	now = now.UTC()
	recordAt := recordValidityInstant(asOf, now)
	personalVisible := func() (bool, error) {
		if strings.TrimSpace(agentID) == "" {
			return false, nil
		}
		var sb strings.Builder
		sb.WriteString("SELECT 1 FROM personal_observations po WHERE po.id = ? AND po.agent_id = ?")
		args := []any{id, agentID}
		if !includeRaw {
			// Raw tier is owner-only and only on an explicit IncludeRaw query;
			// the personal branch is already bound to the trusted owner subject.
			sb.WriteString(" AND po.trust_tier != 'raw'")
		}
		if !includeStale {
			t := recordAt.UTC()
			sb.WriteString(" AND po.valid_from <= ? AND (po.invalidated_at IS NULL OR po.invalidated_at > ?) AND (po.valid_until IS NULL OR po.valid_until > ?) AND (po.expires_at IS NULL OR po.expires_at > ?)")
			args = append(args, t, t, t, t)
		}
		var one int
		err := s.db.QueryRowContext(ctx, sb.String(), args...).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("storage: recheck personal read visibility: %w", err)
		}
		return true, nil
	}
	if scope == memory.ScopePersonal {
		return personalVisible()
	}
	if scope == memory.ScopeCombined {
		if ok, err := personalVisible(); err != nil || ok {
			return ok, err
		}
	}
	in := memory.SearchInput{Scope: scope, AgentID: agentID, Project: project, IncludeRaw: includeRaw, IncludeStale: includeStale, AsOf: asOf}
	var sb strings.Builder
	sb.WriteString("SELECT 1 FROM observations WHERE id = ?")
	args := []any{id}
	args = appendSearchScopePredicate(&sb, args, "", ctx, in, now)
	if !includeStale {
		t := recordAt.UTC()
		sb.WriteString(" AND valid_from <= ? AND (invalidated_at IS NULL OR invalidated_at > ?) AND (valid_until IS NULL OR valid_until > ?) AND (expires_at IS NULL OR expires_at > ?)")
		args = append(args, t, t, t, t)
	}
	var one int
	err := s.db.QueryRowContext(ctx, sb.String(), args...).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("storage: recheck read visibility: %w", err)
	}
	return true, nil
}
