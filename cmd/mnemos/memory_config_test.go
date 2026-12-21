package main

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/access"
	"github.com/polyxmedia/mnemos/internal/config"
	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/prewarm"
	"github.com/polyxmedia/mnemos/internal/storage"
)

func TestSharedMemoryServiceConfigKeepsExplicitWeights(t *testing.T) {
	for _, alpha := range []float64{0, .2, 1} {
		t.Run(fmt.Sprint(alpha), func(t *testing.T) {
			search := config.Default().Search
			search.DecayRate = .25
			search.HybridAlpha = alpha
			got := memoryServiceConfig(search, nil, nil, nil)
			if got.Hybrid.Alpha != alpha || got.Hybrid.BM25K != 8 || got.Hybrid.CosHigh != .8 || got.RankParams.DecayRate != .25 || got.RankParams.ImportanceWeight != .5 || got.RankParams.AccessBoost != .1 {
				t.Fatalf("lost resolved configuration: %+v", got)
			}
		})
	}
}

func TestLoadDepsUsesConfiguredRanking(t *testing.T) {
	for _, alpha := range []float64{0, .2, 1} {
		t.Run(fmt.Sprint(alpha), func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": [][]float32{{1, 0}}})
			}))
			defer provider.Close()
			homeWithConfig(t, fmt.Sprintf("[search]\ndecay_rate=0.25\nhybrid_alpha=%v\n[embedding]\nprovider=\"ollama\"\nmodel=\"fixture\"\ndimension=2\nbase_url=%q\n", alpha, provider.URL))
			d, err := loadDeps(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			defer d.close()
			now := time.Now().UTC()
			old := now.Add(-365 * 24 * time.Hour)
			o := memory.Observation{ID: "target", AgentID: "default", Title: "sqlite", Content: "sqlite", Type: memory.TypeSemantic, Importance: 5, CreatedAt: old, ValidFrom: old, EmbeddingModel: "ollama/fixture", Embedding: []float32{1, 0}}
			if err := d.db.Observations().Insert(context.Background(), &o); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 10; i++ {
				noise := o
				noise.ID = fmt.Sprint("noise-", i)
				noise.Title = "unrelated"
				noise.Content = "weather zebra"
				noise.Embedding = nil
				noise.EmbeddingModel = ""
				if err := d.db.Observations().Insert(context.Background(), &noise); err != nil {
					t.Fatal(err)
				}
			}
			hits, mode, err := d.mem.SearchWithMode(context.Background(), memory.SearchInput{Query: "sqlite"})
			if err != nil {
				t.Fatal(err)
			}
			if len(hits) != 1 {
				t.Fatalf("got %d hits", len(hits))
			}
			wantRel := alpha*(hits[0].BM25/(hits[0].BM25+8)) + (1 - alpha)
			if math.Abs(hits[0].Relevance-wantRel) > 1e-9 {
				t.Fatalf("configured alpha lost: relevance=%v want=%v", hits[0].Relevance, wantRel)
			}
			rank := memory.DefaultRankParams()
			rank.DecayRate = .25
			wantPolicy := memory.NewRanker(rank).PolicyFactor(o, now)
			if math.Abs(hits[0].PolicyFactor-wantPolicy) > 1e-6 {
				t.Fatalf("configured decay lost: policy=%v want=%v", hits[0].PolicyFactor, wantPolicy)
			}
			if alpha == 1 && mode != memory.RetrievalFTS {
				t.Fatalf("zero weight vector reported as %s", mode)
			}
		})
	}
}

func TestUtilityConfigDefaultOffAndWired(t *testing.T) {
	search := config.Default().Search
	if search.UtilityEnabled {
		t.Fatal("default search.utility_enabled must be false")
	}
	search.UtilityEnabled = true
	if got := memoryServiceConfig(search, nil, nil, nil); !got.UtilityEnabled {
		t.Fatal("utility_enabled was not wired into memory.Config")
	}
	path := filepath.Join(t.TempDir(), "utility.toml")
	if err := os.WriteFile(path, []byte("[search]\nutility_enabled = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Search.UtilityEnabled {
		t.Fatal("utility_enabled override was not loaded")
	}
}

func TestMemoryServiceConfigLowConfidenceThresholdDefaultOffAndWired(t *testing.T) {
	search := config.Default().Search
	if search.LowConfidenceThreshold != 0 {
		t.Fatalf("default low_confidence_threshold must be 0, got %v", search.LowConfidenceThreshold)
	}
	search.LowConfidenceThreshold = 0.42
	got := memoryServiceConfig(search, nil, nil, nil)
	if got.LowConfidenceThreshold != 0.42 {
		t.Fatalf("low confidence threshold not passed to memory config: %+v", got)
	}
	cfgPath := filepath.Join(t.TempDir(), "negative.toml")
	if err := os.WriteFile(cfgPath, []byte("[search]\nlow_confidence_threshold = -0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.Load(cfgPath); err == nil {
		t.Fatal("negative low_confidence_threshold must be rejected")
	}
}

func TestMemoryConfigZeroSemanticsVerificationAndCopies(t *testing.T) {
	zero := memoryServiceConfig(config.SearchConfig{}, nil, nil, nil)
	if zero.Hybrid.Alpha != 0 || zero.Hybrid.BM25K != 8 || zero.Hybrid.CosHigh != .8 {
		t.Fatalf("zero search config lost pure-vector alpha/defaults: %+v", zero.Hybrid)
	}
	if zero.NearDupWindow != nil || zero.UtilityEnabled || zero.LowConfidenceThreshold != 0 {
		t.Fatalf("zero search config changed semantics: %+v", zero)
	}
	svc := memory.NewService(zero)
	if c := svc.Capabilities(); c.NearDupWindow != "24h0m0s" || !c.DeterministicDedup || !strings.Contains(c.DeterministicDedupSemantics, "exact") {
		t.Fatalf("unset near_dup_window must default 24h with exact dedup: %+v", c)
	}
	offSearch := config.SearchConfig{NearDupWindow: "0s", HybridAlpha: 0, UtilityEnabled: true, LowConfidenceThreshold: 0.25}
	off := memoryServiceConfig(offSearch, nil, nil, nil)
	if off.NearDupWindow == nil || *off.NearDupWindow != 0 || off.Hybrid.Alpha != 0 || !off.UtilityEnabled || off.LowConfidenceThreshold != 0.25 {
		t.Fatalf("explicit zero/config override lost: %+v", off)
	}
	if c := memory.NewService(off).Capabilities(); c.NearDupWindow != "disabled" || !strings.Contains(c.DeterministicDedupSemantics, "exact") || !strings.Contains(c.DeterministicDedupSemantics, "disabled") {
		t.Fatalf("near_dup_window=0s must disable near dedup only: %+v", c)
	}
	ver := config.VerificationConfig{Enabled: true, RequireForNewSharing: true, Reviewers: map[string][]string{"proj": {"reviewer-a"}}}
	full := memoryServiceConfigWithVerification(config.SearchConfig{}, ver, nil, nil, nil)
	if !full.Verification.Enabled || !full.Verification.RequireForNewSharing || len(full.Verification.Reviewers["proj"]) != 1 {
		t.Fatalf("verification policy not wired: %+v", full.Verification)
	}
	ver.Reviewers["proj"][0] = "mutated"
	if full.Verification.Reviewers["proj"][0] != "reviewer-a" {
		t.Fatalf("verification reviewers slice aliased caller config: %+v", full.Verification.Reviewers)
	}
	verified := memory.NewService(full)
	if !verified.VerificationEnabled() || !verified.RequireVerificationForNewSharing() {
		t.Fatal("verification policy lost on service construction")
	}
}

func TestLoadDepsPropagatesZeroSemanticsAndVerification(t *testing.T) {
	homeWithConfig(t, "[search]\nnear_dup_window = \"0s\"\nhybrid_alpha = 0\nutility_enabled = true\nlow_confidence_threshold = 0.2\n[embedding]\nprovider = \"none\"\n[verification]\nenabled = true\nrequire_for_new_sharing = true\n[verification.reviewers]\nproj = [\"reviewer-a\"]\n")
	d, err := loadDeps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	caps := d.mem.Capabilities()
	if caps.NearDupWindow != "disabled" || d.mem.HybridAlpha() != 0 || !d.mem.UtilityEnabled() || !d.mem.VerificationEnabled() || !d.mem.RequireVerificationForNewSharing() {
		t.Fatalf("loadDeps lost configured semantics: caps=%+v alpha=%v utility=%v verification=%v strict=%v", caps, d.mem.HybridAlpha(), d.mem.UtilityEnabled(), d.mem.VerificationEnabled(), d.mem.RequireVerificationForNewSharing())
	}
	// Explicit 0s disables near-duplicate folding while exact hash dedup and
	// content changes remain distinct.
	first, err := d.mem.Save(context.Background(), memory.SaveInput{AgentID: "default", Project: "proj", Title: "exact dedup", Content: "exact body", Type: memory.TypePattern, Importance: 5})
	if err != nil {
		t.Fatal(err)
	}
	same, err := d.mem.Save(context.Background(), memory.SaveInput{AgentID: "default", Project: "proj", Title: "exact dedup", Content: "exact body", Type: memory.TypePattern, Importance: 5})
	if err != nil || !same.Deduped || same.Observation.ID != first.Observation.ID {
		t.Fatalf("exact dedup lost with near window disabled: %+v err=%v", same, err)
	}
	changed, err := d.mem.Save(context.Background(), memory.SaveInput{AgentID: "default", Project: "proj", Title: "exact dedup", Content: "exact body changed", Type: memory.TypePattern, Importance: 5})
	if err != nil || changed.Deduped || changed.Observation.ID == first.Observation.ID {
		t.Fatalf("near dedup should be disabled for changed content: %+v err=%v", changed, err)
	}
}

func TestPrewarmServiceConfigWiresStrictVerificationForPrewarmEntry(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "prewarm-config.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	memCfg := config.VerificationConfig{Enabled: true, Reviewers: map[string][]string{"proj": {"reviewer-a"}}}
	svc := memory.NewService(memoryServiceConfigWithVerification(config.SearchConfig{}, memCfg, db.Observations(), nil, nil))
	approved, err := svc.Save(ctx, memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "prewarm approved alpha", Content: "prewarm approved alpha body", Type: memory.TypePattern, Importance: 7})
	if err != nil {
		t.Fatal(err)
	}
	rejected, err := svc.Save(ctx, memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "prewarm rejected beta", Content: "prewarm rejected beta body", Type: memory.TypePattern, Importance: 7})
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := svc.Save(ctx, memory.SaveInput{AgentID: "bot-a", Project: "proj", Title: "prewarm legacy gamma", Content: "prewarm legacy gamma body", Type: memory.TypeConvention, Importance: 7, SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated})
	if err != nil || legacy.Observation == nil {
		t.Fatal(err)
	}
	reviewCtx := access.WithFixedScope(ctx, "reviewer-a", "proj")
	if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{ObservationID: approved.Observation.ID, Project: "proj", Decision: memory.VerificationApprove, EventKey: "prewarm-approve", ExpectedRevision: 0}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyObservation(reviewCtx, memory.VerifyInput{ObservationID: rejected.Observation.ID, Project: "proj", Decision: memory.VerificationReject, EventKey: "prewarm-reject", ExpectedRevision: 0}); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{
		Search:       config.SearchConfig{PrewarmMaxTokens: 0},
		Verification: config.VerificationConfig{Enabled: true, RequireForNewSharing: true, Reviewers: map[string][]string{"proj": {"reviewer-a"}}},
	}
	pc := prewarmServiceConfig(cfg, db, nil, nil)
	if pc.MaxTokens != 0 || pc.Observations == nil || pc.Sessions == nil || pc.Skills == nil || pc.Touches == nil || pc.Decisions == nil {
		t.Fatalf("prewarm config lost zero-value/default plumbing: %+v", pc)
	}
	if !pc.Verification.Enabled || !pc.Verification.RequireForNewSharing || len(pc.Verification.Reviewers["proj"]) != 1 || pc.Verification.Reviewers["proj"][0] != "reviewer-a" {
		t.Fatalf("prewarm verification policy missing: %+v", pc.Verification)
	}
	cfg.Verification.Reviewers["proj"][0] = "mutated"
	if pc.Verification.Reviewers["proj"][0] != "reviewer-a" {
		t.Fatal("prewarm reviewers slice aliased config")
	}
	pw := prewarm.NewService(pc)
	sharedCtx := access.WithSharedProjectRead(access.WithFixedScope(ctx, "bot-b", "proj"))
	block, err := pw.Build(sharedCtx, prewarm.Request{Mode: prewarm.ModeSessionStart, Index: true, AgentID: "bot-b", Project: "proj", MaxTokens: 800})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(block.Text, "prewarm approved alpha") || !strings.Contains(block.Text, "prewarm legacy gamma") {
		t.Fatalf("prewarm strict index missing approved/baseline shared titles: %s", block.Text)
	}
	if strings.Contains(block.Text, "prewarm rejected beta") {
		t.Fatalf("prewarm leaked rejected shared title: %s", block.Text)
	}
}
