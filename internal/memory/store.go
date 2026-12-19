package memory

import (
	"context"
	"errors"
	"time"

	"github.com/polyxmedia/mnemos/internal/maintenance"
)

// ErrNotFound is returned when an observation lookup misses.
var ErrNotFound = errors.New("observation not found")

// The store surface is segregated so consumers depend only on the subset
// they actually use. The concrete SQLite implementation satisfies all
// interfaces simultaneously; callers accept the narrowest one they need.
//
// The idiom intentionally follows the Go stdlib io package: many small
// interfaces that compose into wider ones (Store is the io.ReadWriter
// analogue). Tests can mock a Reader alone without stubbing write paths
// that don't matter to the subject under test.

// Reader is the read-only observation surface.
type Reader interface {
	Get(ctx context.Context, id string) (*Observation, error)
	// Export returns every observation (all tiers and validity states) in one
	// drained query, without bumping access counts. The read side of the
	// fidelity export/import round-trip.
	Export(ctx context.Context) ([]Observation, error)
	Search(ctx context.Context, in SearchInput) ([]SearchResult, error)
	ListByProject(ctx context.Context, agentID, project string, obsType ObsType, limit int) ([]Observation, error)
	ListBySession(ctx context.Context, sessionID string) ([]Observation, error)
	ListByTitleSimilarity(ctx context.Context, agentID, title string, limit int) ([]Observation, error)
	FindByContentHash(ctx context.Context, agentID, project, hash string) (*Observation, error)
	ListLinks(ctx context.Context, linkType LinkType, agentID string, limit int) ([]LinkEdge, error)
	// ListNeighborsFor returns live graph neighbours of the given candidate
	// IDs along the expansion edge set (refines links and derived_from
	// references, both directions), capped per parent and deterministically
	// ordered. The 1-hop expansion source.
	ListNeighborsFor(ctx context.Context, ids []string, perParent int) ([]Neighbour, error)
	// ListContradictors returns live "contradicts" refutations of the given
	// candidate IDs (either edge direction) with the refuting observations
	// inline. The contradiction-scoring source.
	ListContradictors(ctx context.Context, ids []string) ([]Contradictor, error)
	// ListPinned returns live, unquarantined pinned observations for the
	// scope (project-scoped or global), ordered by importance desc, then
	// created_at asc. Used by the prewarm Tier-0 core memory pipeline.
	ListPinned(ctx context.Context, agentID, project string, limit int) ([]Observation, error)
	// ListByTrustTier returns live observations at the given tier, oldest
	// first. The stale-raw rumination monitor uses it to surface raw-tier
	// observations that have been sitting in quarantine too long.
	ListByTrustTier(ctx context.Context, agentID string, tier TrustTier, limit int) ([]Observation, error)
	Stats(ctx context.Context) (Stats, error)
}

// GraphSearchReader is an optional extension of Reader that lets Search push
// its scope, sharing visibility and validity filters into graph SQL queries
// before per-parent caps are applied.
type GraphSearchReader interface {
	ListNeighborsForSearch(ctx context.Context, ids []string, in SearchInput, perParent int) ([]Neighbour, error)
	ListContradictorsForSearch(ctx context.Context, ids []string, in SearchInput) ([]Contradictor, error)
}

// UntrackedGetter reads one ID without recording access; authorization checks
// use it before deciding whether a lookup is permitted to create a touch.
type UntrackedGetter interface {
	GetUntracked(ctx context.Context, id string) (*Observation, error)
}

// Writer is the mutating observation surface, excluding housekeeping.
type Writer interface {
	Insert(ctx context.Context, o *Observation) error
	// Restore inserts an observation verbatim (all fields, including
	// invalidated_at / access_count / provenance), skipping on an existing
	// ID. It is the fidelity-import counterpart to Insert. Returns true when
	// a row was written.
	Restore(ctx context.Context, o *Observation) (bool, error)
	Delete(ctx context.Context, id string) error
	Invalidate(ctx context.Context, id string, validUntil time.Time) error
	Link(ctx context.Context, sourceID, targetID string, linkType LinkType) error
	BumpAccess(ctx context.Context, id string) error
	// SetTrustTier moves an observation between tiers (raw → curated → skill,
	// or back to raw for a demotion). The promotion flow goes through the
	// memory.Service's Promote method which adds validation on top; this
	// is the primitive it sits on.
	SetTrustTier(ctx context.Context, id string, tier TrustTier) error
	// SetPinned sets or unsets the pinned core-memory status. Pinning clears
	// any existing expires_at; unpinning leaves expires_at unset.
	SetPinned(ctx context.Context, id string, pinned bool) error
}

// Maintenance is the housekeeping surface — time-based operations that
// run offline (consolidation, pruning).
type Maintenance interface {
	Prune(ctx context.Context, now time.Time) (int64, error)
	DecayImportance(ctx context.Context, staleDays int, amount int) (int64, error)
}

// FencedMaintenance is the dream pass's transactionally fenced housekeeping
// surface. Implementations validate the active owner, cycle, and DB-clock
// lease both before and after each mutation in the same transaction.
type FencedMaintenance interface {
	PruneFenced(ctx context.Context, fence maintenance.Fence, now time.Time) (int64, error)
	DecayImportanceFenced(ctx context.Context, fence maintenance.Fence, staleDays int, amount int) (int64, error)
}

// FencedJournalStore persists an explicit dream journal under its cycle ID.
// Implementations return an existing journal without changing access counts.
type FencedJournalStore interface {
	SaveDreamJournalFenced(ctx context.Context, fence maintenance.Fence, o *Observation) (*SaveResult, error)
}

// Exportable tracks external-system sync state (currently: Obsidian vault).
type Exportable interface {
	MarkExported(ctx context.Context, id string, at time.Time) error
}

// Vectorable is the embedding-specific surface used by the backfill and
// vector-recall paths.
type Vectorable interface {
	UpdateEmbedding(ctx context.Context, id, model string, vec []float32) error
	ListMissingEmbeddings(ctx context.Context, limit int) ([]Observation, error)
	// ListEmbeddings is the vector-recall scan: live rows in scope that
	// carry an embedding, deterministic order, unbounded by count because
	// cosine ranking needs the whole scoped set (see the store impl).
	ListEmbeddings(ctx context.Context, in SearchInput) ([]Observation, error)
}

// Store is the union satisfied by the SQLite implementation. Most
// consumers should depend on one of the narrower interfaces; Service
// takes the full union because it genuinely needs all five surfaces.
type Store interface {
	Reader
	Writer
	Maintenance
	Exportable
	Vectorable
}

// TouchStore persists file-touch events (file heat map).
type TouchStore interface {
	Record(ctx context.Context, in TouchInput) error
	Hot(ctx context.Context, agentID, project string, limit int) ([]HotFile, error)
	// SessionHot is Hot scoped to the touches recorded in one session.
	SessionHot(ctx context.Context, sessionID string, limit int) ([]HotFile, error)
}
