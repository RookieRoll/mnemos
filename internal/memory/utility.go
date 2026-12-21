package memory

import (
	"context"
	"math"
	"sort"
)

// Utility tuning bounds for the experimental multiplier. The feature is off by
// default; when enabled it can only nudge same-relevance hits by at most five
// percent after the low-confidence gate has already accepted them.
const (
	UtilityMinMultiplier = 0.95
	UtilityMaxMultiplier = 1.05
	// UtilityMinExposure is the surfacing count below which feedback is too
	// sparse to say anything, so the multiplier stays neutral at 1.0.
	UtilityMinExposure = 3
	utilityMaxDelta    = 0.05
)

// UtilityEvidence is the small aggregate derived from existing delivery,
// injection, detail-read, and version-link data. It is intentionally not a new
// persisted table: callers read it from the existing logs on demand.
type UtilityEvidence struct {
	// Exposures counts injections of this observation into context.
	Exposures int
	// Selections counts delivery decisions whose selected_ids include it.
	Selections int
	// DetailReads counts detail reads beyond the surfacing log, following
	// verify/calibrate.go's compatibility usage proxy (access_count - surfaced).
	DetailReads int
	// Superseded marks a normal version replacement. Replacement is neutral,
	// never negative feedback.
	Superseded bool
}

// UtilityReader is implemented by stores that can aggregate existing delivery
// evidence for a bounded candidate set without writing any counters.
type UtilityReader interface {
	UtilityEvidence(ctx context.Context, ids []string) (map[string]UtilityEvidence, error)
}

// ClampUtilityMultiplier bounds any utility adjustment to [0.95, 1.05]. NaN and
// zero-ish/invalid values fail closed to neutral 1.0.
func ClampUtilityMultiplier(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 1.0
	}
	if v < UtilityMinMultiplier {
		return UtilityMinMultiplier
	}
	if v > UtilityMaxMultiplier {
		return UtilityMaxMultiplier
	}
	return v
}

// UtilityMultiplier turns aggregated evidence into the bounded experimental
// ranking multiplier.
//
// Rules kept deliberately conservative:
//   - low exposure stays neutral, even if a rare selection was observed;
//   - normal version replacement stays neutral;
//   - explicit delivery selections are the only positive signal;
//   - detail reads (get_many / compatibility usage proxy) keep a record neutral
//     instead of penalising it, but do not add a second bonus because the
//     existing PolicyFactor already turns access_count into AccessBoost;
//   - repeated exposure without selection/detail use is only slightly
//     downweighted, approaching the lower bound rather than jumping to it.
func UtilityMultiplier(e UtilityEvidence) float64 {
	if e.Superseded || e.Exposures < UtilityMinExposure {
		return 1.0
	}
	if e.Selections > 0 {
		rate := float64(e.Selections) / float64(e.Exposures)
		if rate > 1 {
			rate = 1
		}
		return ClampUtilityMultiplier(1 + utilityMaxDelta*rate)
	}
	if e.DetailReads > 0 {
		return 1.0
	}
	unused := float64(e.Exposures-(UtilityMinExposure-1)) / float64(e.Exposures)
	if unused < 0 {
		unused = 0
	}
	if unused > 1 {
		unused = 1
	}
	return ClampUtilityMultiplier(1 - utilityMaxDelta*unused)
}

func (s *Service) utilityEnabled() bool { return s.utilityEnabledFlag }

// applyUtility multiplies already-gated results by a bounded utility factor,
// then re-sorts only the accepted hits. It runs after both low-confidence
// gates, so a below-threshold record can never be promoted across the floor;
// it also never writes access counters (including for shared reads).
func (s *Service) applyUtility(ctx context.Context, hits []SearchResult) []SearchResult {
	if !s.utilityEnabled() || len(hits) == 0 {
		return hits
	}
	reader, ok := s.store.(UtilityReader)
	if !ok {
		return hits
	}
	ids := make([]string, 0, len(hits))
	seen := make(map[string]bool, len(hits))
	for i := range hits {
		id := hits[i].Observation.ID
		if !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	evidence, err := reader.UtilityEvidence(ctx, ids)
	if err != nil {
		return hits // fail open to legacy ordering
	}
	changed := false
	for i := range hits {
		factor := UtilityMultiplier(evidence[hits[i].Observation.ID])
		hits[i].UtilityFactor = factor
		if factor == 1.0 {
			continue
		}
		hits[i].Score = min(ScoreCeiling, hits[i].Score*factor)
		changed = true
	}
	if changed {
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].Score > hits[j].Score })
	}
	return hits
}
