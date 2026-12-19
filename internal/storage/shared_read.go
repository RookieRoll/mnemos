package storage

import (
	"context"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/memory"
)

// sharedReadEnabled reports whether this query may include other Bots'
// same-project curated formal knowledge. Only default live, non-raw,
// non-historical reads in a fixed sharing scope qualify.
func sharedReadEnabled(ctx context.Context, project, agent string, includeRaw, includeStale bool, asOf time.Time) bool {
	if project == "" || agent == "" || includeRaw || includeStale || !asOf.IsZero() {
		return false
	}
	return access.HasFixedScope(ctx) && access.SharedProjectReadFromContext(ctx)
}

// appendSharedKnowledgePredicate adds the query-layer allowlist predicate for
// another Bot's shared curated knowledge. The caller supplies the project and
// own-agent branches so the whole condition stays one SQL WHERE clause.
func appendSharedKnowledgePredicate(sb *strings.Builder, args []any, alias, ownerAgent string, at time.Time) []any {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	types := memory.SharedKnowledgeTypes
	sb.WriteString("(" + prefix + "agent_id <> ? AND " + prefix + "trust_tier = 'curated' AND " + prefix + "source_kind = 'user' AND " + prefix + "obs_type IN (" + placeholders(len(types)) + ")")
	args = append(args, ownerAgent)
	for _, t := range types {
		args = append(args, string(t))
	}
	now := at.UTC()
	sb.WriteString(" AND " + prefix + "valid_from <= ? AND " + prefix + "invalidated_at IS NULL AND (" + prefix + "valid_until IS NULL OR " + prefix + "valid_until > ?) AND (" + prefix + "expires_at IS NULL OR " + prefix + "expires_at > ?))")
	return append(args, now, now, now)
}
