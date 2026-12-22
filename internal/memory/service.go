package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/cue"

	"github.com/oklog/ulid/v2"

	"github.com/polyxmedia/mnemos/internal/contextfmt"
	"github.com/polyxmedia/mnemos/internal/injection"
	"github.com/polyxmedia/mnemos/internal/maintenance"
	"github.com/polyxmedia/mnemos/internal/safety"
)

// Embedder is the minimal interface memory.Service needs from an embedding
// provider — the full interface lives in internal/embedding. Redeclared
// here to avoid an import cycle and keep the service boundary clean.
type Embedder interface {
	Embed(ctx context.Context, text string) ([]float32, error)
	Dimension() int
	Model() string
}

// InjectionRecorder is the narrow surface the memory service needs from
// the injection log: one batched write per Context block. Declared at the
// consumer so tests can capture surfacings with a small fake. Log is
// fire-and-forget — a failed measurement write never fails the Context call.
type InjectionRecorder interface {
	Log(ctx context.Context, channel injection.Channel, agentID, project, sessionID string, refs []injection.Ref) error
}

// Service is the agent-facing API over observations. It owns ID assignment,
// timestamp defaults, ranking, supersession, and token-budgeted context
// packing. Transports (MCP, HTTP, CLI) call Service methods, never the Store
// directly.
type Service struct {
	store            Store
	ranker           *Ranker
	hybrid           HybridParams
	embedder         Embedder
	injections       InjectionRecorder
	clock            func() time.Time
	defaultLimit     int
	maxContextTokens int
	// nearDupWindow is the resolved near-duplicate merge window (see
	// Config.NearDupWindow). Zero means near-duplicate merging is disabled and
	// only exact content-hash dedup runs.
	nearDupWindow time.Duration
	// lowConfidenceThreshold abstains when no primary hit reaches it.
	// Zero disables abstention (default) and preserves legacy search output.
	lowConfidenceThreshold float64
	// utilityEnabledFlag gates the experimental bounded utility multiplier.
	// False (default) keeps legacy ranking untouched.
	utilityEnabledFlag bool
	// rerankEnabledFlag gates the bounded in-process lexical reranker on the
	// final authorized result window. False (default) keeps legacy order.
	rerankEnabledFlag bool
	// verification holds the project reviewer allowlist and strict sharing gate.
	verification VerificationConfig
	// publication holds the independent global-publication approver policy.
	publication GlobalPublicationConfig
	// scopeCaps states which scope domains the serving transport has proven a
	// trusted identity/authorization for. Zero value fails closed to project.
	scopeCaps ScopeCapabilities
	// writeStats holds sanitized low-cardinality write reliability counters.
	writeStats *writeStatsRecorder
}

// Config bundles injected dependencies for the memory service.
type Config struct {
	Store      Store
	RankParams RankParams
	Hybrid     HybridParams
	Embedder   Embedder
	// Injections is optional; when nil, Context blocks are not recorded
	// in the injection-event log.
	Injections InjectionRecorder
	Clock      func() time.Time
	AgentID    string
	// DefaultLimit and MaxContextTokens apply only when callers omit limits.
	DefaultLimit     int
	MaxContextTokens int
	// NearDupWindow bounds near-duplicate merging on save: a save folds into a
	// live observation in the same (agent, project) whose content normalizes
	// identically, or that shares the save's session id and non-empty title,
	// only while that observation was last touched inside this window.
	// nil selects DefaultNearDupWindow (24h), which is the shipped default. A
	// pointer to a zero duration is the operator's explicit "0s": near-duplicate
	// merging is disabled and only exact content-hash dedup remains. The knob is
	// the [search].near_dup_window setting.
	NearDupWindow *time.Duration
	// LowConfidenceThreshold, when > 0, abstains (empty results) if every
	// primary hit scores below it. Zero keeps legacy behavior.
	LowConfidenceThreshold float64
	// UtilityEnabled turns on the experimental bounded utility multiplier.
	// False (default) preserves legacy ranking and skips utility reads.
	UtilityEnabled bool
	// RerankEnabled turns on the bounded in-process lexical reranker for the
	// final authorized result window. False (default) preserves legacy order.
	RerankEnabled bool
	// Verification configures independent cross-Bot verification and strict
	// new-sharing gating. Zero value preserves legacy sharing compatibility.
	Verification VerificationConfig
	// GlobalPublication independently configures global publication approval,
	// revocation, and listing. Zero value keeps global publication closed.
	GlobalPublication GlobalPublicationConfig
	// ScopeCapabilities declares scopes proven by the serving transport. Zero
	// value advertises legacy project behavior only (fail-closed).
	ScopeCapabilities ScopeCapabilities
}

// NewService builds a Service from a Store and ranking params.
func NewService(cfg Config) *Service {
	if cfg.DefaultLimit <= 0 {
		cfg.DefaultLimit = 20
	}
	if cfg.MaxContextTokens <= 0 {
		cfg.MaxContextTokens = 2000
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	params := cfg.RankParams
	if params == (RankParams{}) {
		params = DefaultRankParams()
	}
	hybrid := cfg.Hybrid
	if hybrid == (HybridParams{}) {
		// An entirely zero struct means "unspecified". For an explicit pure
		// vector request (Alpha=0), callers must populate the other fields via
		// HybridParamsWithAlpha(0) or DefaultHybridParams().
		hybrid = DefaultHybridParams()
	}
	hybrid = hybrid.fillDefaults()
	return &Service{
		store:                  cfg.Store,
		ranker:                 NewRanker(params),
		hybrid:                 hybrid,
		embedder:               cfg.Embedder,
		injections:             cfg.Injections,
		clock:                  cfg.Clock,
		defaultLimit:           cfg.DefaultLimit,
		maxContextTokens:       cfg.MaxContextTokens,
		nearDupWindow:          resolveNearDupWindow(cfg.NearDupWindow),
		lowConfidenceThreshold: cfg.LowConfidenceThreshold,
		utilityEnabledFlag:     cfg.UtilityEnabled,
		rerankEnabledFlag:      cfg.RerankEnabled,
		verification:           cfg.Verification,
		publication:            cfg.GlobalPublication,
		scopeCaps:              cfg.ScopeCapabilities,
		writeStats:             newWriteStatsRecorder(),
	}
}

// HybridEnabled reports whether vector search is active.
func (s *Service) HybridEnabled() bool {
	return s.embedder != nil && s.embedder.Dimension() > 0
}

// UtilityEnabled reports whether the experimental bounded utility multiplier
// is enabled for this service.
func (s *Service) UtilityEnabled() bool { return s.utilityEnabled() }

// RerankEnabled reports whether the bounded lexical reranker is enabled for
// this service.
func (s *Service) RerankEnabled() bool { return s.rerankEnabledFlag }

// HybridAlpha reports the effective keyword weight used by this service
// (0.0 pure semantic, 1.0 pure keyword, default 0.5).
func (s *Service) HybridAlpha() float64 {
	return s.hybrid.Alpha
}

// Save creates a new observation from agent-provided input, or bumps the
// access counter on an existing one instead of duplicating it. Dedup runs in
// two layers, in this order:
//
//  1. Exact content hash, unconditional: the same (agent, project, content
//     hash, topic, evidence identity) already live bumps that row.
//  2. Near-duplicate fold, bounded by the configured window: a live row in the
//     same (agent, project) whose content normalizes identically — plain prose
//     ignores case, whitespace runs and trailing sentence marks, while a body
//     with interior punctuation or symbols is compared literally — or a live
//     row sharing the save's session id, non-empty title and numeric tokens,
//     without a changed syntax-bearing body, is folded in. The
//     survivor's access count is bumped, the merged-away body is retained
//     verbatim in a provenance record, and no second live row is created.
//
// A normalized-identical row outside the window is never merged: the save
// inserts and SaveResult.NearDupHint names the candidate. Returns SaveResult so
// callers can tell a fresh insert from a fold.
//
// The layers resolve inside the store's write transaction when it offers one
// (the SQLite store does, so a concurrent duplicate cannot slip between lookup
// and insert). A plain store without that transaction boundary keeps exact-hash
// dedup only: near-duplicate folding requires the transactional surface.
func (s *Service) Save(ctx context.Context, in SaveInput) (res *SaveResult, saveErr error) {
	start := time.Now()
	if s.writeStats != nil {
		defer func() { s.writeStats.observe(time.Since(start), res, saveErr) }()
	}
	ctx = WithVerificationPolicy(ctx, s.verification)
	if in.Project == "*" {
		return nil, fmt.Errorf("memory: wildcard project cannot be written directly; global publication applies only to an existing verified project record: %w", access.ErrDenied)
	}
	scope, err := ParseScope(string(in.Scope))
	if err != nil {
		return nil, err
	}
	switch scope {
	case ScopeGlobal:
		return nil, fmt.Errorf("memory: global scope is publication-only and cannot be written directly on the save path: %w", access.ErrDenied)
	case ScopeCombined:
		return nil, fmt.Errorf("memory: combined/all/auto scope is read-only and cannot be written: %w", access.ErrDenied)
	case "", ScopeProject, ScopePersonal:
	default:
		return nil, fmt.Errorf("memory: invalid write scope %q: %w", string(scope), access.ErrDenied)
	}
	if scope == "" {
		in.AgentID, in.Project, err = access.Scope(ctx, in.AgentID, in.Project, access.Capture)
		if err != nil {
			return nil, fmt.Errorf("memory: save scope denied: %w", err)
		}
		in.AgentID, in.Project, err = access.Scope(ctx, in.AgentID, in.Project, access.Write)
		if err != nil {
			return nil, fmt.Errorf("memory: write scope denied: %w", err)
		}
	} else {
		var subject, project string
		ctx, scope, subject, project, err = resolveScopeActor(ctx, scope, in.AgentID, in.Project, access.Capture)
		if err != nil {
			return nil, fmt.Errorf("memory: save scope denied: %w", err)
		}
		if !access.CapabilityAllowed(ctx, access.Write) {
			return nil, fmt.Errorf("memory: write scope denied: %w", access.ErrDenied)
		}
		if scope == ScopePersonal {
			ctx = access.WithPersonalScope(ctx, subject)
			in.AgentID, in.Project = subject, ""
		} else {
			in.AgentID, in.Project = subject, project
		}
	}
	if identity, bound := access.IdentityFromContext(ctx); bound && scope != ScopePersonal {
		if in.SessionID != "" && in.SessionID != identity.SessionID {
			return nil, fmt.Errorf("memory: save scope denied: %w", access.ErrDenied)
		}
		in.SessionID = identity.SessionID
	}
	if scope == ScopePersonal && in.SessionID != "" {
		checker, ok := s.store.(interface {
			PersonalSessionOwner(context.Context, string) (string, error)
		})
		if !ok {
			return nil, fmt.Errorf("memory: personal session binding unavailable: %w", access.ErrDenied)
		}
		owner, err := checker.PersonalSessionOwner(ctx, in.SessionID)
		if err != nil || owner != in.AgentID {
			return nil, fmt.Errorf("memory: personal session scope conflict: %w", access.ErrDenied)
		}
		// The legacy observations.session_id column references project
		// sessions only. Personal session ownership was validated above and
		// checkpoints bind the personal session server-side, so the personal
		// observation row carries no project-session foreign key.
		in.SessionID = ""
	}
	canonicalCues := make([]string, 0, len(in.Cues))
	seenCues := make(map[string]bool, len(in.Cues))
	for _, raw := range in.Cues {
		parsed, err := cue.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("save: invalid cue: %w", err)
		}
		canonical := parsed.String()
		if !seenCues[canonical] {
			canonicalCues = append(canonicalCues, canonical)
			seenCues[canonical] = true
		}
	}
	sort.Strings(canonicalCues)
	in.Cues = canonicalCues
	if strings.TrimSpace(in.Title) == "" {
		return nil, fmt.Errorf("save: title is required")
	}
	if strings.TrimSpace(in.Content) == "" {
		return nil, fmt.Errorf("save: content is required")
	}
	if !in.Type.Valid() {
		return nil, fmt.Errorf("save: invalid obs_type %q", in.Type)
	}
	if in.Importance == 0 {
		in.Importance = 5
	}
	if in.Importance < 1 || in.Importance > 10 {
		return nil, fmt.Errorf("save: importance must be 1..10")
	}

	now := s.clock().UTC()
	validFrom := now
	if in.ValidFrom != nil {
		validFrom = in.ValidFrom.UTC()
	}

	agent := defaultString(in.AgentID, "default")
	hash := hashContent(in.Type, in.Title, in.Content, in.Rationale, in.Structured)

	sourceKind := in.SourceKind
	sourceExplicit := sourceKind != ""
	trustExplicit := in.TrustTier != ""
	if !sourceExplicit {
		// No explicit trusted provenance: record the honest agent-inference
		// source. It remains author-private while staying readable by its
		// author.
		sourceKind = SourceAgentInference
	}
	if !sourceKind.Valid() {
		return nil, fmt.Errorf("save: invalid source_kind %q", sourceKind)
	}
	trustTier := in.TrustTier
	if !trustExplicit {
		trustTier = TrustCurated
	}
	if !trustTier.Valid() {
		return nil, fmt.Errorf("save: invalid trust_tier %q", trustTier)
	}
	// Cross-Bot sharing requires BOTH provenance fields to be explicitly
	// supplied with the exact shareable tuple (user, curated). Keep every
	// partial/omitted combination author-visible where possible, but make it
	// fail the shared-read predicate (and never allow a non-user/omitted
	// source to self-promote to skill).
	switch {
	case sourceExplicit && trustExplicit:
		trustTier = clampTrustTier(sourceKind, trustTier)
	case !sourceExplicit && trustExplicit:
		// Omitted source_kind is the non-user default. An explicit raw tier
		// stays raw, curated remains author-visible (source_kind already
		// prevents sharing), and skill is rejected by the non-user clamp.
		if trustTier == TrustSkill {
			trustTier = TrustRaw
		}
	case sourceExplicit && !trustExplicit:
		if sourceKind == SourceUser {
			// Preserve the real source_kind but quarantine the record to raw:
			// trust_tier was not explicitly provided, so it must not enter the
			// curated sharing layer or masquerade as a promoted skill.
			trustTier = TrustRaw
		} else {
			trustTier = clampTrustTier(sourceKind, TrustCurated)
		}
	}

	topic, err := NormalizeTopic(in.TopicKey)
	if err != nil {
		return nil, err
	}
	if err := scanTopicWrite(topic); err != nil {
		return nil, err
	}
	evidence, err := NormalizeEvidence(in.Evidence, false)
	if err != nil {
		return nil, err
	}
	evolution, atomic := s.store.(EvolutionStore)
	var event *SaveEvent
	if in.EventKey != "" {
		in.EventKey = strings.TrimSpace(in.EventKey)
		if len(in.EventKey) > 256 || in.EventKey == "" {
			return nil, fmt.Errorf("save: event_key must be 1..256 bytes")
		}
		if !atomic {
			return nil, fmt.Errorf("memory: store does not support transactional event receipts")
		}
		payload := in
		payload.EventKey = ""
		payload.SessionID = ""
		payload.Scope = ""
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("memory: encode save event payload: %w", err)
		}
		payloadHash := sha256.Sum256(encoded)
		domain := "observation.save"
		eventProject := in.Project
		if scope == ScopePersonal {
			domain = "observation.personal.save"
			eventProject = ""
		}
		event = &SaveEvent{Domain: domain, SubjectID: agent, ProjectID: eventProject, Key: in.EventKey, PayloadHash: hex.EncodeToString(payloadHash[:])}
	}
	if !atomic {
		if topic != "" || len(evidence) > 0 || in.ReplacesID != "" || len(in.Cues) > 0 {
			return nil, fmt.Errorf("memory: store does not support transactional metadata")
		}
		// Exact dedup: if the same (agent, project, content_hash) already lives,
		// bump access and return without writing. Invalidated rows don't count —
		// a re-save can legitimately resurrect a superseded fact. The
		// near-duplicate layers below this one need the store's write
		// transaction, so a plain store stops here.
		if existing, err := s.store.FindByContentHash(ctx, agent, in.Project, hash); err != nil {
			return nil, fmt.Errorf("dedup lookup: %w", err)
		} else if existing != nil && existing.SourceKind == sourceKind && existing.TrustTier == trustTier && SameSaveFactTime(*existing, in.ValidFrom, in.ValidUntil, now) {
			if err := s.store.BumpAccess(ctx, existing.ID); err != nil {
				return nil, err
			}
			return &SaveResult{Observation: existing, Deduped: true}, nil
		}

	}

	var obsScope Scope
	if scope == ScopePersonal {
		obsScope = ScopePersonal
	}
	o := &Observation{
		ID:          ulid.Make().String(),
		SessionID:   in.SessionID,
		AgentID:     agent,
		Project:     in.Project,
		Scope:       obsScope,
		Title:       in.Title,
		Content:     in.Content,
		Type:        in.Type,
		Tags:        in.Tags,
		Importance:  in.Importance,
		CreatedAt:   now,
		ValidFrom:   validFrom,
		ValidUntil:  in.ValidUntil,
		ContentHash: hash,
		// Derived second key; hashContent's definition and value are untouched.
		ContentHashNormalized: hashNormalized(in.Content),
		Structured:            in.Structured,
		Rationale:             in.Rationale,
		SourceKind:            sourceKind,
		TrustTier:             trustTier,
		DerivedFrom:           in.DerivedFrom,
		Pinned:                in.Pinned,
		TopicKey:              topic, Evidence: evidence,
	}
	// Pinning wins over TTL: core memory cannot silently expire.
	if in.TTLDays > 0 && !in.Pinned {
		t := now.AddDate(0, 0, in.TTLDays)
		o.ExpiresAt = &t
	}

	// Optional embedding happens outside the write transaction. Failures remain
	// non-fatal; locators/evidence never enter embedding input or trigger I/O.
	if s.HybridEnabled() {
		if vec, err := s.embedder.Embed(ctx, embedText(o)); err == nil && len(vec) > 0 {
			o.Embedding = vec
			o.EmbeddingModel = s.embedder.Model()
		}
	}
	if atomic {
		requestHash := ""
		if in.ReplacesID != "" {
			var err error
			requestHash, err = replacementRequestHash(in, sourceKind, trustTier, agent, topic, evidence)
			if err != nil {
				return nil, err
			}
		}
		return evolution.SaveEvolution(ctx, EvolutionSave{Observation: o, Event: event, Cues: in.Cues, ReplacesID: in.ReplacesID, UnpinReplacement: in.UnpinReplacement, TopicExplicit: topic != "", ValidFromExplicit: in.ValidFrom != nil, RequestHash: requestHash, Now: now, Clock: s.clock, NearDupWindow: s.nearDupWindow})
	}
	if err := s.store.Insert(ctx, o); err != nil {
		return nil, err
	}

	return &SaveResult{Observation: o, Deduped: false}, nil
}

// SaveDreamJournalFenced saves an explicit dream journal with the cycle ID as
// its stable observation ID. A retry returns that same row without a Get or
// access-count mutation; the storage transaction validates the active fence.
func (s *Service) SaveDreamJournalFenced(ctx context.Context, fence maintenance.Fence, in SaveInput) (*SaveResult, error) {
	if fence.OwnerToken == "" || fence.CycleID == "" {
		return nil, maintenance.ErrFenceLost
	}
	if strings.TrimSpace(in.Title) == "" {
		return nil, fmt.Errorf("dream journal: title is required")
	}
	if strings.TrimSpace(in.Content) == "" {
		return nil, fmt.Errorf("dream journal: content is required")
	}
	in.Type = TypeDream
	if in.Importance == 0 {
		in.Importance = 3
	}
	if in.Importance < 1 || in.Importance > 10 {
		return nil, fmt.Errorf("dream journal: importance must be 1..10")
	}
	now := s.clock().UTC()
	validFrom := now
	if in.ValidFrom != nil {
		validFrom = in.ValidFrom.UTC()
	}
	agent := defaultString(in.AgentID, "default")
	sourceKind := in.SourceKind
	if sourceKind == "" {
		sourceKind = SourceUser
	}
	if !sourceKind.Valid() {
		return nil, fmt.Errorf("dream journal: invalid source_kind %q", sourceKind)
	}
	trustTier := in.TrustTier
	if trustTier == "" {
		trustTier = TrustCurated
	}
	if !trustTier.Valid() {
		return nil, fmt.Errorf("dream journal: invalid trust_tier %q", trustTier)
	}
	trustTier = clampTrustTier(sourceKind, trustTier)
	topic, err := NormalizeTopic(in.TopicKey)
	if err != nil {
		return nil, err
	}
	if err := scanTopicWrite(topic); err != nil {
		return nil, err
	}
	tags := append([]string(nil), in.Tags...)
	cycleTag := "dream-cycle:" + fence.CycleID
	hasCycleTag := false
	for _, tag := range tags {
		hasCycleTag = hasCycleTag || tag == cycleTag
	}
	if !hasCycleTag {
		tags = append(tags, cycleTag)
	}
	o := &Observation{
		ID: fence.CycleID, SessionID: in.SessionID, AgentID: agent,
		Project: in.Project, Title: in.Title, Content: in.Content,
		Type: TypeDream, Tags: tags, Importance: in.Importance,
		CreatedAt: now, ValidFrom: validFrom,
		ValidUntil: in.ValidUntil, ContentHash: hashContent(TypeDream, in.Title, in.Content, in.Rationale, in.Structured),
		Structured: in.Structured, Rationale: in.Rationale,
		SourceKind: sourceKind, TrustTier: trustTier,
		DerivedFrom: in.DerivedFrom, Pinned: false, TopicKey: topic,
	}
	if in.TTLDays > 0 {
		expires := now.AddDate(0, 0, in.TTLDays)
		o.ExpiresAt = &expires
	}
	if s.HybridEnabled() {
		if vec, err := s.embedder.Embed(ctx, embedText(o)); err == nil && len(vec) > 0 {
			o.Embedding = vec
			o.EmbeddingModel = s.embedder.Model()
		}
	}
	store, ok := s.store.(FencedJournalStore)
	if !ok {
		return nil, fmt.Errorf("dream journal: fenced store not configured")
	}
	return store.SaveDreamJournalFenced(ctx, fence, o)
}

// Restore reinserts an exported observation verbatim, preserving its ID,
// bi-temporal timestamps, provenance, trust tier, pinned status, access
// count, and content hash. It is the fidelity-import counterpart to Save:
// where Save mints a new
// ID, stamps fresh timestamps, runs content-hash dedup, and clamps the trust
// tier, Restore does none of that. It is the trusted path for restoring a
// full-store dump (the JSON equivalent of copying the database file), so it
// does not quarantine or re-scan. Returns true when a row was written, false
// when an observation with the same ID was already present and skipped.
func (s *Service) Restore(ctx context.Context, o *Observation) (bool, error) {
	ctx = WithVerificationPolicy(ctx, s.verification)
	if err := access.Enforce(ctx, "", "", access.Write); err != nil {
		return false, fmt.Errorf("memory: restore scope denied: %w", err)
	}
	normalized, err := NormalizeRestoreObservation(*o)
	if err != nil {
		return false, err
	}
	return s.store.Restore(ctx, &normalized)
}

// clampTrustTier enforces the quarantine invariant: only user-authored
// observations may occupy the tier the caller requested. Every other source
// — tool output, agent inference, imports, and dream — is forced to raw no
// matter what trust_tier the caller asked for. This is the server-side
// backstop behind the Bet 2 provenance model; without it the quarantine is
// opt-in by the writer, so poisoned tool output or an injection-driven agent
// could land straight in the searchable curated set just by leaving
// trust_tier unset.
//
// SourceDream is deliberately NOT trusted here. Nothing internal writes with
// SourceDream (the dream pass journals as the default SourceUser), so the
// only way a row carries it is an external mnemos_save asserting
// source_kind="dream" — which would otherwise be a free pass into the
// trusted tier. If a future internal consolidation path needs to write
// trusted dream content, it must set the tier through a privileged path, not
// by self-asserting this source kind over the public tool surface.
func clampTrustTier(sk SourceKind, requested TrustTier) TrustTier {
	if sk == SourceUser {
		return requested
	}
	return TrustRaw
}

// embedText assembles the text we embed for an observation. Title + content
// + rationale produces a richer signal than content alone.
func embedText(o *Observation) string {
	parts := []string{o.Title, o.Content}
	if o.Rationale != "" {
		parts = append(parts, o.Rationale)
	}
	return strings.Join(parts, "\n")
}

// ContentHash is the single cross-layer content identity rule used by legacy
// backfill and verification transactions.
func ContentHash(t ObsType, title, content, rationale, structured string) string {
	return hashContent(t, title, content, rationale, structured)
}

// hashContent produces a stable SHA-256 hex digest over the identity-
// defining fields of an observation. Normalised (whitespace trimmed) so
// trivial formatting differences still dedup.
func hashContent(t ObsType, parts ...string) string {
	h := sha256.New()
	h.Write([]byte(t))
	h.Write([]byte{0})
	for _, p := range parts {
		h.Write([]byte(strings.TrimSpace(p)))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Get returns the full observation (also bumps access count via the store).
func (s *Service) Get(ctx context.Context, id string) (*Observation, error) {
	if !access.Bound(ctx) && !access.HasFixedScope(ctx) {
		return s.store.Get(ctx, id)
	}
	reader, ok := s.store.(UntrackedGetter)
	if !ok {
		return nil, fmt.Errorf("memory: scoped ID lookup requires untracked store support")
	}
	o, err := reader.GetUntracked(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := access.EnforceStored(ctx, o.AgentID, o.Project, access.Recall); err != nil {
		if access.HasFixedScope(ctx) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("memory: read scope denied: %w", err)
	}
	if err := s.store.BumpAccess(ctx, o.ID); err != nil {
		return nil, fmt.Errorf("memory: record authorized read: %w", err)
	}
	return o, nil
}

// Delete removes an observation outright. Prefer Supersede for anything that
// was ever true; delete is for saves that were mistakes.
func (s *Service) Delete(ctx context.Context, id string) error {
	if err := s.authorizeIDs(ctx, access.Write, id); err != nil {
		return err
	}
	return s.store.Delete(ctx, id)
}

// Supersede records that newID replaces oldID: links them and invalidates
// the old observation as of now. This is the right call for "we used to do
// X, now we do Y" — preserves provenance, hides the stale fact from default
// searches.
func (s *Service) Supersede(ctx context.Context, newID, oldID string) error {
	if err := s.authorizeIDs(ctx, access.Write, newID, oldID); err != nil {
		return err
	}
	store, ok := s.store.(EvolutionStore)
	if !ok {
		return fmt.Errorf("memory: store does not support atomic supersession")
	}
	return store.SupersedeAtomic(ctx, newID, oldID, s.clock().UTC())
}

// Invalidate marks an observation as no longer true as of now.
func (s *Service) Invalidate(ctx context.Context, id string) error {
	if err := s.authorizeIDs(ctx, access.Write, id); err != nil {
		return err
	}
	return s.store.Invalidate(ctx, id, s.clock().UTC())
}

func (s *Service) authorizeIDs(ctx context.Context, capability access.Capability, ids ...string) error {
	subject, personal := access.PersonalScopeFromContext(ctx)
	if !personal && !access.Bound(ctx) && !access.HasFixedScope(ctx) {
		return nil
	}
	if personal {
		taskSubject, taskOK := access.TrustedNoProjectSubject(ctx)
		trustedSub, trustedOK := access.TrustedSubjectFromContext(ctx)
		if !taskOK || !trustedOK || taskSubject != subject || trustedSub != subject {
			return fmt.Errorf("memory: personal ID operation requires explicit trusted no-project task state: %w", access.ErrDenied)
		}
		scoped, ok := s.store.(ScopedObservationGetter)
		if !ok {
			return fmt.Errorf("memory: personal ID operation requires scoped store support")
		}
		for _, id := range ids {
			o, err := scoped.GetScopedUntracked(ctx, id, ScopePersonal, subject, "")
			if err != nil {
				return err
			}
			if o.Scope != ScopePersonal || o.AgentID != subject || o.Project != "" {
				if access.HasFixedScope(ctx) {
					return ErrNotFound
				}
				return fmt.Errorf("memory: personal ID operation denied: %w", access.ErrDenied)
			}
		}
		return nil
	}
	reader, ok := s.store.(UntrackedGetter)
	if !ok {
		return fmt.Errorf("memory: scoped ID operation requires untracked store support")
	}
	for _, id := range ids {
		o, err := reader.GetUntracked(ctx, id)
		if err != nil {
			return err
		}
		if err := access.EnforceStored(ctx, o.AgentID, o.Project, capability); err != nil {
			if access.HasFixedScope(ctx) {
				return ErrNotFound
			}
			return fmt.Errorf("memory: scoped ID operation denied: %w", err)
		}
	}
	return nil
}

// PromoteInput carries the arguments for moving an observation between
// trust tiers. WhyBetter is the Popper-style justification: one sentence
// stating what concrete signal justifies the tier change. Short, terse
// demands enforce that the caller actually thought about it — the same
// guard the rumination resolve flow uses.
type PromoteInput struct {
	ID        string
	ToTier    TrustTier
	WhyBetter string
}

// minPromoteReasonLen matches mnemos_ruminate_resolve's threshold so the
// UX is consistent: 16 chars is enough to force "revised because we saw
// X" rather than rubber-stamp "ok", cheap enough to not obstruct real use.
const minPromoteReasonLen = 16

// Promote moves an observation between trust tiers. Typical path is
// TrustRaw → TrustCurated when tool-output content has been validated by
// the user or a rumination/dream pass. TrustRaw → TrustSkill is allowed
// (consolidation directly skips the curated step when a skill is the
// right shape). Returns ErrNotFound if the observation doesn't exist.
// Pin sets or unsets the pinned core-memory status of an observation.
// Pinning clears any existing expiry; unpinning leaves expiry unset.
func (s *Service) Pin(ctx context.Context, id string, pinned bool) (*Observation, error) {
	if strings.TrimSpace(id) == "" {
		return nil, fmt.Errorf("pin: observation id is required")
	}
	if err := s.authorizeIDs(ctx, access.Write, id); err != nil {
		return nil, err
	}
	if err := s.store.SetPinned(ctx, id, pinned); err != nil {
		return nil, err
	}
	if subject, personal := access.PersonalScopeFromContext(ctx); personal {
		scoped, ok := s.store.(ScopedObservationGetter)
		if !ok {
			return nil, fmt.Errorf("memory: personal pin requires scoped store support")
		}
		return scoped.GetScopedUntracked(ctx, id, ScopePersonal, subject, "")
	}
	return s.store.Get(ctx, id)
}

func (s *Service) Promote(ctx context.Context, in PromoteInput) error {
	if in.ID == "" {
		return fmt.Errorf("promote: id is required")
	}
	if err := s.authorizeIDs(ctx, access.Write, in.ID); err != nil {
		return err
	}
	if !in.ToTier.Valid() {
		return fmt.Errorf("promote: invalid to_tier %q", in.ToTier)
	}
	if strings.TrimSpace(in.WhyBetter) == "" {
		return fmt.Errorf("promote: why_better is required")
	}
	if len(strings.TrimSpace(in.WhyBetter)) < minPromoteReasonLen {
		return fmt.Errorf("promote: why_better must be at least %d chars — state a concrete signal, not filler", minPromoteReasonLen)
	}
	return s.store.SetTrustTier(ctx, in.ID, in.ToTier)
}

// crossProjectPenalty is the policy-factor multiplier applied to a hit
// whose project differs from SearchInput.PreferProject. It is one of the
// factors of the composite score contract, so a cross-project hit must be
// materially relevant to clear any consumer's gate. The 2026-07-13
// injection log motivated it (83% of prompt_hook surfacings — 4982 of
// 6016 — were cross-project noise); the gate sweep (mnemos verify
// calibrate) re-derived 0.05 on the contract scale, stricter than the
// original BM25-calibrated 0.1 but in the same crush-the-noise regime.
// Re-tune by re-running the sweep against a live corpus.
const crossProjectPenalty = 0.05

// Search runs the recall sources (keyword and, when an embedder is
// configured, vector) unioned before ranking, and applies the composite
// score contract: Score = fused relevance x policy factors (importance,
// recency, access, project affinity), bounded to (0, ScoreCeiling]. See
// docs/ARCHITECTURE.md and the memory-retrieval spec for the contract.
func (s *Service) Search(ctx context.Context, in SearchInput) ([]SearchResult, error) {
	out, err := s.SearchOutcome(ctx, in)
	return out.Results, err
}

// SearchWithoutRerank is the single-call internal hook path: it runs the same
// recall, gating, graph/conflict, visibility and utility pipeline as Search,
// but skips the optional 2C lexical rerank for this call only. It does not
// mutate shared service state, change recall limits/query counts, or expose a
// new external transport parameter.
func (s *Service) SearchWithoutRerank(ctx context.Context, in SearchInput) ([]SearchResult, error) {
	out, err := s.searchOutcome(ctx, in, false)
	return out.Results, err
}

// SearchWithMode is Search plus the retrieval mode that actually ran for
// this query. It keeps the legacy three-value surface while SearchOutcome
// exposes the optional low-confidence abstention reason.
func (s *Service) SearchWithMode(ctx context.Context, in SearchInput) ([]SearchResult, RetrievalMode, error) {
	out, err := s.SearchOutcome(ctx, in)
	if err != nil {
		return nil, RetrievalFTS, err
	}
	return out.Results, out.Mode, nil
}

// SearchOutcome is SearchWithMode plus the optional low-confidence reason.
// The mode is derived from the real per-call outcome (did the query embed and
// did any candidate carry a vector signal), not from HybridEnabled(): a
// hybrid-capable store reports RetrievalFTS when the embedder fails open or
// no candidate carries a vector, so the signal never overstates what happened.
// The mode never changes what Score means.
//
// The score contract (docs/ARCHITECTURE.md, memory-retrieval spec):
// each recall source normalises to absolute relevance in [0,1]; relevance
// is the weighted mean over available signals (missing signals are
// renormalised away, never penalised); Score = relevance x policy, clamped
// to ScoreCeiling; hits with zero relevance are dropped, keeping the bound
// (0, ScoreCeiling] honest.
func (s *Service) SearchOutcome(ctx context.Context, in SearchInput) (SearchOutcome, error) {
	return s.searchOutcome(ctx, in, true)
}

func (s *Service) searchOutcome(ctx context.Context, in SearchInput, allowRerank bool) (SearchOutcome, error) {
	ctx = WithVerificationPolicy(ctx, s.verification)
	ctx = s.ReadContext(ctx)
	scope, err := ParseScope(string(in.Scope))
	if err != nil {
		return SearchOutcome{Mode: RetrievalFTS}, err
	}
	if scope == "" {
		var scopeErr error
		in.AgentID, in.Project, scopeErr = access.Scope(ctx, in.AgentID, in.Project, access.Recall)
		if scopeErr != nil {
			return SearchOutcome{Mode: RetrievalFTS}, fmt.Errorf("memory: recall scope denied: %w", scopeErr)
		}
	} else {
		var subject, project string
		var scopeErr error
		ctx, scope, subject, project, scopeErr = resolveScopeActor(ctx, scope, in.AgentID, in.Project, access.Recall)
		if scopeErr != nil {
			return SearchOutcome{Mode: RetrievalFTS}, fmt.Errorf("memory: recall scope denied: %w", scopeErr)
		}
		if scope == ScopePersonal {
			ctx = access.WithPersonalScope(ctx, subject)
		}
		in.AgentID, in.Project, in.Scope = subject, project, scope
	}
	topic, err := NormalizeTopic(in.TopicKey)
	if err != nil {
		return SearchOutcome{Mode: RetrievalFTS}, err
	}
	in.TopicKey = topic

	limit := in.Limit
	if limit <= 0 {
		limit = s.defaultLimit
	}
	// Pull a wider net than the caller asked for so ranking has room to
	// re-order. This is the cheap part; network/context cost is downstream.
	in.Limit = limit * 3
	now := s.clock().UTC()
	ctx = WithAuthTime(ctx, now)

	// Recall source 1: keyword (FTS5 BM25).
	raw, err := s.store.Search(ctx, in)
	if err != nil {
		return SearchOutcome{Mode: RetrievalFTS}, err
	}

	// Recall source 2: vector cosine over the whole scoped set, unioned in
	// before ranking. The old path only re-ranked keyword candidates, so a
	// memory sharing no keywords with the query could never surface at any
	// alpha. With no embedder configured (Noop: Dimension 0, HybridEnabled
	// false) this source is skipped entirely and relevance comes from the
	// keyword signal alone. Query embed failures fail open the same way.
	var qvec []float32
	if s.HybridEnabled() && s.hybrid.Alpha < 1 && in.Query != "" {
		candidate, embedErr := s.embedder.Embed(ctx, in.Query)
		if embedErr == nil && ValidEmbeddingVector(candidate, s.embedder.Dimension()) {
			qvec = candidate
		}
	}
	if err := ctx.Err(); err != nil {
		return SearchOutcome{Mode: RetrievalFTS}, err
	}
	alpha := s.hybrid.Alpha
	if len(qvec) == 0 {
		alpha = 1
	} // unavailable global vector source fails open to FTS, including alpha zero
	if len(qvec) > 0 {
		raw = s.unionVectorRecall(ctx, in, qvec, raw, limit*3)
	}
	if err := ctx.Err(); err != nil {
		return SearchOutcome{Mode: RetrievalFTS}, err
	}

	vectorSignal := false
	kept := raw[:0] // filter in place: no signal, no result
	for i := range raw {
		var nBM25 *float64
		if raw[i].BM25 > 0 {
			v := normBM25(raw[i].BM25, s.hybrid.BM25K)
			nBM25 = &v
		}
		var nCos *float64
		if s.compatibleEmbedding(raw[i].Observation, qvec) {
			v := normCos(cosine(raw[i].Observation.Embedding, qvec), s.hybrid.CosLow, s.hybrid.CosHigh)
			nCos = &v
		}
		rel := combineRelevance(nBM25, nCos, alpha)
		if rel <= 0 {
			continue
		}
		if nCos != nil && alpha < 1 {
			vectorSignal = true
		}
		policy := s.ranker.PolicyFactor(raw[i].Observation, now)
		if in.PreferProject != "" && raw[i].Observation.Project != "" &&
			raw[i].Observation.Project != in.PreferProject {
			policy *= crossProjectPenalty
		}
		raw[i].Relevance = rel
		raw[i].PolicyFactor = policy
		raw[i].GraphFactor = 1.0
		raw[i].ContradictionFactor = 1.0
		raw[i].Score = min(ScoreCeiling, rel*policy)
		kept = append(kept, raw[i])
	}

	mode := RetrievalFTS
	if vectorSignal {
		mode = RetrievalHybrid
	}
	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Score > kept[j].Score })

	// Low-confidence abstention (default disabled: threshold 0). Apply the
	// gate to primary hits before graph expansion so below-threshold hits can
	// never act as seeds and leak low-score neighbours.
	if s.lowConfidenceThreshold > 0 {
		filtered := kept[:0]
		for i := range kept {
			if kept[i].Score >= s.lowConfidenceThreshold {
				filtered = append(filtered, kept[i])
			}
		}
		if len(filtered) == 0 {
			reason := "no_results"
			if len(kept) > 0 {
				reason = "below_threshold"
			}
			return SearchOutcome{Results: []SearchResult{}, Mode: mode, LowConfidence: true, LowConfidenceReason: reason}, nil
		}
		kept = filtered
	}
	shareRead := access.SharedProjectReadFromContext(ctx) && in.Project != "" && in.AgentID != "" && !in.IncludeRaw && !in.IncludeStale && in.AsOf.IsZero()
	requireVerification := s.verification.RequireForNewSharing

	// --- 1-Hop Graph Expansion --------------------------------------
	// Inspect initial top hits (up to top 3 with Score > 0.45) for live
	// refines/derived_from neighbours.
	var topIDs []string
	parentMap := map[string]SearchResult{}
	seenIDs := map[string]bool{}
	for i := range kept {
		seenIDs[kept[i].Observation.ID] = true
	}
	for i := 0; i < len(kept) && i < 3; i++ {
		if kept[i].Score > 0.45 {
			id := kept[i].Observation.ID
			topIDs = append(topIDs, id)
			parentMap[id] = kept[i]
		}
	}
	if len(topIDs) > 0 {
		var neighbours []Neighbour
		var nbErr error
		if graphStore, ok := s.store.(GraphSearchReader); ok {
			neighbours, nbErr = graphStore.ListNeighborsForSearch(ctx, topIDs, in, 2)
		} else {
			neighbours, nbErr = s.store.ListNeighborsFor(ctx, topIDs, 2)
		}
		if nbErr == nil {
			for _, n := range neighbours {
				if seenIDs[n.Observation.ID] {
					continue
				}
				if !expansionVisible(in, n.Observation, shareRead, requireVerification) {
					continue
				}
				seenIDs[n.Observation.ID] = true
				parent := parentMap[n.ParentID]
				nHit := SearchResult{
					Observation:         n.Observation,
					Relevance:           parent.Relevance,
					PolicyFactor:        parent.PolicyFactor,
					GraphFactor:         0.70,
					ContradictionFactor: 1.0,
					ExpandedFrom:        parent.Observation.ID,
					BM25:                0,
					Snippet:             snippetFrom(n.Observation.Content),
				}
				nHit.Score = min(ScoreCeiling, nHit.Relevance*nHit.PolicyFactor*nHit.GraphFactor*nHit.ContradictionFactor)
				kept = append(kept, nHit)
			}
		}
	}

	// --- Contradiction Scoring & Annotation -------------------------
	// Check candidate hits against active contradicts edges.
	if len(kept) > 0 {
		candidateIDs := make([]string, len(kept))
		for i := range kept {
			candidateIDs[i] = kept[i].Observation.ID
		}
		var contradictors []Contradictor
		var contraErr error
		if graphStore, ok := s.store.(GraphSearchReader); ok {
			contradictors, contraErr = graphStore.ListContradictorsForSearch(ctx, candidateIDs, in)
		} else {
			contradictors, contraErr = s.store.ListContradictors(ctx, candidateIDs)
		}
		if contraErr == nil && len(contradictors) > 0 {
			byCand := map[string][]Contradictor{}
			for _, c := range contradictors {
				byCand[c.CandidateID] = append(byCand[c.CandidateID], c)
			}
			for i := range kept {
				refs, ok := byCand[kept[i].Observation.ID]
				if !ok || len(refs) == 0 {
					continue
				}
				hasCuratedOrSkill := false
				refIDs := make([]string, 0, len(refs))
				var warnParts []string
				for _, r := range refs {
					if (access.HasFixedScope(ctx) || in.Scope != "") && !visibleContradiction(in, r.Observation, shareRead, requireVerification) {
						continue
					}
					refIDs = append(refIDs, r.Observation.ID)
					if r.Observation.TrustTier == TrustCurated || r.Observation.TrustTier == TrustSkill {
						hasCuratedOrSkill = true
						warnParts = append(warnParts, fmt.Sprintf("%s: %s", r.Observation.ID, r.Observation.Title))
					} else {
						warnParts = append(warnParts, fmt.Sprintf("%s (unverified source): %s", r.Observation.ID, r.Observation.Title))
					}
				}
				if len(refIDs) == 0 {
					continue
				}
				factor := 0.75
				if hasCuratedOrSkill {
					factor = 0.50
				}
				kept[i].ContradictionFactor = factor
				kept[i].ContradictedBy = refIDs
				warning := fmt.Sprintf("[WARNING: Contradicted by %s] ", strings.Join(warnParts, "; "))
				kept[i].Snippet = warning + kept[i].Snippet
				kept[i].Score = min(ScoreCeiling, kept[i].Relevance*kept[i].PolicyFactor*kept[i].GraphFactor*kept[i].ContradictionFactor)
			}
		}
	}

	sort.SliceStable(kept, func(i, j int) bool { return kept[i].Score > kept[j].Score })

	// Re-apply the confidence gate AFTER graph expansion and contradiction
	// scoring: a high-scoring seed must not leak a low-scoring graph neighbour,
	// and a primary hit downgraded below the threshold by a contradiction must
	// also abstain instead of escaping through the seed-only prefilter.
	if s.lowConfidenceThreshold > 0 {
		filtered := kept[:0]
		for i := range kept {
			if kept[i].Score >= s.lowConfidenceThreshold {
				filtered = append(filtered, kept[i])
			}
		}
		if len(filtered) == 0 {
			reason := "no_results"
			if len(kept) > 0 {
				reason = "below_threshold"
			}
			return SearchOutcome{Results: []SearchResult{}, Mode: mode, LowConfidence: true, LowConfidenceReason: reason}, nil
		}
		kept = filtered
	}

	// Re-verify visibility for explicit scopes immediately before pagination
	// and return; a concurrent revocation/verification change must not leak.
	if in.Scope != "" && len(kept) > 0 {
		ids := make([]string, len(kept))
		for i := range kept {
			ids[i] = kept[i].Observation.ID
		}
		visible, rerr := s.recheckVisible(ctx, ids, in.Scope, in.AgentID, in.Project, in.IncludeRaw, in.IncludeStale, in.AsOf, now)
		if rerr != nil {
			return SearchOutcome{Mode: mode}, rerr
		}
		filtered := kept[:0]
		for i := range kept {
			if visible[kept[i].Observation.ID] {
				filtered = append(filtered, kept[i])
			}
		}
		kept = filtered
	}

	// Experimental utility nudge runs only after the final low-confidence
	// gate and before truncation; threshold decisions above used base scores.
	if s.utilityEnabled() {
		kept = s.applyUtility(ctx, in.AgentID, in.Project, kept)
	}
	// 2C lexical rerank: after the final visibility recheck and utility, before
	// truncation. It reorders only the first min(10,len(kept)) entries in place,
	// preserving every score/factor/ID set and never adding store reads. The
	// hook-only SearchWithoutRerank path passes allowRerank=false for this call.
	if allowRerank && s.rerankEnabledFlag {
		rerankKeptInPlace(in.Query, kept)
	}
	if len(kept) > limit {
		kept = kept[:limit]
	}
	return SearchOutcome{Results: kept, Mode: mode}, nil
}

// unionVectorRecall runs the vector recall source: cosine over every
// embedded row in scope, appending the top cap hits that keyword recall
// did not already surface. The two sources union before ranking, so a
// memory sharing no keywords with the query is retrievable at all. Store
// errors fail open: the keyword candidates pass through unchanged.
func (s *Service) unionVectorRecall(ctx context.Context, in SearchInput, qvec []float32, cands []SearchResult, cap int) []SearchResult {
	rows, err := s.store.ListEmbeddings(ctx, in)
	if err != nil || len(rows) == 0 {
		return cands
	}
	seen := make(map[string]bool, len(cands))
	for _, c := range cands {
		seen[c.Observation.ID] = true
	}
	type scored struct {
		o   Observation
		cos float64
	}
	recall := make([]scored, 0, len(rows))
	for _, o := range rows {
		if seen[o.ID] || !s.compatibleEmbedding(o, qvec) {
			continue
		}
		recall = append(recall, scored{o: o, cos: cosine(o.Embedding, qvec)})
	}
	sort.SliceStable(recall, func(i, j int) bool { return recall[i].cos > recall[j].cos })
	if len(recall) > cap {
		recall = recall[:cap]
	}
	for _, r := range recall {
		cands = append(cands, SearchResult{
			Observation: r.o,
			Snippet:     snippetFrom(r.o.Content),
		})
	}
	return cands
}

// compatibleEmbedding is shared by independent recall and primary-hit fusion.
// Missing model metadata cannot establish a compatible embedding space.
func (s *Service) compatibleEmbedding(o Observation, query []float32) bool {
	return s.embedder != nil && s.embedder.Model() != "" && o.EmbeddingModel == s.embedder.Model() &&
		ValidEmbeddingVector(query, s.embedder.Dimension()) && ValidEmbeddingVector(o.Embedding, len(query))
}

// observationVisibleAt mirrors the storage query-layer validity window used by
// search and graph expansion, including future valid_from and valid_until.
func observationVisibleAt(o Observation, at time.Time) bool {
	if !o.ValidFrom.IsZero() && o.ValidFrom.After(at) {
		return false
	}
	if o.InvalidatedAt != nil && !o.InvalidatedAt.After(at) {
		return false
	}
	if o.ValidUntil != nil && !o.ValidUntil.After(at) {
		return false
	}
	if o.ExpiresAt != nil && !o.ExpiresAt.After(at) {
		return false
	}
	return true
}

// expansionVisible mirrors the search's own visibility contract for a
// graph-expanded neighbour. A link must never become a back door past the
// query's scoping filters or the raw-tier quarantine: prewarm searches
// constrain type and project, and surfacing quarantined raw content through
// a link would breach the trust boundary the search filter enforces.
func expansionVisible(in SearchInput, o Observation, shareRead bool, requireVerification bool) bool {
	if !in.IncludeStale {
		at := in.AsOf
		if at.IsZero() {
			at = time.Now().UTC()
		}
		if !observationVisibleAt(o, at) {
			return false
		}
	}
	if in.TopicKey != "" && o.TopicKey != in.TopicKey {
		return false
	}
	if o.TrustTier == TrustRaw && !in.IncludeRaw {
		return false
	}
	if in.Type != "" && string(o.Type) != string(in.Type) {
		return false
	}
	if in.Scope != ScopeGlobal && in.Scope != ScopeCombined {
		if in.Project != "" && o.Project != in.Project {
			return false
		}
		if in.AgentID != "" && o.AgentID != in.AgentID {
			if in.Scope == ScopePersonal || !shareRead || !shareableForVerification(o, requireVerification) {
				return false
			}
		}
	}
	if in.MinImportance > 0 && o.Importance < in.MinImportance {
		return false
	}
	for _, t := range in.Tags {
		found := false
		for _, ot := range o.Tags {
			if ot == t {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// visibleContradiction keeps fixed-scope annotation from surfacing another
// Bot's private or non-shareable records through a contradiction edge.
func visibleContradiction(in SearchInput, o Observation, shareRead bool, requireVerification bool) bool {
	if !in.IncludeStale {
		at := in.AsOf
		if at.IsZero() {
			at = time.Now().UTC()
		}
		if !observationVisibleAt(o, at) {
			return false
		}
	}
	if in.Scope == ScopePersonal {
		return o.AgentID == in.AgentID && o.Project == ""
	}
	if in.Scope == ScopeGlobal || in.Scope == ScopeCombined {
		// Cross-author contradiction annotations require the target row itself
		// to be independently approved; this annotator has no grant context, so
		// it only keeps the caller's own rows to avoid leaking other records.
		if o.AgentID != in.AgentID {
			return false
		}
		if in.Scope == ScopeCombined && in.Project != "" && o.Project != "" && o.Project != in.Project {
			return false
		}
		return true
	}
	if o.AgentID == in.AgentID && o.Project == in.Project {
		return true
	}
	return shareRead && o.Project == in.Project && shareableForVerification(o, requireVerification)
}

// snippetFrom renders a one-line preview for vector-recall hits, which —
// unlike keyword hits — have no FTS5 snippet to show.
func snippetFrom(content string) string {
	s := strings.Join(strings.Fields(content), " ")
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// Context returns a pre-budgeted block of memory ready for injection into
// agent context. The block never exceeds MaxTokens (estimated at ~4 chars
// per token), and items are included in descending rank until the budget is
// spent.
func (s *Service) Context(ctx context.Context, in ContextInput) (*ContextBlock, error) {
	ctx = WithVerificationPolicy(ctx, s.verification)
	ctx = s.ReadContext(ctx)
	scope, err := ParseScope(string(in.Scope))
	if err != nil {
		return nil, err
	}
	if scope == "" {
		in.AgentID, in.Project, err = access.Scope(ctx, in.AgentID, in.Project, access.Recall)
		if err != nil {
			return nil, fmt.Errorf("memory: recall scope denied: %w", err)
		}
		in.AgentID, in.Project, err = access.Scope(ctx, in.AgentID, in.Project, access.Inject)
		if err != nil {
			return nil, fmt.Errorf("memory: injection scope denied: %w", err)
		}
	} else {
		var subject, project string
		ctx, scope, subject, project, err = resolveScopeActor(ctx, scope, in.AgentID, in.Project, access.Recall)
		if err != nil {
			return nil, fmt.Errorf("memory: recall scope denied: %w", err)
		}
		if !access.CapabilityAllowed(ctx, access.Inject) {
			return nil, fmt.Errorf("memory: injection scope denied: %w", access.ErrDenied)
		}
		if scope == ScopePersonal {
			ctx = access.WithPersonalScope(ctx, subject)
		}
		in.AgentID, in.Project, in.Scope = subject, project, scope
	}
	maxTokens := in.MaxTokens
	if maxTokens <= 0 {
		maxTokens = s.maxContextTokens
	}

	results, err := s.Search(ctx, SearchInput{
		Query:   in.Query,
		AgentID: in.AgentID,
		Project: in.Project,
		Scope:   in.Scope,
		Limit:   s.defaultLimit,
	})
	if err != nil {
		return nil, err
	}

	if in.Scope != "" && len(results) > 0 {
		ids := make([]string, len(results))
		for i := range results {
			ids[i] = results[i].Observation.ID
		}
		visible, rerr := s.recheckVisible(ctx, ids, in.Scope, in.AgentID, in.Project, false, false, time.Time{}, s.clock().UTC())
		if rerr != nil {
			return nil, rerr
		}
		filtered := results[:0]
		for i := range results {
			if visible[results[i].Observation.ID] {
				filtered = append(filtered, results[i])
			}
		}
		results = filtered
	}
	block := &ContextBlock{}
	seen := map[string]bool{}
	scanner := safety.NewScanner()
	var complete []string
	for _, r := range results {
		complete = append(complete, formatContextEntry(r.Observation))
	}
	report := scanner.Scan(strings.Join(complete, "\n\n"))
	// Removing controls can join previously separated instruction tokens.
	sanitisedReport := scanner.Scan(report.Sanitised)
	report.Findings = append(report.Findings, sanitisedReport.Findings...)
	if sanitisedReport.MaxRisk > report.MaxRisk {
		report.MaxRisk = sanitisedReport.MaxRisk
	}
	for _, r := range results {
		o := r.Observation
		if seen[o.ID] {
			continue
		}
		warning := ""
		if len(r.ContradictedBy) > 0 {
			warning = "[contradicted by " + strings.Join(r.ContradictedBy, ", ") + "] "
		}
		identity := fmt.Sprintf("## [%s id: %s]", o.Type, o.ID)
		forms := []string{formatContextEntry(o), identity + " " + strings.Join(strings.Fields(o.Title), " "), identity}
		for i, form := range forms {
			form = scanner.Scan(warning + form).Sanitised
			joined := scanner.Scan(block.Text + "\n\n" + form)
			joined.Findings = append(joined.Findings, report.Findings...)
			if report.MaxRisk > joined.MaxRisk {
				joined.MaxRisk = report.MaxRisk
			}
			if joined.MaxRisk >= safety.RiskHigh {
				form = safety.WrapFlagged(form, joined)
			}
			forms[i] = form
		}
		prefix := block.Text
		if prefix != "" {
			prefix += "\n\n"
		}
		entry := contextfmt.Choose(prefix, maxTokens, forms...)
		if entry == "" {
			continue
		}
		block.Text = prefix + entry
		block.Observations = append(block.Observations, o)
		seen[o.ID] = true
	}
	block.TokenEstimate = contextfmt.Estimate(block.Text)

	// Fire-and-forget: the surfacing log is measurement, and measurement
	// must never break the surface being measured.
	if s.injections != nil && len(block.Observations) > 0 {
		refs := make([]injection.Ref, 0, len(block.Observations))
		for _, o := range block.Observations {
			refs = append(refs, injection.Ref{Kind: injection.KindObservation, ID: o.ID})
		}
		_ = s.injections.Log(ctx, injection.ChannelContext, in.AgentID, in.Project, "", refs)
	}
	return block, nil
}

// RecordSurfaced bumps access_count for memories that actually reached the
// agent's context. Best-effort and idempotent-ish by design: a failure on
// one ID does not stop the rest, and the error is advisory.
//
// Until this existed, access_count only moved on an explicit Get, which no
// hook path calls — 9543 injections across 603 sessions left all 59 stored
// memories on access_count = 0. That made Ranker.Score's access term
// 1 + AccessBoost*ln(1+0), a constant 1.0, so a signal the ranker was
// designed around had never once fired.
//
// Callers must pass only memories that survived suppression, never every
// candidate considered. Suppression caps a memory at one surfacing per
// project per injection.SuppressWindow, which is what keeps this from
// becoming a rich-get-richer loop where a memory ranks high because it was
// injected often and gets injected often because it ranks high.
func (s *Service) RecordSurfaced(ctx context.Context, ids []string) error {
	if err := access.Enforce(ctx, "", "", access.Inject); err != nil {
		return fmt.Errorf("memory: injection scope denied: %w", err)
	}
	if err := s.authorizeIDs(ctx, access.Inject, ids...); err != nil {
		return err
	}
	var firstErr error
	for _, id := range ids {
		if id == "" {
			continue
		}
		if err := s.store.BumpAccess(ctx, id); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("record surfaced %s: %w", id, err)
		}
	}
	return firstErr
}

// Stats proxies to the store and tags live/total counts.
// GlobalReadEnabled reports whether this service currently exposes approved
// global publication grants to reads. Disabling global publication or clearing
// its independent approvers removes existing grants from every entrypoint while
// leaving stored history untouched; combined reads keep personal+project.
func (s *Service) GlobalReadEnabled() bool {
	if s == nil {
		return false
	}
	if _, ok := s.store.(GlobalPublicationStore); !ok {
		return false
	}
	return s.publication.Enabled && s.publication.HasApprovers()
}

// ReadContext attaches this service's current global-grant projection state to
// ctx. Transports call it before helper readers (prewarm, cues, title index) so
// their SQL predicates and pre-return rechecks observe the same policy.
func (s *Service) ReadContext(ctx context.Context) context.Context {
	return WithGlobalReadEnabled(ctx, s.GlobalReadEnabled())
}

// RecordWriteResponse is retained for source compatibility with older callers;
// it now records only serialization outcome and never claims send or host
// success.
func (s *Service) RecordWriteResponse(ok bool) {
	s.RecordWriteSerialization(ok)
}

// RecordWriteSerialization records JSON/tool result assembly outcome, separate
// from transport send and host confirmation.
func (s *Service) RecordWriteSerialization(ok bool) {
	if s.writeStats != nil {
		s.writeStats.serialization(ok)
	}
}

// RecordWriteSend records the transport send outcome (ok/failed/unknown).
// Unknown or unrecognized values count as unknown, never success.
func (s *Service) RecordWriteSend(outcome string) {
	if s.writeStats != nil {
		s.writeStats.send(outcome)
	}
}

// RecordWriteHostConfirmation records a trusted host confirmation or unknown.
// Current transports have no trusted receipt path, so callers record false.
func (s *Service) RecordWriteHostConfirmation(confirmed bool) {
	if s.writeStats != nil {
		s.writeStats.hostConfirmation(confirmed)
	}
}

// RecordWriteRejected records a write request rejected before reaching the
// transactional Save path (for example fixed identity/session validation).
func (s *Service) RecordWriteRejected(d time.Duration, err error) {
	if s.writeStats != nil {
		s.writeStats.reject(d, err)
	}
}

// RecordPublicationRejected counts a publication application rejected before
// reaching Service.ApplyGlobalPublication (for example an inapplicable MCP
// argument or permission preflight).
func (s *Service) RecordPublicationRejected() {
	if s.writeStats != nil {
		s.writeStats.publicationRejected()
	}
}

// WriteStats returns a copy of the sanitized server-side write reliability
// counters for this service instance.
func (s *Service) WriteStats() WriteStats {
	if s.writeStats == nil {
		return WriteStats{LatencyBuckets: map[string]int64{}}
	}
	return s.writeStats.snapshot()
}

func (s *Service) Stats(ctx context.Context) (Stats, error) {
	if access.Bound(ctx) {
		return Stats{}, fmt.Errorf("memory: unscoped statistics unavailable in session scope: %w", access.ErrDenied)
	}
	st, err := s.store.Stats(ctx)
	if err != nil {
		return Stats{}, err
	}
	st.WriteStats = s.WriteStats()
	return st, nil
}

// Prune removes expired observations.
func (s *Service) Prune(ctx context.Context) (int64, error) {
	return s.store.Prune(ctx, s.clock().UTC())
}

// Link records an arbitrary edge between two observations.
func (s *Service) Link(ctx context.Context, sourceID, targetID string, linkType LinkType) error {
	if err := s.authorizeIDs(ctx, access.Write, sourceID, targetID); err != nil {
		return err
	}
	if !linkType.Valid() {
		return fmt.Errorf("invalid link type %q", linkType)
	}
	if linkType == LinkSupersedes {
		return s.Supersede(ctx, sourceID, targetID)
	}
	return s.store.Link(ctx, sourceID, targetID, linkType)
}

func formatContextEntry(o Observation) string {
	tags := ""
	if len(o.Tags) > 0 {
		tags = " [" + strings.Join(o.Tags, ",") + "]"
	}
	return fmt.Sprintf("## %s (%s)%s\n%s", o.Title, o.Type, tags, o.Content)
}

// estimateTokens is a conservative ~4 chars/token heuristic. Not exact, but
// good enough for budget-sized decisions; the MCP layer can swap in a real
// tokenizer later without touching callers.
func estimateTokens(s string) int {
	return contextfmt.Estimate(s)
}

func defaultString(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
