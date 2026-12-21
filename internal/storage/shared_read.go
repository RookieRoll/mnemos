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
// another Bot's shared curated knowledge: the latest verification event must
// be a matching-hash approve, or (when strict sharing is off) no verification
// event may exist and legacy source_kind=user applies. Reject/revoke/stale
// approvals block both branches. The caller supplies project/own-agent
// branches so the whole condition stays one SQL WHERE clause.
func appendSharedKnowledgePredicate(ctx context.Context, sb *strings.Builder, args []any, alias, ownerAgent string, at time.Time) []any {
	// Qualify outer columns explicitly: the correlated verification subqueries
	// also have project/author_id/id columns, so an unqualified name would bind
	// to the inner table instead of the observation being projected.
	table := alias
	if table == "" {
		table = "observations"
	}
	prefix := table + "."
	types := memory.SharedKnowledgeTypes
	sb.WriteString("(" + prefix + "scope = 'project' AND " + prefix + "agent_id <> ? AND " + prefix + "trust_tier = 'curated' AND " + prefix + "obs_type IN (" + placeholders(len(types)) + ")")
	args = append(args, ownerAgent)
	for _, t := range types {
		args = append(args, string(t))
	}
	id := prefix + "id"
	// Only a trusted approve event can authorize sharing; imported/untrusted
	// events preserve history but never self-grant authority. The event must
	// be the latest revision and match the current content hash, project and
	// author. Any reject/revoke/stale/untrusted event blocks the legacy branch
	// because that branch is allowed only when no verification event exists.
	sb.WriteString(" AND (EXISTS (SELECT 1 FROM observation_verifications v WHERE v.observation_id = " + id +
		" AND v.project = " + prefix + "project AND v.author_id = " + prefix + "agent_id" +
		" AND v.decision = 'approve' AND v.trusted = 1 AND v.content_hash = " + prefix + "content_hash" +
		" AND v.revision = (SELECT MAX(v2.revision) FROM observation_verifications v2 WHERE v2.observation_id = " + id + "))")
	legacy := prefix + "source_kind = 'user' AND NOT EXISTS (SELECT 1 FROM observation_verifications v3 WHERE v3.observation_id = " + id + ")"
	if memory.VerificationPolicyFromContext(ctx).RequireForNewSharing {
		legacy += " AND EXISTS (SELECT 1 FROM observation_verification_legacy b WHERE b.observation_id = " + id +
			" AND b.project = COALESCE(" + prefix + "project, '') AND b.author_id = " + prefix + "agent_id" +
			" AND b.content_hash = COALESCE(" + prefix + "content_hash, ''))"
	}
	sb.WriteString(" OR (" + legacy + "))")
	now := at.UTC()
	sb.WriteString(" AND " + prefix + "valid_from <= ? AND " + prefix + "invalidated_at IS NULL AND (" + prefix + "valid_until IS NULL OR " + prefix + "valid_until > ?) AND (" + prefix + "expires_at IS NULL OR " + prefix + "expires_at > ?))")
	return append(args, now, now, now)
}

// defaultGraphSearchInput derives the scope available on ctx for legacy graph
// query callers that do not carry a SearchInput.
func defaultGraphSearchInput(ctx context.Context) memory.SearchInput {
	if scope, subject, project, ok := memory.ReadScopeFromContext(ctx); ok && scope != "" && scope != memory.ScopeProject {
		return memory.SearchInput{Scope: scope, AgentID: subject, Project: project}
	}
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

// searchAuthTime is the current authorization instant. Service reads attach
// it to ctx; direct store callers fall back to wall clock. It is deliberately
// distinct from in.AsOf (record validity interval only).
func searchAuthTime(ctx context.Context) time.Time {
	if at, ok := memory.AuthTimeFromContext(ctx); ok {
		return at.UTC()
	}
	return time.Now().UTC()
}

// recordValidityInstant returns the historical instant selected by as_of, or
// the current authorization instant for a live query.
func recordValidityInstant(asOf, authAt time.Time) time.Time {
	if !asOf.IsZero() {
		return asOf.UTC()
	}
	return authAt.UTC()
}

// appendProjectVisibility writes the legacy/project visibility clause
// (own rows in the selected project, or shared same-project knowledge in a
// fixed shared-read context) prefixed with AND. It always excludes the
// personal domain.
func appendProjectVisibility(sb *strings.Builder, args []any, alias string, ctx context.Context, in memory.SearchInput, at time.Time) []any {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if sharedReadEnabled(ctx, in.Project, in.AgentID, in.IncludeRaw, in.IncludeStale, in.AsOf) {
		sb.WriteString(" AND " + prefix + "scope = 'project' AND " + prefix + "project = ? AND (" + prefix + "agent_id = ? OR ")
		args = append(args, in.Project, in.AgentID)
		args = appendSharedKnowledgePredicate(ctx, sb, args, alias, in.AgentID, at)
		sb.WriteString(")")
		return args
	}
	sb.WriteString(" AND " + prefix + "scope = 'project'")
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

// appendPersonalVisibility fails closed on the shared observations table:
// personal rows live only in personal_observations and are merged by callers
// through dedicated personal helpers.
func appendPersonalVisibility(sb *strings.Builder, args []any, alias, subject string) []any {
	_ = alias
	_ = subject
	sb.WriteString(" 1=0")
	return args
}

// appendGlobalGrantPredicate writes the explicit approved-global-grant clause.
// It joins the original project observation by all bound fields: author,
// source project, content hash/version, formal 8 types, curated tier, live/
// expiry, and a current trusted matching-hash approve verification event.
// Revoked/rejected/stale/untrusted/expired grants never match. applicable
// project is matched exactly (” is the explicit no-project audience).
func appendGlobalGrantPredicate(ctx context.Context, sb *strings.Builder, args []any, alias, subject, applicableProject string, authAt time.Time) []any {
	table := alias
	if table == "" {
		table = "observations"
	}
	prefix := table + "."
	if subject == "" || !memory.GlobalReadEnabled(ctx) {
		sb.WriteString(" 1=0")
		return args
	}
	types := memory.SharedKnowledgeTypes
	// Grant expiry, row liveness and the latest verification are current
	// authorization facts: neither as_of nor include_stale may resurrect them.
	now := authAt.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	sb.WriteString(" EXISTS (SELECT 1 FROM observation_global_grants gg WHERE gg.observation_id = " + prefix + "id" +
		" AND gg.status = 'approved' AND gg.audience_subject = ? AND gg.applicable_project = ? AND gg.valid_until > ?" +
		" AND gg.content_hash = COALESCE(" + prefix + "content_hash, '') AND gg.author_id = " + prefix + "agent_id" +
		" AND gg.source_project = COALESCE(" + prefix + "project, '') AND " + prefix + "scope = 'project'" +
		" AND " + prefix + "trust_tier = 'curated' AND " + prefix + "obs_type IN (" + placeholders(len(types)) + ")" +
		" AND " + prefix + "valid_from <= ? AND " + prefix + "invalidated_at IS NULL" +
		" AND (" + prefix + "valid_until IS NULL OR " + prefix + "valid_until > ?)" +
		" AND (" + prefix + "expires_at IS NULL OR " + prefix + "expires_at > ?)" +
		" AND EXISTS (SELECT 1 FROM observation_verifications v WHERE v.observation_id = " + prefix + "id" +
		" AND v.project = COALESCE(" + prefix + "project, '') AND v.author_id = " + prefix + "agent_id" +
		" AND v.content_hash = COALESCE(" + prefix + "content_hash, '') AND v.decision = 'approve' AND v.trusted = 1" +
		" AND v.revision = (SELECT MAX(v2.revision) FROM observation_verifications v2 WHERE v2.observation_id = " + prefix + "id" + ")))")
	args = append(args, subject, applicableProject, now)
	for _, t := range types {
		args = append(args, string(t))
	}
	args = append(args, now, now, now)
	return args
}

// appendSearchScopePredicate pushes the explicit read scope into search and
// graph SQL queries. Empty scope keeps legacy project/shared behavior (old
// clients); explicit personal/global/combined add only their bounded domains.
func appendSearchScopePredicate(sb *strings.Builder, args []any, alias string, ctx context.Context, in memory.SearchInput, authAt time.Time) []any {
	prefix := ""
	if alias != "" {
		prefix = alias + "."
	}
	if authAt.IsZero() {
		authAt = searchAuthTime(ctx)
	}
	recordAt := recordValidityInstant(in.AsOf, authAt)
	scope := in.Scope
	switch scope {
	case memory.ScopePersonal:
		// Personal observations live in dedicated tables; the shared
		// observations table must never satisfy a personal query.
		sb.WriteString(" AND 1=0")
		return args
	case memory.ScopeGlobal:
		sb.WriteString(" AND (")
		args = appendGlobalGrantPredicate(ctx, sb, args, alias, in.AgentID, in.Project, authAt)
		sb.WriteString(")")
		return args
	case memory.ScopeCombined:
		// Shared-table combined reads contain only project visibility and
		// approved global grants; personal rows are merged from the dedicated
		// personal storage by the caller. Project/shared visibility uses the
		// record validity instant (and keeps same-project sharing for a live
		// query even when global publication is disabled); global grants use
		// the current authorization instant.
		if in.Project != "" {
			sb.WriteString(" AND ((1=1")
			args = appendProjectVisibility(sb, args, alias, ctx, in, recordAt)
			sb.WriteString(") OR (")
			args = appendGlobalGrantPredicate(ctx, sb, args, alias, in.AgentID, in.Project, authAt)
			sb.WriteString("))")
			return args
		}
		sb.WriteString(" AND (")
		args = appendGlobalGrantPredicate(ctx, sb, args, alias, in.AgentID, in.Project, authAt)
		sb.WriteString(")")
		return args
	default:
		sb.WriteString(" AND (1=1")
		args = appendProjectVisibility(sb, args, alias, ctx, in, recordAt)
		sb.WriteString(")")
		_ = prefix
		return args
	}
}

// appendContradictionScopePredicate keeps legacy non-fixed contradiction
// semantics intact while enforcing fixed-scope ownership/sharing in SQL.
func appendContradictionScopePredicate(sb *strings.Builder, args []any, alias string, ctx context.Context, in memory.SearchInput, at time.Time) []any {
	if !access.HasFixedScope(ctx) && in.Scope == "" {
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
func appendNeighborSearchPredicate(sb *strings.Builder, args []any, db *dbHandle, alias string, in memory.SearchInput) []any {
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
		sb.WriteString(" AND " + db.tagExistsPredicate(alias))
		args = append(args, tag)
	}
	return args
}

// applyReadScopeContext lets legacy helper readers (prewarm/search helpers
// that do not accept a SearchInput) honor the explicit read scope chosen by a
// trusted transport handler. Explicit input scope always wins; legacy empty
// scope without a context marker keeps original project behavior.
func applyReadScopeContext(ctx context.Context, in memory.SearchInput) memory.SearchInput {
	if in.Scope != "" {
		return in
	}
	scope, subject, project, ok := memory.ReadScopeFromContext(ctx)
	if !ok || scope == "" || scope == memory.ScopeProject {
		return in
	}
	in.Scope = scope
	if subject != "" {
		in.AgentID = subject
	}
	in.Project = project
	return in
}
