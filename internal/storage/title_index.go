package storage

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
)

// ListTitleIndex returns live, non-raw titles in the current agent's project
// and global scope, with pinned entries before ordinary entries. In a fixed
// shared-read context it also includes other agents' same-project curated
// formal knowledge selected by appendSharedKnowledgePredicate (legacy
// user+curated or latest matching-hash approve, never revoked/rejected). Full
// ID, author agent ID and title stay intact.
func (s *obsStore) ListTitleIndex(ctx context.Context, agentID, project string, limit int) ([]memory.Observation, error) {
	if agentID == "" {
		agentID = "default"
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	now := time.Now().UTC()
	scope, subject, scopeProject, hasScope := memory.ReadScopeFromContext(ctx)
	if hasScope {
		if subject != "" {
			agentID = subject
		}
		project = scopeProject
	}
	loadPersonal := func() ([]memory.Observation, error) {
		if hasScope && scope == memory.ScopeGlobal {
			return nil, nil
		}
		rows, err := s.db.QueryContext(ctx, s.db.selectPersonalObsSQL()+` WHERE po.agent_id = ? AND po.trust_tier != 'raw' AND po.valid_from <= ? AND po.invalidated_at IS NULL AND (po.valid_until IS NULL OR po.valid_until > ?) AND (po.expires_at IS NULL OR po.expires_at > ?) ORDER BY po.pinned DESC, po.importance DESC, po.created_at DESC, po.id ASC LIMIT ?`,
			agentID, now, now, now, limit)
		if err != nil {
			return nil, fmt.Errorf("storage: list personal title index: %w", err)
		}
		defer rows.Close()
		return scanPersonalList(rows)
	}
	if hasScope && scope == memory.ScopePersonal {
		return loadPersonal()
	}
	var sb strings.Builder
	args := make([]any, 0, 32)
	sb.WriteString(s.db.selectObsSQL())
	if hasScope && (scope == memory.ScopeGlobal || scope == memory.ScopeCombined) {
		sb.WriteString(` WHERE 1=1`)
		args = appendSearchScopePredicate(&sb, args, "", ctx, memory.SearchInput{
			AgentID: agentID, Project: project, Scope: scope,
		}, now)
		sb.WriteString(` AND trust_tier != 'raw' AND valid_from <= ? AND `)
		sb.WriteString(liveObsSQL(""))
		args = append(args, now, now, now)
		sb.WriteString(` ORDER BY pinned DESC, CASE WHEN scope='project' AND project=? THEN 0 ELSE 1 END,
	         importance DESC, created_at DESC, id ASC LIMIT ?`)
		args = append(args, project, limit)
	} else {
		legacyScope := scope
		if legacyScope == memory.ScopeProject {
			legacyScope = ""
		}
		if legacyScope != "" {
			return nil, fmt.Errorf("storage: list title index unsupported scope %q", legacyScope)
		}
		sb.WriteString(` WHERE scope = 'project' AND COALESCE(project,'') IN ('', ?) AND ((agent_id = ? AND trust_tier != 'raw' AND valid_from <= ? AND `)
		sb.WriteString(liveObsSQL(""))
		sb.WriteString(`)`)
		args = append(args, project, agentID, now, now, now)
		if sharedReadEnabled(ctx, project, agentID, false, false, time.Time{}) {
			sb.WriteString(` OR (project = ? AND `)
			args = append(args, project)
			args = appendSharedKnowledgePredicate(ctx, &sb, args, "", agentID, now)
			sb.WriteString(`))`)
		} else {
			sb.WriteString(`)`)
		}
		sb.WriteString(` ORDER BY pinned DESC, CASE WHEN project=? THEN 0 ELSE 1 END,
	         importance DESC, created_at DESC, id ASC LIMIT ?`)
		args = append(args, project, limit)
	}
	rows, err := s.db.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("storage: list title index: %w", err)
	}
	defer rows.Close()
	out, err := scanObsList(rows)
	if err != nil {
		return nil, err
	}
	if hasScope && scope == memory.ScopeCombined {
		personalList, err := loadPersonal()
		if err != nil {
			return nil, err
		}
		out = append(out, personalList...)
		sort.SliceStable(out, func(i, j int) bool {
			a, b := out[i], out[j]
			if a.Pinned != b.Pinned {
				return a.Pinned
			}
			aProject := a.Scope != memory.ScopePersonal && a.Project == project
			bProject := b.Scope != memory.ScopePersonal && b.Project == project
			if aProject != bProject {
				return aProject
			}
			if a.Importance != b.Importance {
				return a.Importance > b.Importance
			}
			if !a.CreatedAt.Equal(b.CreatedAt) {
				return a.CreatedAt.After(b.CreatedAt)
			}
			return a.ID < b.ID
		})
		if len(out) > limit {
			out = out[:limit]
		}
	}
	return out, nil
}
