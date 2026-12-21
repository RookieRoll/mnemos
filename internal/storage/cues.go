package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/cue"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// Cues returns the observation cue store backed by this database.
func (d *DB) Cues() *CueStore { return &CueStore{db: d.sql} }

// CueStore stores and queries observation action cues.
type CueStore struct{ db *dbHandle }

// RecheckReadVisible delegates to the observation visibility recheck so cue
// matching re-validates live grants/ownership immediately before returning.
func (s *CueStore) RecheckReadVisible(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, at time.Time) (bool, error) {
	return (&obsStore{db: s.db}).RecheckReadVisible(ctx, id, scope, agentID, project, includeRaw, includeStale, at)
}

// RecheckReadVisibleAt delegates with separate historical validity and current
// authorization instants for cue candidates.
func (s *CueStore) RecheckReadVisibleAt(ctx context.Context, id string, scope memory.Scope, agentID, project string, includeRaw, includeStale bool, asOf, now time.Time) (bool, error) {
	return (&obsStore{db: s.db}).RecheckReadVisibleAt(ctx, id, scope, agentID, project, includeRaw, includeStale, asOf, now)
}

// HasBindings reports whether a logical export would omit action cue bindings.
func (s *CueStore) HasBindings(ctx context.Context) (bool, error) {
	var found bool
	if err := s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM observation_cues)").Scan(&found); err != nil {
		return false, fmt.Errorf("storage: detect cue bindings: %w", err)
	}
	return found, nil
}

func writeCuesTx(ctx context.Context, tx *sql.Tx, d *dbHandle, observationID string, cues []string, now time.Time) error {
	for _, raw := range cues {
		parsed, err := cue.Parse(raw)
		if err != nil {
			return fmt.Errorf("storage: invalid cue: %w", err)
		}
		if _, err := tx.ExecContext(ctx, d.insertIgnoreSQL(`INSERT OR IGNORE INTO observation_cues(observation_id,cue,created_at) VALUES(?,?,?)`), observationID, parsed.String(), now.UTC()); err != nil {
			return fmt.Errorf("storage: write cue for %s: %w", observationID, err)
		}
	}
	return nil
}

func cuePersonalSubject(ctx context.Context) (string, bool) {
	if subject, ok := access.PersonalScopeFromContext(ctx); ok {
		return subject, true
	}
	if scope, subject, _, ok := memory.ReadScopeFromContext(ctx); ok && (scope == memory.ScopePersonal || scope == memory.ScopeCombined) && subject != "" {
		return subject, true
	}
	return "", false
}

// AddMany attaches a validated batch in one transaction, checking each owner
// in the same agent/project visibility scope before writing any binding.
func (s *CueStore) AddMany(ctx context.Context, agentID, project string, bindings []memory.CueBinding, now time.Time) error {
	if len(bindings) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin cue batch: %w", err)
	}
	defer tx.Rollback()
	subject, personal := cuePersonalSubject(ctx)
	for _, binding := range bindings {
		var exists bool
		if personal {
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_observations WHERE id=? AND agent_id=? AND invalidated_at IS NULL AND (valid_until IS NULL OR valid_until>?) AND (expires_at IS NULL OR expires_at>?))`, binding.ObservationID, subject, now.UTC(), now.UTC()).Scan(&exists); err != nil {
				return fmt.Errorf("storage: check personal cue owner: %w", err)
			}
		} else if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE id=? AND agent_id=? AND scope='project' AND (project=? OR project IS NULL OR project='') AND invalidated_at IS NULL AND (valid_until IS NULL OR valid_until>?) AND (expires_at IS NULL OR expires_at>?))`, binding.ObservationID, agentID, project, now.UTC(), now.UTC()).Scan(&exists); err != nil {
			return fmt.Errorf("storage: check cue owner: %w", err)
		}
		if !exists {
			return fmt.Errorf("storage: cue owner %s unavailable in scope: %w", binding.ObservationID, memory.ErrNotFound)
		}
		if personal {
			if err := writePersonalCuesTx(ctx, tx, s.db, binding.ObservationID, []string{binding.Cue}, now); err != nil {
				return err
			}
		} else if err := writeCuesTx(ctx, tx, s.db, binding.ObservationID, []string{binding.Cue}, now); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit cue batch: %w", err)
	}
	return nil
}

// Remove detaches a cue only from an observation in the selected scope.
func (s *CueStore) Remove(ctx context.Context, agentID, project, observationID, canonicalCue string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("storage: begin cue removal: %w", err)
	}
	defer tx.Rollback()
	var exists bool
	subject, personal := cuePersonalSubject(ctx)
	if personal {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM personal_observations WHERE id=? AND agent_id=?)`, observationID, subject).Scan(&exists); err != nil {
			return fmt.Errorf("storage: check personal cue owner: %w", err)
		}
	} else if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM observations WHERE id=? AND agent_id=? AND scope='project' AND (project=? OR project IS NULL OR project=''))`, observationID, agentID, project).Scan(&exists); err != nil {
		return fmt.Errorf("storage: check cue owner: %w", err)
	}
	if !exists {
		return fmt.Errorf("storage: cue owner %s unavailable in scope: %w", observationID, memory.ErrNotFound)
	}
	table := "observation_cues"
	if personal {
		table = "personal_observation_cues"
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE observation_id=? AND cue=?`, observationID, canonicalCue); err != nil {
		return fmt.Errorf("storage: remove cue: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("storage: commit cue removal: %w", err)
	}
	return nil
}

// ListLive returns live, curated candidates for one agent and project.
// An empty project sees only global observations, not every project.
func (s *CueStore) ListLive(ctx context.Context, agentID, project string, now time.Time) ([]memory.CueCandidate, error) {
	scope, subject, scopeProject, hasScope := memory.ReadScopeFromContext(ctx)
	if hasScope {
		if subject != "" {
			agentID = subject
		}
		project = scopeProject
	}
	type row struct{ id, cue string }
	loadProject := func() ([]row, error) {
		var query string
		var args []any
		if hasScope && (scope == memory.ScopeGlobal || scope == memory.ScopeCombined) {
			var sb strings.Builder
			sb.WriteString(`SELECT c.observation_id, c.cue FROM observation_cues c JOIN observations o ON o.id = c.observation_id WHERE 1=1`)
			args = appendSearchScopePredicate(&sb, args, "o", ctx, memory.SearchInput{AgentID: agentID, Project: project, Scope: scope}, now.UTC())
			sb.WriteString(` AND o.scope = 'project' AND o.valid_from <= ? AND o.invalidated_at IS NULL AND (o.valid_until IS NULL OR o.valid_until > ?) AND (o.expires_at IS NULL OR o.expires_at > ?) AND o.trust_tier != 'raw' ORDER BY c.observation_id, c.cue`)
			args = append(args, now.UTC(), now.UTC(), now.UTC())
			query = sb.String()
		} else if hasScope && scope == memory.ScopePersonal {
			return nil, nil
		} else {
			query = `
		SELECT c.observation_id, c.cue
		  FROM observation_cues c JOIN observations o ON o.id = c.observation_id
		 WHERE o.scope = 'project' AND o.agent_id = ? AND (o.project = ? OR o.project IS NULL OR o.project = '')
		   AND o.valid_from <= ? AND o.invalidated_at IS NULL
		   AND (o.valid_until IS NULL OR o.valid_until > ?)
		   AND (o.expires_at IS NULL OR o.expires_at > ?)
		   AND o.trust_tier != 'raw'
		 ORDER BY c.observation_id, c.cue`
			args = []any{agentID, project, now.UTC(), now.UTC(), now.UTC()}
		}
		rows, err := s.db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, fmt.Errorf("storage: list live cues: %w", err)
		}
		defer rows.Close()
		var listed []row
		for rows.Next() {
			var one row
			if err := rows.Scan(&one.id, &one.cue); err != nil {
				return nil, fmt.Errorf("storage: scan live cue: %w", err)
			}
			listed = append(listed, one)
		}
		return listed, rows.Err()
	}
	loadPersonal := func() ([]row, error) {
		if hasScope && scope == memory.ScopeGlobal {
			return nil, nil
		}
		query := `SELECT c.observation_id, c.cue
		  FROM personal_observation_cues c JOIN personal_observations o ON o.id = c.observation_id
		 WHERE o.agent_id = ?
		   AND o.valid_from <= ? AND o.invalidated_at IS NULL
		   AND (o.valid_until IS NULL OR o.valid_until > ?)
		   AND (o.expires_at IS NULL OR o.expires_at > ?)
		   AND o.trust_tier != 'raw'
		 ORDER BY c.observation_id, c.cue`
		rows, err := s.db.QueryContext(ctx, query, agentID, now.UTC(), now.UTC(), now.UTC())
		if err != nil {
			return nil, fmt.Errorf("storage: list live personal cues: %w", err)
		}
		defer rows.Close()
		var listed []row
		for rows.Next() {
			var one row
			if err := rows.Scan(&one.id, &one.cue); err != nil {
				return nil, fmt.Errorf("storage: scan live personal cue: %w", err)
			}
			listed = append(listed, one)
		}
		return listed, rows.Err()
	}
	var listed []row
	if hasScope && scope == memory.ScopePersonal {
		var err error
		listed, err = loadPersonal()
		if err != nil {
			return nil, err
		}
	} else {
		projectRows, err := loadProject()
		if err != nil {
			return nil, err
		}
		listed = append(listed, projectRows...)
		if hasScope && scope == memory.ScopeCombined {
			personalRows, err := loadPersonal()
			if err != nil {
				return nil, err
			}
			listed = append(listed, personalRows...)
		}
	}
	sort.Slice(listed, func(i, j int) bool {
		if listed[i].id != listed[j].id {
			return listed[i].id < listed[j].id
		}
		return listed[i].cue < listed[j].cue
	})
	seen := map[string]bool{}
	var deduped []row
	for _, r := range listed {
		key := r.id + "\x1f" + r.cue
		if seen[key] {
			continue
		}
		seen[key] = true
		deduped = append(deduped, r)
	}
	personalCache := map[string]*memory.Observation{}
	var out []memory.CueCandidate
	for _, one := range deduped {
		if len(out) > 0 && out[len(out)-1].Observation.ID == one.id {
			out[len(out)-1].Cues = append(out[len(out)-1].Cues, one.cue)
			continue
		}
		var o *memory.Observation
		var err error
		if hasScope && (scope == memory.ScopePersonal || (scope == memory.ScopeCombined && personalCache != nil)) {
			// A row belongs to personal or project; try personal first only when
			// combined/personal scope is active, then fall back to project.
			if cached, ok := personalCache[one.id]; ok {
				o = cached
			} else {
				o, err = getPersonalObservation(ctx, s.db, s.db, one.id, agentID)
				if err == nil {
					personalCache[one.id] = o
				} else if errors.Is(err, memory.ErrNotFound) {
					o = nil
				} else {
					return nil, fmt.Errorf("storage: load personal cue observation %s: %w", one.id, err)
				}
			}
			if o == nil && scope == memory.ScopePersonal {
				continue
			}
		}
		if o == nil {
			o, err = scanObs(s.db.QueryRowContext(ctx, s.db.selectObsSQL()+` WHERE id = ? AND scope='project'`, one.id))
			if err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				return nil, fmt.Errorf("storage: load cue observation %s: %w", one.id, err)
			}
		}
		out = append(out, memory.CueCandidate{Observation: *o, Cues: []string{one.cue}})
	}
	return out, nil
}
