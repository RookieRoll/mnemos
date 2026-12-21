package memory

// SpecVersion identifies the mcp-memory-spec revision this build targets.
// Provisional: the spec is a working draft (docs/spec/mcp-memory-spec-draft.md)
// and the tier names below are not yet ratified.
const SpecVersion = "mcp-memory-spec/draft-0"

// Conformance tier names (provisional; see docs/spec/mcp-memory-spec-draft.md §9).
const (
	tierCore       = "memory-core"
	tierProvenance = "provenance"
	tierEmbeddings = "embeddings"
	tierPortable   = "portable"
)

// ScopeCapabilities declares which optional scope domains the active serving
// transport has proven it can authenticate. Store support is checked
// separately; missing proof keeps the capability closed.
type ScopeCapabilities struct {
	// Personal proves a trusted transport can supply an explicit per-task
	// no-project state for direct personal scope.
	Personal bool
	// Combined proves a trusted transport can bind subject and project for
	// in-project retrieval of the caller's own personal rows.
	Combined          bool
	GlobalPublication bool
}

// Capabilities is an honest, behaviour-bound statement of which parts of the
// mcp-memory-spec this store actually satisfies right now. The Tiers list is
// DERIVED from the flags below, never hardcoded: a hybrid-capable build that
// has lost its embedder reports HybridRetrieval=false and drops the embeddings
// tier, so the document can never claim a capability the store cannot deliver
// at call time. That honesty is the whole point of advertising capabilities;
// it is precisely the property a hardcoded compliance string fails to keep.
type Capabilities struct {
	Spec           string   `json:"spec"`
	Implementation string   `json:"implementation"`
	Tiers          []string `json:"tiers"`

	// Schema-level guarantees. Unconditional for this implementation: the
	// bi-temporal columns, provenance substrate, trust tiers, typed links,
	// and content-hash dedup are fixed parts of the schema.
	Bitemporal         bool `json:"bitemporal"`
	Provenance         bool `json:"provenance"`
	TrustTiers         bool `json:"trust_tiers"`
	TypedLinks         bool `json:"typed_links"`
	DeterministicDedup bool `json:"deterministic_dedup"`

	// DeterministicDedupSemantics states, in words, what DeterministicDedup
	// actually enforces: the two layers, their bounds, and the fact that
	// neither is probabilistic or model-derived. A bare flag invites the
	// reader to imagine more matching than exists, so the flag ships with the
	// sentence that limits it.
	DeterministicDedupSemantics string `json:"deterministic_dedup_semantics"`

	// NearDupWindow is the effective near-duplicate merge window as a duration
	// string, or "disabled" when the operator set it to zero. It is the bound
	// the dedup sentence refers to, reported from live service state rather
	// than from a constant.
	NearDupWindow string `json:"near_dup_window"`

	// HybridRetrieval is runtime-bound: true only when an embedder is
	// configured and dimensioned, so it tracks what search can actually do.
	HybridRetrieval bool `json:"hybrid_retrieval"`

	// PortableExport reports fidelity-preserving export/import: a full-store
	// dump round-trips with identity, bi-temporal validity, and provenance
	// intact. This is portability, not live multi-store federation, which is
	// a separate future capability.
	PortableExport bool `json:"portable_export"`

	// PinnedMemory reports first-class core memory support: observations can
	// be pinned to bypass recency decay and earn Tier-0 prewarm delivery.
	// It is true in the default core profile: pinning is live there through
	// the pinned parameter of mnemos_save, so the flag must not be downgraded
	// to false just because the standalone pin tool is not registered.
	PinnedMemory bool `json:"pinned_memory"`

	// PinnedMemorySemantics states, in words, where pin state can actually be
	// changed. A bare true flag invites the reader to assume post-hoc pinning
	// is available on the default surface, so the flag ships with the profile
	// boundary it really has: pinning is live on core at save time, while the
	// standalone tool that flips pin state after the fact is maintenance-only.
	PinnedMemorySemantics string `json:"pinned_memory_semantics"`

	// GraphRetrieval reports 1-hop expansion along refines and derived_from
	// edges and contradiction-aware scoring during memory search.
	GraphRetrieval bool `json:"graph_retrieval"`

	// Scope support is reported from the live store capabilities and transport
	// proof. Clients must check these flags before sending the optional scope
	// field; missing support keeps legacy project behavior only.
	Scopes            []string `json:"scopes"`
	PersonalScope     bool     `json:"personal_scope"`
	GlobalPublication bool     `json:"global_publication"`
	ScopeSemantics    string   `json:"scope_semantics"`
}

// pinnedMemorySemantics is the sentence that limits PinnedMemory. Unlike the
// dedup window it is a constant, not live state, because the boundary comes
// from the fixed tool registry rather than from configuration: pinning itself
// is live in the default core profile through the pinned parameter of
// mnemos_save, while the standalone tool that changes pin state after the fact
// (mnemos_pin) is registered only by the maintenance profile. It ships for the
// same reason as the dedup sentence: a bare flag invites the reader to imagine
// capability the running profile does not have.
const pinnedMemorySemantics = "pinned: live in the default core profile through the pinned parameter of " +
	"mnemos_save (the observation is exempt from recency decay, its expiry is cleared, and it holds a " +
	"Tier-0 prewarm slot); post-hoc pin state changes are maintenance-only, because the standalone " +
	"mnemos_pin tool is registered only by the maintenance profile, so under core pin state can be set " +
	"only at save time"

// Capabilities returns the live capability document for this service. Read it
// fresh each call so HybridRetrieval reflects current embedder state.
func (s *Service) Capabilities() Capabilities {
	c := Capabilities{
		Spec:               SpecVersion,
		Implementation:     "mnemos",
		Bitemporal:         true,
		Provenance:         true,
		TrustTiers:         true,
		TypedLinks:         true,
		DeterministicDedup: true,
		HybridRetrieval:    s.HybridEnabled(),
		// Fidelity-preserving export/import ships (ROADMAP Bet 2 phase 4):
		// Service.Restore round-trips a full dump verbatim.
		PortableExport: true,
		PinnedMemory:   true,
		// The flag never travels alone: the sentence names the profile that can
		// change pin state after a save.
		PinnedMemorySemantics: pinnedMemorySemantics,
		GraphRetrieval:        true,
	}
	c.NearDupWindow, c.DeterministicDedupSemantics = s.dedupSemantics()
	c.Tiers = c.tiers()
	c.Scopes = []string{"project"}
	_, personalStore := s.store.(PersonalScopeStore)
	personalDirect := personalStore && s.scopeCaps.Personal
	if personalDirect {
		c.PersonalScope = true
		c.Scopes = append(c.Scopes, "personal")
	}
	if _, ok := s.store.(GlobalPublicationStore); ok && s.scopeCaps.GlobalPublication && s.publication.Enabled && s.publication.HasApprovers() {
		c.GlobalPublication = true
		c.Scopes = append(c.Scopes, "global")
	}
	// Combined is independent of global publication: in-project combined reads
	// the caller's own personal rows plus current project visibility, and adds
	// authorized global grants only while global publication is enabled with
	// independent approvers. Closing global or clearing approvers must not remove
	// personal+project combined retrieval.
	if personalStore && s.scopeCaps.Combined {
		c.Scopes = append(c.Scopes, "combined")
	}
	c.ScopeSemantics = "empty scope keeps legacy project behavior; project requires explicit project; personal requires a server-side trusted subject plus an explicit per-task no-project state from a trusted transport (missing fields, FixedAgentID, or request scope never infer it); global is publication-only through independent approvers and never a direct observation write or session; combined reads the caller's personal plus current project visibility, and includes explicitly authorized global grants only while global publication is enabled with independent approvers; unproven capabilities stay closed"
	return c
}

// dedupSemantics renders the dedup sentence and the effective window it refers
// to. Both come from live service state: a store with near-duplicate merging
// switched off (near_dup_window = 0s) must not advertise a window it does not
// enforce, and one with the default must not describe a rule the operator
// turned off. The sentence names both layers, their bounds, and the fact that
// neither is probabilistic or model-derived.
func (s *Service) dedupSemantics() (window, sentence string) {
	if s.nearDupWindow <= 0 {
		return "disabled",
			"exact: content-hash dedup per (agent_id, project) is unconditional; " +
				"near-duplicate: disabled, so no content is folded on normalization or on session and title; " +
				"neither layer is probabilistic or model-derived"
	}
	window = s.nearDupWindow.String()
	return window,
		"exact: content-hash dedup per (agent_id, project) is unconditional; " +
			"near-duplicate: merged into an existing observation only when content normalizes identically " +
			"(plain prose: Unicode-lowercased, whitespace collapsed, trailing sentence marks removed; " +
			"interior punctuation or symbols: whole body compared literally, outer whitespace trimmed) " +
			"or the save shares the survivor's session id, non-empty title and numeric tokens with no changed " +
			"syntax-bearing body, and only inside the " + window + " window, with the " +
			"merged-away content retained verbatim in a provenance record; " +
			"neither layer is probabilistic or model-derived"
}

// tiers derives the conformance tier list from the capability flags. Reading
// the flags rather than a constant is what keeps the advertised tier in step
// with what the store can actually do.
func (c Capabilities) tiers() []string {
	// memory-core (save/search/get/link/invalidate + bi-temporal + dedup) is
	// always satisfied by this implementation.
	t := []string{tierCore}
	if c.Provenance && c.TrustTiers {
		t = append(t, tierProvenance)
	}
	if c.HybridRetrieval {
		t = append(t, tierEmbeddings)
	}
	if c.PortableExport {
		t = append(t, tierPortable)
	}
	return t
}
