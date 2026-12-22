package main

import (
	"time"

	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/delivery"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/storage"
)

// memoryServiceConfig keeps all retrieval entry points on the same ranking
// contract. It only combines already-resolved dependencies; capability and
// continuity-only callers need not probe an embedding provider to use it.
func memoryVerificationConfig(cfg config.VerificationConfig) memory.VerificationConfig {
	reviewers := make(map[string][]string, len(cfg.Reviewers))
	for project, ids := range cfg.Reviewers {
		reviewers[project] = append([]string(nil), ids...)
	}
	return memory.VerificationConfig{
		Enabled: cfg.Enabled, RequireForNewSharing: cfg.RequireForNewSharing,
		Reviewers: reviewers,
	}
}

func memoryPublicationConfig(cfg config.GlobalPublicationConfig) memory.GlobalPublicationConfig {
	approvers := make(map[string][]string, len(cfg.Approvers))
	for project, ids := range cfg.Approvers {
		approvers[project] = append([]string(nil), ids...)
	}
	return memory.GlobalPublicationConfig{Enabled: cfg.Enabled, Approvers: approvers}
}

func memoryServiceConfig(search config.SearchConfig, store memory.Store, embedder memory.Embedder, recorder memory.InjectionRecorder) memory.Config {
	return memoryServiceConfigWithPolicies(search, config.VerificationConfig{}, config.GlobalPublicationConfig{}, memory.ScopeCapabilities{}, store, embedder, recorder)
}

func memoryServiceConfigWithVerification(search config.SearchConfig, verification config.VerificationConfig, store memory.Store, embedder memory.Embedder, recorder memory.InjectionRecorder) memory.Config {
	return memoryServiceConfigWithPolicies(search, verification, config.GlobalPublicationConfig{}, memory.ScopeCapabilities{}, store, embedder, recorder)
}

func memoryServiceConfigWithPolicies(search config.SearchConfig, verification config.VerificationConfig, publication config.GlobalPublicationConfig, scopeCaps memory.ScopeCapabilities, store memory.Store, embedder memory.Embedder, recorder memory.InjectionRecorder) memory.Config {
	rank := memory.DefaultRankParams()
	rank.DecayRate = search.DecayRate
	hybrid := memory.HybridParamsWithAlpha(search.HybridAlpha)
	// File loading validates this duration. A zero-valued SearchConfig used by
	// an embedded caller keeps the service default rather than disabling it.
	var nearDupWindow *time.Duration
	if search.NearDupWindow != "" {
		window, _ := time.ParseDuration(search.NearDupWindow)
		nearDupWindow = &window
	}
	return memory.Config{Store: store, Embedder: embedder, Injections: recorder, RankParams: rank, Hybrid: hybrid,
		DefaultLimit: search.DefaultLimit, MaxContextTokens: search.MaxContextTokens, NearDupWindow: nearDupWindow,
		LowConfidenceThreshold: search.LowConfidenceThreshold, UtilityEnabled: search.UtilityEnabled,
		RerankEnabled: search.RerankEnabled,
		Verification:  memoryVerificationConfig(verification), GlobalPublication: memoryPublicationConfig(publication),
		ScopeCapabilities: scopeCaps}
}

// prewarmServiceConfig centralizes the prewarm composition shared by serve,
// prewarm, hook and continuity open, including the verification policy and
// zero-valued config propagation. Callers only toggle optional Injections or
// Rumination where their entry semantics require it.
func prewarmServiceConfig(cfg config.Config, db *storage.DB, rum prewarm.RuminationReader, injections prewarm.InjectionRecorder) prewarm.Config {
	return prewarm.Config{
		Observations: db.Observations(),
		Sessions:     db.Sessions(),
		Skills:       db.Skills(),
		Touches:      db.Touches(),
		Rumination:   rum,
		Injections:   injections,
		Decisions:    delivery.NewRecorder(db.Deliveries(), nil),
		MaxTokens:    cfg.Search.PrewarmMaxTokens,
		Verification: memoryVerificationConfig(cfg.Verification),
	}
}
