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

// RecheckReadVisible re-reads one row against the current scope predicate and
// current persisted grant/verification state. It is the pre-return check for
// explicit-scope reads so a concurrent revocation or verification change is
// observed even if a candidate was assembled earlier.
func (s *obsStore) RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error) {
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
			t := at.UTC()
			sb.WriteString(" AND po.valid_from <= ? AND po.invalidated_at IS NULL AND (po.valid_until IS NULL OR po.valid_until > ?) AND (po.expires_at IS NULL OR po.expires_at > ?)")
			args = append(args, t, t, t)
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
	in := memory.SearchInput{Scope: scope, AgentID: agentID, Project: project, IncludeRaw: includeRaw, IncludeStale: includeStale, AsOf: at}
	var sb strings.Builder
	sb.WriteString("SELECT 1 FROM observations WHERE id = ?")
	args := []any{id}
	args = appendSearchScopePredicate(&sb, args, "", ctx, in, at)
	if !includeStale {
		t := at.UTC()
		sb.WriteString(" AND valid_from <= ? AND invalidated_at IS NULL AND (valid_until IS NULL OR valid_until > ?) AND (expires_at IS NULL OR expires_at > ?)")
		args = append(args, t, t, t)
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
