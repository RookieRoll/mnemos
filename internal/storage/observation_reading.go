package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

func scopedReadWhere(ctx context.Context, in memory.ScopedReadInput) (string, []any, error) {
	if in.Project == "" || in.AgentID == "" {
		if in.AgentID == "" || (in.Scope != memory.ScopePersonal && in.Scope != memory.ScopeGlobal && in.Scope != memory.ScopeCombined) {
			return "", nil, fmt.Errorf("storage: scoped read needs project and agent: %w", memory.ErrInvalidReadInput)
		}
	}
	at := in.AsOf
	if at.IsZero() {
		at = in.Now
	}
	if at.IsZero() {
		at = time.Now().UTC()
	}
	if in.Scope == memory.ScopePersonal || in.Scope == memory.ScopeGlobal || in.Scope == memory.ScopeCombined {
		var sb strings.Builder
		args := appendSearchScopePredicate(&sb, nil, "", ctx, memory.SearchInput{
			AgentID: in.AgentID, Project: in.Project, Scope: in.Scope,
			IncludeRaw: in.IncludeRaw, IncludeStale: in.IncludeStale, AsOf: in.AsOf,
		}, at)
		where := strings.TrimPrefix(sb.String(), " AND ")
		if !in.IncludeRaw {
			where += " AND trust_tier != 'raw'"
		}
		if !in.IncludeStale && in.Scope != memory.ScopeGlobal {
			where += ` AND valid_from <= ?
		 AND (invalidated_at IS NULL OR invalidated_at > ?)
		 AND (valid_until IS NULL OR valid_until > ?)
		 AND (expires_at IS NULL OR expires_at > ?)`
			args = append(args, at.UTC(), at.UTC(), at.UTC(), at.UTC())
		}
		return strings.TrimSpace(where), args, nil
	}
	var where string
	var args []any
	// Project-less observations are global knowledge visible to a selected
	// project in legacy scope, while a different named project remains
	// unavailable. Fixed scope treats stored empty attribution as unowned.
	if access.HasFixedScope(ctx) {
		if sharedReadEnabled(ctx, in.Project, in.AgentID, in.IncludeRaw, in.IncludeStale, in.AsOf) {
			if at.IsZero() {
				at = time.Now().UTC()
			}
			var sb strings.Builder
			sb.WriteString("project = ? AND scope = 'project' AND (agent_id = ? OR ")
			args = append(args, in.Project, in.AgentID)
			args = appendSharedKnowledgePredicate(ctx, &sb, args, "", in.AgentID, at)
			sb.WriteString(")")
			where = sb.String()
		} else {
			where = "project = ? AND scope = 'project' AND agent_id = ?"
			args = []any{in.Project, in.AgentID}
		}
	} else {
		where = "scope = 'project' AND (project = ? OR project IS NULL OR project = '') AND agent_id = ?"
		args = []any{in.Project, in.AgentID}
	}
	if !in.IncludeRaw {
		where += " AND trust_tier != 'raw'"
	}
	if !in.IncludeStale {
		if at.IsZero() {
			return "", nil, fmt.Errorf("storage: scoped read needs a visibility instant")
		}
		where += ` AND valid_from <= ?
		 AND (invalidated_at IS NULL OR invalidated_at > ?)
		 AND (valid_until IS NULL OR valid_until > ?)
		 AND (expires_at IS NULL OR expires_at > ?)`
		args = append(args, at.UTC(), at.UTC(), at.UTC(), at.UTC())
	}
	return where, args, nil
}

// ResolveScopedPrefix returns at most two visible IDs so callers can reject
// ambiguity without exposing rows from another project or agent.
func (s *obsStore) ResolveScopedPrefix(ctx context.Context, in memory.ScopedReadInput, prefix string) ([]string, error) {
	queryIDs := func(ctx context.Context, source, where string, args []any) ([]string, error) {
		args = append(args, len([]rune(prefix)), prefix)
		rows, err := s.db.QueryContext(ctx, source+` WHERE `+where+` AND substr(id,1,?)=? ORDER BY id LIMIT 2`, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		return ids, rows.Err()
	}
	if in.Scope == memory.ScopePersonal {
		where, args, err := personalReadFilter(in)
		if err != nil {
			return nil, err
		}
		ids, err := queryIDs(ctx, "SELECT po.id FROM personal_observations po", where, args)
		if err != nil {
			return nil, fmt.Errorf("storage: resolve personal prefix: %w", err)
		}
		return ids, nil
	}
	where, args, err := scopedReadWhere(ctx, in)
	if err != nil {
		return nil, err
	}
	ids, err := queryIDs(ctx, "SELECT id FROM observations", where, args)
	if err != nil {
		return nil, fmt.Errorf("storage: resolve scoped prefix: %w", err)
	}
	if in.Scope == memory.ScopeCombined {
		pwhere, pargs, perr := personalReadFilter(in)
		if perr != nil {
			return nil, perr
		}
		pids, perr := queryIDs(ctx, "SELECT po.id FROM personal_observations po", pwhere, pargs)
		if perr != nil {
			return nil, fmt.Errorf("storage: resolve personal prefix: %w", perr)
		}
		seen := map[string]bool{}
		for _, id := range ids {
			seen[id] = true
		}
		for _, id := range pids {
			if !seen[id] {
				ids = append(ids, id)
			}
		}
	}
	return ids, nil
}

// ReadScoped fetches one coherent scoped batch without changing access counts.
func (s *obsStore) ReadScoped(ctx context.Context, in memory.ScopedReadInput) ([]memory.Observation, error) {
	if len(in.IDs) < 1 || len(in.IDs) > 32 {
		return nil, fmt.Errorf("storage: scoped batch requires 1..32 IDs: %w", memory.ErrInvalidReadInput)
	}
	marks := make([]string, len(in.IDs))
	for i := range in.IDs {
		marks[i] = "?"
	}
	if in.Scope == memory.ScopePersonal {
		where, args, err := personalReadFilter(in)
		if err != nil {
			return nil, err
		}
		for _, id := range in.IDs {
			args = append(args, id)
		}
		rows, err := s.db.QueryContext(ctx, s.db.selectPersonalObsSQL()+" WHERE "+where+" AND po.id IN ("+strings.Join(marks, ",")+")", args...)
		if err != nil {
			return nil, fmt.Errorf("storage: read personal scoped batch: %w", err)
		}
		defer rows.Close()
		out, err := scanPersonalList(rows)
		if err != nil {
			return nil, fmt.Errorf("storage: scan personal scoped batch: %w", err)
		}
		return out, nil
	}
	where, args, err := scopedReadWhere(ctx, in)
	if err != nil {
		return nil, err
	}
	for _, id := range in.IDs {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, s.db.selectObsSQL()+" WHERE "+where+" AND id IN ("+strings.Join(marks, ",")+")", args...)
	if err != nil {
		return nil, fmt.Errorf("storage: read scoped batch: %w", err)
	}
	out, scanErr := scanObsList(rows)
	closeErr := rows.Close()
	if scanErr != nil {
		return nil, fmt.Errorf("storage: scan scoped batch: %w", scanErr)
	}
	if closeErr != nil {
		return nil, fmt.Errorf("storage: close scoped batch: %w", closeErr)
	}
	if in.Scope == memory.ScopeCombined {
		pwhere, pargs, perr := personalReadFilter(in)
		if perr != nil {
			return nil, perr
		}
		for _, id := range in.IDs {
			pargs = append(pargs, id)
		}
		prows, perr := s.db.QueryContext(ctx, s.db.selectPersonalObsSQL()+" WHERE "+pwhere+" AND po.id IN ("+strings.Join(marks, ",")+")", pargs...)
		if perr != nil {
			return nil, fmt.Errorf("storage: read personal scoped batch: %w", perr)
		}
		extra, pscanErr := scanPersonalList(prows)
		pcloseErr := prows.Close()
		if pscanErr != nil {
			return nil, fmt.Errorf("storage: scan personal scoped batch: %w", pscanErr)
		}
		if pcloseErr != nil {
			return nil, fmt.Errorf("storage: close personal scoped batch: %w", pcloseErr)
		}
		seen := make(map[string]bool, len(out))
		for _, o := range out {
			seen[o.ID] = true
		}
		for _, o := range extra {
			if !seen[o.ID] {
				out = append(out, o)
			}
		}
	}
	return out, nil
}

// ReadNeighborhoodSnapshot reads the visible anchor and eligible neighbours in
// one transaction, draining each cursor before the next single-connection query.
func (s *obsStore) ReadNeighborhoodSnapshot(ctx context.Context, in memory.NeighborhoodReadInput) (*memory.NeighborhoodSnapshot, error) {
	if in.Before < 0 || in.Before > 10 || in.After < 0 || in.After > 10 {
		return nil, fmt.Errorf("storage: neighborhood limits must be 0..10: %w", memory.ErrInvalidReadInput)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("storage: begin neighborhood: %w", err)
	}
	defer tx.Rollback()
	out := &memory.NeighborhoodSnapshot{}
	if in.Scope.Scope == memory.ScopePersonal {
		pwhere, pargs, perr := personalReadFilter(in.Scope)
		if perr != nil {
			return nil, perr
		}
		pargs = append(pargs, in.ID)
		anchor, err := scanObs(tx.QueryRowContext(ctx, s.db.selectPersonalObsSQL()+" WHERE "+pwhere+" AND po.id = ?", pargs...))
		if errors.Is(err, sql.ErrNoRows) {
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("storage: finish unavailable personal neighborhood: %w", err)
			}
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("storage: read personal neighborhood anchor: %w", err)
		}
		out.Anchor = anchor
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("storage: finish personal neighborhood: %w", err)
		}
		return out, nil
	}
	where, args, err := scopedReadWhere(ctx, in.Scope)
	if err != nil {
		return nil, err
	}
	anchorArgs := append(append([]any{}, args...), in.ID)
	anchor, err := scanObs(tx.QueryRowContext(ctx, s.db.selectObsSQL()+" WHERE "+where+" AND id = ?", anchorArgs...))
	if errors.Is(err, sql.ErrNoRows) && in.Scope.Scope == memory.ScopeCombined {
		pwhere, pargs, perr := personalReadFilter(in.Scope)
		if perr != nil {
			return nil, perr
		}
		pargs = append(pargs, in.ID)
		panchor, perr := scanObs(tx.QueryRowContext(ctx, s.db.selectPersonalObsSQL()+" WHERE "+pwhere+" AND po.id = ?", pargs...))
		if perr == nil {
			out.Anchor = panchor
			if err := tx.Commit(); err != nil {
				return nil, fmt.Errorf("storage: finish personal neighborhood: %w", err)
			}
			return out, nil
		}
		if !errors.Is(perr, sql.ErrNoRows) {
			return nil, fmt.Errorf("storage: read personal neighborhood anchor: %w", perr)
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("storage: finish unavailable neighborhood: %w", err)
		}
		return out, nil
	}
	if err != nil {
		return nil, fmt.Errorf("storage: read neighborhood anchor: %w", err)
	}
	out.Anchor = anchor
	if anchor.SessionID != "" {
		load := func(before bool, limit int) ([]memory.Observation, bool, error) {
			comparison, order := ">", "ASC"
			if before {
				comparison, order = "<", "DESC"
			}
			query := s.db.selectObsSQL() + " WHERE " + where + " AND session_id = ? AND (created_at " + comparison + " ? OR (created_at = ? AND id " + comparison + " ?)) ORDER BY created_at " + order + ", id " + order + " LIMIT ?"
			bind := append(append([]any{}, args...), anchor.SessionID, anchor.CreatedAt.UTC(), anchor.CreatedAt.UTC(), anchor.ID, limit+1)
			rows, err := tx.QueryContext(ctx, query, bind...)
			if err != nil {
				return nil, false, fmt.Errorf("storage: query neighborhood: %w", err)
			}
			list, scanErr := scanObsList(rows)
			closeErr := rows.Close()
			if scanErr != nil {
				return nil, false, fmt.Errorf("storage: scan neighborhood: %w", scanErr)
			}
			if closeErr != nil {
				return nil, false, fmt.Errorf("storage: close neighborhood: %w", closeErr)
			}
			more := len(list) > limit
			if more {
				list = list[:limit]
			}
			if before {
				for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
					list[i], list[j] = list[j], list[i]
				}
			}
			return list, more, nil
		}
		out.Before, out.HasMoreBefore, err = load(true, in.Before)
		if err != nil {
			return nil, err
		}
		out.After, out.HasMoreAfter, err = load(false, in.After)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("storage: finish neighborhood: %w", err)
	}
	return out, nil
}

// IncrementAccessMany atomically records each unique returned detail once. A
// missing ID or an SQL failure rolls back the complete aggregate update.
func (s *obsStore) IncrementAccessMany(ctx context.Context, ids []string, at time.Time) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > 32 {
		return fmt.Errorf("storage: detail access exceeds batch limit")
	}
	seen := map[string]bool{}
	var marks []string
	idArgs := []any{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			marks = append(marks, "?")
			idArgs = append(idArgs, id)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin detail access: %w", err)
	}
	defer tx.Rollback()
	inList := strings.Join(marks, ",")
	var total int64
	personal, personalSubject := false, ""
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		personal, personalSubject = true, subject
	} else if scope, subject, _, ok := memory.ReadScopeFromContext(ctx); ok && (scope == memory.ScopePersonal || scope == memory.ScopeCombined) {
		personal, personalSubject = true, subject
	}
	scope, _, _, hasReadScope := memory.ReadScopeFromContext(ctx)
	if personal && (!hasReadScope || scope == memory.ScopePersonal) {
		args := append([]any{at.UTC()}, idArgs...)
		args = append(args, personalSubject)
		result, err := tx.ExecContext(ctx, `UPDATE personal_observations SET access_count = access_count + 1, last_accessed_at = ? WHERE id IN (`+inList+`) AND agent_id = ?`, args...)
		if err != nil {
			return fmt.Errorf("storage: increment personal detail access: %w", err)
		}
		total, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("storage: count personal detail access: %w", err)
		}
	} else {
		args := append([]any{at.UTC()}, idArgs...)
		result, err := tx.ExecContext(ctx, `UPDATE observations SET access_count = access_count + 1, last_accessed_at = ? WHERE id IN (`+inList+`) AND scope = 'project'`, args...)
		if err != nil {
			return fmt.Errorf("storage: increment detail access: %w", err)
		}
		total, err = result.RowsAffected()
		if err != nil {
			return fmt.Errorf("storage: count detail access: %w", err)
		}
		if personal && hasReadScope && scope == memory.ScopeCombined {
			args := append([]any{at.UTC()}, idArgs...)
			args = append(args, personalSubject)
			pres, err := tx.ExecContext(ctx, `UPDATE personal_observations SET access_count = access_count + 1, last_accessed_at = ? WHERE id IN (`+inList+`) AND agent_id = ?`, args...)
			if err != nil {
				return fmt.Errorf("storage: increment personal detail access: %w", err)
			}
			n, err := pres.RowsAffected()
			if err != nil {
				return fmt.Errorf("storage: count personal detail access: %w", err)
			}
			total += n
		}
	}
	if total != int64(len(marks)) {
		return fmt.Errorf("storage: detail disappeared during read: %w", memory.ErrNotFound)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit detail access: %w", err)
	}
	return nil
}
