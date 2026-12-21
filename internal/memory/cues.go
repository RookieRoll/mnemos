package memory

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/polyxmedia/mnemos/internal/cue"
)

// CueCandidate is an observation and its attached action cues.
type CueCandidate struct {
	Observation Observation
	Cues        []string
}

// CueStore supplies live cue candidates. The interface belongs to this consumer.
type CueStore interface {
	ListLive(ctx context.Context, agentID, project string, now time.Time) ([]CueCandidate, error)
	AddMany(ctx context.Context, agentID, project string, bindings []CueBinding, now time.Time) error
	Remove(ctx context.Context, agentID, project, observationID, canonicalCue string) error
}

// CueBinding associates one observation ID with one canonical trigger.
type CueBinding struct {
	ObservationID string
	Cue           string
}

// CueService matches actions against scoped, live cue candidates.
type CueService struct {
	store CueStore
}

// CueConfig supplies the cue store.
type CueConfig struct {
	Store CueStore
}

// NewCueService creates a cue matcher.
func NewCueService(cfg CueConfig) *CueService { return &CueService{store: cfg.Store} }

// Add validates and attaches cues to one observation atomically.
func (s *CueService) Add(ctx context.Context, agentID, project, observationID string, raw []string) error {
	bindings := make([]CueBinding, 0, len(raw))
	for _, one := range raw {
		bindings = append(bindings, CueBinding{ObservationID: observationID, Cue: one})
	}
	return s.AddMany(ctx, agentID, project, bindings)
}

// AddMany validates every binding before the store writes any of them.
func (s *CueService) AddMany(ctx context.Context, agentID, project string, bindings []CueBinding) error {
	if s.store == nil {
		return fmt.Errorf("cue: store is required")
	}
	if agentID == "" {
		agentID = "default"
	}
	canonical := make([]CueBinding, 0, len(bindings))
	for _, binding := range bindings {
		if binding.ObservationID == "" {
			return fmt.Errorf("cue: observation ID is required")
		}
		parsed, err := cue.Parse(binding.Cue)
		if err != nil {
			return fmt.Errorf("cue: invalid binding for %s: %w", binding.ObservationID, err)
		}
		canonical = append(canonical, CueBinding{ObservationID: binding.ObservationID, Cue: parsed.String()})
	}
	return s.store.AddMany(ctx, agentID, project, canonical, time.Now().UTC())
}

// Remove detaches one cue from an observation in the selected scope.
func (s *CueService) Remove(ctx context.Context, agentID, project, observationID, raw string) error {
	if s.store == nil {
		return fmt.Errorf("cue: store is required")
	}
	if agentID == "" {
		agentID = "default"
	}
	parsed, err := cue.Parse(raw)
	if err != nil {
		return fmt.Errorf("cue: invalid binding: %w", err)
	}
	return s.store.Remove(ctx, agentID, project, observationID, parsed.String())
}

// List returns live, curated cue candidates in the selected scope.
func (s *CueService) List(ctx context.Context, agentID, project string) ([]CueCandidate, error) {
	if s.store == nil {
		return nil, fmt.Errorf("cue: store is required")
	}
	if agentID == "" {
		agentID = "default"
	}
	now := time.Now().UTC()
	candidates, err := s.store.ListLive(ctx, agentID, project, now)
	if err != nil {
		return nil, err
	}
	scope, subject, scopedProject, hasScope := ReadScopeFromContext(ctx)
	if !hasScope || scope == "" || scope == ScopeProject {
		return candidates, nil
	}
	checker, ok := s.store.(ReadVisibilityRechecker)
	if !ok {
		return nil, fmt.Errorf("cue: visibility recheck unavailable")
	}
	out := candidates[:0]
	for _, c := range candidates {
		vis, err := checker.RecheckReadVisible(ctx, c.Observation.ID, scope, subject, scopedProject, false, false, now)
		if err != nil {
			return nil, fmt.Errorf("cue: recheck visibility: %w", err)
		}
		if vis {
			out = append(out, c)
		}
	}
	return out, nil
}

// CueMatchInput is the action and knowledge scope being checked before execution.
type CueMatchInput struct {
	AgentID string
	Project string
	Scope   Scope
	Command string
	Path    string
	// Paths lists additional project-relative paths to check in one lookup.
	Paths []string
	Now   time.Time
}

func matchAnyPath(c cue.Cue, paths []string) bool {
	for _, p := range paths {
		if c.MatchPath(p) {
			return true
		}
	}
	return false
}

// CueMatch is one observation with all cues that matched this action.
type CueMatch struct {
	Observation Observation
	Cues        []string
}

// Match returns deterministic, scoped matches without recording delivery.
func (s *CueService) Match(ctx context.Context, in CueMatchInput) ([]CueMatch, error) {
	if s.store == nil {
		return nil, fmt.Errorf("cue: store is required")
	}
	if in.AgentID == "" {
		in.AgentID = "default"
	}
	if in.Now.IsZero() {
		in.Now = time.Now().UTC()
	}
	if in.Scope != "" {
		ctx = WithReadScope(ctx, in.Scope, in.AgentID, in.Project)
	}
	candidates, err := s.store.ListLive(ctx, in.AgentID, in.Project, in.Now)
	if err != nil {
		return nil, fmt.Errorf("cue: list live candidates: %w", err)
	}
	var out []CueMatch
	for _, candidate := range candidates {
		o := candidate.Observation
		// Recheck after the store read: a source can invalidate a row while
		// its cue list is being assembled, and test stores may be broader.
		if in.Scope == ScopePersonal {
			if o.Scope != ScopePersonal || o.AgentID != in.AgentID {
				continue
			}
		} else if in.Scope != ScopeGlobal && in.Scope != ScopeCombined {
			if o.Scope == ScopePersonal || o.AgentID != in.AgentID || (o.Project != "" && o.Project != in.Project) {
				continue
			}
		}
		if !o.Live(in.Now) || o.ValidFrom.After(in.Now) || o.TrustTier == TrustRaw {
			continue
		}
		if in.Scope != "" {
			checker, ok := s.store.(ReadVisibilityRechecker)
			if !ok {
				return nil, fmt.Errorf("cue: visibility recheck unavailable")
			}
			vis, verr := checker.RecheckReadVisible(ctx, o.ID, in.Scope, in.AgentID, in.Project, false, false, in.Now)
			if verr != nil {
				return nil, fmt.Errorf("cue: recheck visibility: %w", verr)
			}
			if !vis {
				continue
			}
		}
		var matched []string
		for _, raw := range candidate.Cues {
			c, err := cue.Parse(raw)
			if err != nil {
				return nil, fmt.Errorf("cue: persisted cue %q on %s: %w", raw, o.ID, err)
			}
			if c.MatchCommand(in.Command) || c.MatchPath(in.Path) || matchAnyPath(c, in.Paths) {
				matched = append(matched, c.String())
			}
		}
		if len(matched) > 0 {
			sort.Strings(matched)
			out = append(out, CueMatch{Observation: o, Cues: matched})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i].Observation, out[j].Observation
		if a.Pinned != b.Pinned {
			return a.Pinned
		}
		if a.Importance != b.Importance {
			return a.Importance > b.Importance
		}
		return a.ID < b.ID
	})
	return out, nil
}
