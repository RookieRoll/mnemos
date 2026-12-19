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

// defaultGraphSearchInput derives the scope available on ctx for legacy graph
// query callers that do not carry a SearchInput.
func defaultGraphSearchInput(ctx context.Context) memory.SearchInput {
	if agent, project, ok := access.FixedScopeFromContext(ctx); ok {
		return memory.SearchInput{AgentID: agent, Project: project}
	}
	if identity, ok := access.IdentityFromContext(ctx); ok {
		return memory.SearchInput{AgentID: identity.SubjectID, Project: identity.ProjectID}
	}
	return memory.SearchInput{}
}

func graphSearchInstant(in memory.SearchInput) time.Time {
	if !in.AsOf.IsZero() {
		return in.AsOf.UTC()
	}
	return time.Now().UTC()
}

// appendSearchScopePredicate pushes the search scope into a graph SQL query.
// In a fixed shared-read context it admits the caller's own rows plus the
// same-project shareable projection; otherwise it applies the supplied scope.
func appendSearchScopePredicate(sb *strings.Builder, args []any, alias string, ctx context.Context, in memory.SearchInput, at time.Time) []any {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if sharedReadEnabled(ctx, in.Project, in.AgentID, in.IncludeRaw, in.IncludeStale, in.AsOf) {
		sb.WriteString(" AND " + prefix + "project = ? AND (" + prefix + "agent_id = ? OR ")
		args = append(args, in.Project, in.AgentID)
		args = appendSharedKnowledgePredicate(sb, args, alias, in.AgentID, at)
		sb.WriteString(")")
		return args
	}
	if in.Project != "" {
		sb.WriteString(" AND " + prefix + "project = ?")
		args = append(args, in.Project)
	}
	if in.AgentID != "" {
		sb.WriteString(" AND " + prefix + "agent_id = ?")
		args = append(args, in.AgentID)
	}
	return args
}

// appendContradictionScopePredicate keeps legacy non-fixed contradiction
// semantics intact while enforcing fixed-scope ownership/sharing in SQL.
func appendContradictionScopePredicate(sb *strings.Builder, args []any, alias string, ctx context.Context, in memory.SearchInput, at time.Time) []any {
	if !access.HasFixedScope(ctx) {
		return args
	}
	return appendSearchScopePredicate(sb, args, alias, ctx, in, at)
}

// appendGraphValidityPredicate mirrors the main search validity window so
// future valid_from and stale facts cannot leak through graph edges.
func appendGraphValidityPredicate(sb *strings.Builder, args []any, alias string, in memory.SearchInput, at time.Time) []any {
	if in.IncludeStale {
		return args
	}
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	t := at.UTC()
	sb.WriteString(" AND " + prefix + "valid_from <= ? AND (" + prefix + "invalidated_at IS NULL OR " + prefix + "invalidated_at > ?) AND (" + prefix + "valid_until IS NULL OR " + prefix + "valid_until > ?) AND (" + prefix + "expires_at IS NULL OR " + prefix + "expires_at > ?)")
	return append(args, t, t, t, t)
}

// appendNeighborSearchPredicate mirrors expansionVisible's non-scope filters
// before the per-parent cap so filtered neighbours cannot consume slots.
func appendNeighborSearchPredicate(sb *strings.Builder, args []any, alias string, in memory.SearchInput) []any {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if !in.IncludeRaw {
		sb.WriteString(" AND " + prefix + "trust_tier != 'raw'")
	}
	if in.TopicKey != "" {
		sb.WriteString(" AND " + prefix + "topic_key = ?")
		args = append(args, in.TopicKey)
	}
	if in.Type != "" {
		sb.WriteString(" AND " + prefix + "obs_type = ?")
		args = append(args, string(in.Type))
	}
	if in.MinImportance > 0 {
		sb.WriteString(" AND " + prefix + "importance >= ?")
		args = append(args, in.MinImportance)
	}
	for _, tag := range in.Tags {
		sb.WriteString(" AND EXISTS (SELECT 1 FROM json_each(" + prefix + "tags) je WHERE je.value = ?)")
		args = append(args, tag)
	}
	return args
}
