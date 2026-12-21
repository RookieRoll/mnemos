package memory_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

type utilityCalibrationResult struct {
	name         string
	recall5      float64
	mrr          float64
	noAnswerRate float64
	latencyMS    float64
}

// TestUtilityCalibrationFixtureReport is the reproducible offline evaluation
// for the experimental utility multiplier. It seeds only existing tables
// (observations, injections, delivery_events, observation_links), runs a
// keyword-only synthetic corpus, and writes the report to the path in
// MNEMOS_UTILITY_CALIBRATION_REPORT when set.
//
// Re-run:
//
//	MNEMOS_UTILITY_CALIBRATION_REPORT=evidence/utility-calibration-report.md go test ./internal/memory -run TestUtilityCalibrationFixtureReport -count=1
func TestUtilityCalibrationFixtureReport(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "utility-calibration.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	fixtureNow := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time { return fixtureNow }
	insert := func(id, title, content string, importance int) {
		t.Helper()
		o := &memory.Observation{
			ID: id, AgentID: "bot-a", Project: "proj", Title: title, Content: content,
			Type: memory.TypeSemantic, Importance: importance, CreatedAt: fixtureNow, ValidFrom: fixtureNow,
			SourceKind: memory.SourceAgentInference, TrustTier: memory.TrustCurated,
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}

	const (
		positiveFamilies = 5
		distractorsEach  = 5
	)
	positiveTokens := []string{"calibalpha", "calibbeta", "calibgamma", "calibdelta", "calibepsilon"}
	var allIDs, positiveIDs []string
	var queries []struct {
		kind, query, relevant string
	}
	for _, token := range positiveTokens {
		// Insert the five distractors first: equal-text FTS ties keep rowid
		// order, so the relevant record starts outside Top 5 on the legacy arm.
		for i := 0; i < distractorsEach; i++ {
			id := fmt.Sprintf("%s-distractor-%d", token, i)
			insert(id, token, token+" calibration fixture body", 5)
			allIDs = append(allIDs, id)
		}
		id := token + "-relevant"
		insert(id, token, token+" calibration fixture body", 5)
		allIDs = append(allIDs, id)
		positiveIDs = append(positiveIDs, id)
		queries = append(queries, struct {
			kind, query, relevant string
		}{"positive", token, id})
	}

	// Two low-value matching documents for no-answer queries: long body and
	// low importance keep their base scores below the reference threshold,
	// while max utility evidence must still not promote them.
	negativeTokens := []string{"calibnegone", "calibnegtwo"}
	var negativeIDs []string
	for _, token := range negativeTokens {
		id := fmt.Sprintf("%s-doc", token)
		content := token + " " + strings.Repeat("unrelated filler words ", 30)
		insert(id, "negative calibration fixture", content, 1)
		allIDs = append(allIDs, id)
		negativeIDs = append(negativeIDs, id)
		queries = append(queries, struct {
			kind, query, relevant string
		}{"negative", token, ""})
	}
	queries = append(queries, struct {
		kind, query, relevant string
	}{"negative", "calibnomatchzz", ""})

	// Existing-table evidence:
	//   relevant: 3 exposures, 3 selections => +5% (1.05)
	//   distractors: 3 exposures, no selection/detail => slight penalty (0.9833...)
	//   below-threshold negatives: max 1.05 evidence, but gate must block them.
	for _, id := range positiveIDs {
		seedUtilityEvidence(t, db, id, 3, 3, fixtureNow)
	}
	for _, id := range allIDs {
		if strings.Contains(id, "-distractor-") {
			seedUtilityEvidence(t, db, id, 3, 0, fixtureNow)
		}
	}
	for _, id := range negativeIDs {
		seedUtilityEvidence(t, db, id, 3, 3, fixtureNow)
	}

	// Safety sentinel records: low exposure, detail-read-only (get_many
	// access_count proxy), and a superseded old version must all stay neutral.
	insert("calib-low-exposure", "low exposure", "calib low exposure body", 5)
	seedUtilityEvidence(t, db, "calib-low-exposure", 2, 2, fixtureNow)
	allIDs = append(allIDs, "calib-low-exposure")
	insert("calib-detail-only", "detail only", "calib detail only body", 5)
	seedUtilityEvidence(t, db, "calib-detail-only", 3, 0, fixtureNow)
	for i := 0; i < 5; i++ {
		if err := db.Observations().BumpAccess(ctx, "calib-detail-only"); err != nil {
			t.Fatal(err)
		}
	}
	allIDs = append(allIDs, "calib-detail-only")
	insert("calib-old-version", "old version", "calib old version body", 5)
	insert("calib-new-version", "new version", "calib new version body", 5)
	seedUtilityEvidence(t, db, "calib-old-version", 4, 0, fixtureNow)
	if err := db.Observations().Link(ctx, "calib-new-version", "calib-old-version", memory.LinkSupersedes); err != nil {
		t.Fatal(err)
	}
	allIDs = append(allIDs, "calib-old-version", "calib-new-version")

	// Determine the reference low-confidence floor from the no-answer docs:
	// floor = max(no-answer base score) * 1.02, so a max 1.05 multiplier would
	// cross the floor if it were applied before the gate.
	baseUnGated := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock})
	maxNegativeBase := 0.0
	for _, id := range negativeIDs {
		res, err := baseUnGated.Search(ctx, memory.SearchInput{Query: strings.TrimSuffix(id, "-doc"), Project: "proj", AgentID: "bot-a", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != 1 {
			t.Fatalf("negative fixture %s results=%d want 1", id, len(res))
		}
		if res[0].Score > maxNegativeBase {
			maxNegativeBase = res[0].Score
		}
	}
	if maxNegativeBase <= 0 {
		t.Fatal("negative fixture base score must be > 0")
	}
	floor := maxNegativeBase * 1.02
	for _, token := range positiveTokens {
		res, err := baseUnGated.Search(ctx, memory.SearchInput{Query: token, Project: "proj", AgentID: "bot-a", Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if len(res) != distractorsEach+1 {
			t.Fatalf("positive fixture %s results=%d want %d", token, len(res), distractorsEach+1)
		}
		for _, hit := range res {
			if hit.Score <= floor {
				t.Fatalf("positive fixture %s score %v <= floor %v", hit.Observation.ID, hit.Score, floor)
			}
		}
	}

	offSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock, LowConfidenceThreshold: floor})
	expSvc := memory.NewService(memory.Config{Store: db.Observations(), Clock: clock, LowConfidenceThreshold: floor, UtilityEnabled: true})
	reader := db.Observations().(memory.UtilityReader)

	// Safety: all observed factors stay bounded; sentinels stay neutral.
	evidence, err := reader.UtilityEvidence(ctx, "bot-a", "proj", allIDs)
	if err != nil {
		t.Fatal(err)
	}
	factors := make(map[string]float64, len(allIDs))
	factorMin, factorMax := math.Inf(1), math.Inf(-1)
	neutral, boosted, downweighted := 0, 0, 0
	for _, id := range allIDs {
		f := memory.UtilityMultiplier(evidence[id])
		factors[id] = f
		if f < memory.UtilityMinMultiplier || f > memory.UtilityMaxMultiplier {
			t.Fatalf("factor %s=%v outside [0.95,1.05]", id, f)
		}
		factorMin, factorMax = math.Min(factorMin, f), math.Max(factorMax, f)
		switch {
		case f > 1:
			boosted++
		case f < 1:
			downweighted++
		default:
			neutral++
		}
	}
	safety := []struct {
		name string
		got  float64
	}{
		{"low-exposure neutral", factors["calib-low-exposure"]},
		{"detail-read-only neutral (no double reward)", factors["calib-detail-only"]},
		{"superseded version neutral", factors["calib-old-version"]},
		{"below-threshold max-evidence factor", factors[negativeIDs[0]]},
	}
	for _, s := range safety {
		if s.got < memory.UtilityMinMultiplier || s.got > memory.UtilityMaxMultiplier {
			t.Fatalf("%s factor out of bounds: %v", s.name, s.got)
		}
	}
	if factors["calib-low-exposure"] != 1.0 || factors["calib-detail-only"] != 1.0 || factors["calib-old-version"] != 1.0 {
		t.Fatalf("neutral safety sentinels changed: low=%v detail=%v old=%v",
			factors["calib-low-exposure"], factors["calib-detail-only"], factors["calib-old-version"])
	}

	evaluate := func(name string, run func(query string) (memory.SearchOutcome, error), observeAll bool) utilityCalibrationResult {
		var posSeen, posTotal, negFalse, negTotal int
		var mrrSum float64
		reps := 15
		start := time.Now()
		for r := 0; r < reps; r++ {
			for _, q := range queries {
				out, err := run(q.query)
				if err != nil {
					t.Fatalf("%s search %q: %v", name, q.query, err)
				}
				if observeAll && len(out.Results) > 0 {
					// Fetch fresh evidence for the returned IDs rather than
					// reusing the cached safety-map above, so the observed
					// latency includes the same kind of read as experimental.
					ids := make([]string, 0, len(out.Results))
					for _, hit := range out.Results {
						ids = append(ids, hit.Observation.ID)
					}
					fresh, err := reader.UtilityEvidence(ctx, "bot-a", "proj", ids)
					if err != nil {
						t.Fatalf("%s observe evidence: %v", name, err)
					}
					for _, id := range ids {
						_ = memory.UtilityMultiplier(fresh[id])
					}
				}
				if r > 0 {
					continue
				}
				if q.kind == "positive" {
					posTotal++
					for i, hit := range out.Results {
						if hit.Observation.ID == q.relevant {
							if i < 5 {
								posSeen++
								mrrSum += 1.0 / float64(i+1)
							}
							break
						}
					}
				} else {
					negTotal++
					if len(out.Results) > 0 {
						negFalse++
					}
				}
			}
		}
		elapsed := time.Since(start)
		avgMS := float64(elapsed.Microseconds()) / float64(reps*len(queries)) / 1000.0
		return utilityCalibrationResult{
			name: name, recall5: float64(posSeen) / float64(posTotal), mrr: mrrSum / float64(posTotal),
			noAnswerRate: float64(negFalse) / float64(negTotal), latencyMS: avgMS,
		}
	}
	runOff := func(query string) (memory.SearchOutcome, error) {
		return offSvc.SearchOutcome(ctx, memory.SearchInput{Query: query, Project: "proj", AgentID: "bot-a", Limit: 5})
	}
	runObs := func(query string) (memory.SearchOutcome, error) {
		return offSvc.SearchOutcome(ctx, memory.SearchInput{Query: query, Project: "proj", AgentID: "bot-a", Limit: 5})
	}
	runExp := func(query string) (memory.SearchOutcome, error) {
		return expSvc.SearchOutcome(ctx, memory.SearchInput{Query: query, Project: "proj", AgentID: "bot-a", Limit: 5})
	}
	results := []utilityCalibrationResult{
		evaluate("off (utility_enabled=false)", runOff, false),
		evaluate("observational (factors computed, legacy ranking)", runObs, true),
		evaluate("experimental (bounded multiplier)", runExp, false),
	}

	// Core expectations for this deterministic synthetic fixture.
	if results[0].recall5 != 0 || results[0].mrr != 0 {
		t.Fatalf("off arm expected relevant outside Top5: %+v", results[0])
	}
	if results[1].recall5 != 0 || results[1].mrr != 0 {
		t.Fatalf("observational arm must not change ranking: %+v", results[1])
	}
	if results[2].recall5 != 1 || results[2].mrr != 1 {
		t.Fatalf("experimental arm expected relevant at rank 1 after bounded nudge: %+v", results[2])
	}
	for _, r := range results {
		if r.noAnswerRate != 0 {
			t.Fatalf("%s no-answer false recall=%v, want 0 (threshold must block max factor): %+v", r.name, r.noAnswerRate, r)
		}
	}
	// Confirm experimental arm kept the below-threshold negative blocked
	// despite receiving the maximum factor.
	blocked, err := expSvc.SearchOutcome(ctx, memory.SearchInput{Query: negativeTokens[0], Project: "proj", AgentID: "bot-a", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if !blocked.LowConfidence || len(blocked.Results) != 0 || factors[negativeIDs[0]] != memory.UtilityMaxMultiplier {
		t.Fatalf("below-threshold negative was not blocked with max factor: %+v factor=%v", blocked, factors[negativeIDs[0]])
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# 有用度校准报告（Utility calibration report）\n\n")
	fmt.Fprintf(&b, "本报告由可复现离线单测 `internal/memory/utility_calibration_test.go` 的 `TestUtilityCalibrationFixtureReport` 生成，只读取现有 `delivery_events / injections / observations.access_count / observation_links` 数据，不新增表、不修改默认排序。\n\n")
	fmt.Fprintf(&b, "## 复跑方法\n\n")
	fmt.Fprintf(&b, "```text\nMNEMOS_UTILITY_CALIBRATION_REPORT=evidence/utility-calibration-report.md go test ./internal/memory -run TestUtilityCalibrationFixtureReport -count=1\n```\n\n")
	fmt.Fprintf(&b, "## 对照结果\n\n")
	fmt.Fprintf(&b, "| 模式 | Recall@5 | MRR@5 | 无答案误召回率 | 平均延迟 (ms/query) |\n| --- | ---: | ---: | ---: | ---: |\n")
	for _, r := range results {
		fmt.Fprintf(&b, "| %s | %.3f | %.3f | %.3f | %.3f |\n", r.name, r.recall5, r.mrr, r.noAnswerRate, r.latencyMS)
	}
	fmt.Fprintf(&b, "\n- 指标定义：Recall@5 为正向查询中相关记录出现在前 5 的比例；MRR@5 为前 5 条结果中相关记录排名倒数的均值；无答案误召回率为无答案查询仍返回非空结果的比例；延迟为同进程重复 15 轮的均值毫秒，仅用于同机相对比较。\n")
	fmt.Fprintf(&b, "- 离线夹具：%d 个正向查询族（每族 %d 条干扰记录 + 1 条相关记录，文本故意同长同分），%d 个无答案查询（其中 %d 个有低于门槛的文档，1 个无匹配），低置信门槛按无答案基准分推出为 `%.6f`。\n", len(positiveTokens), distractorsEach, 3, len(negativeIDs), floor)
	fmt.Fprintf(&b, "- 观测模式只聚合/计算倍率而不改变排序，因此指标与 off 一致；实验模式仅在最终低置信门槛之后应用受限倍率，相关记录从 Top5 外升至第 1。\n")
	fmt.Fprintf(&b, "- 观察组延迟同样每次读取最新 `UtilityEvidence`，不使用缓存的安全哨兵 map；两臂都按查询结果 ID 读取本人反馈。\n")
	fmt.Fprintf(&b, "- 安全哨兵：低曝光中性=%v，详情读取中性（不重复奖励 access_count）=%v，版本替代中性=%v；全部观测倍率范围 `[%.4f, %.4f]`；无答案文档带最大倍率 `%.3f` 仍被低于门槛拦截。\n", factors["calib-low-exposure"], factors["calib-detail-only"], factors["calib-old-version"], factorMin, factorMax, factors[negativeIDs[0]])
	fmt.Fprintf(&b, "- 倍率分布：neutral=%d, boosted(>1)=%d, downweighted(<1)=%d；倍率严格限制在 `[0.95, 1.05]`，低于 `LowConfidenceThreshold` 的记录不会重新过线。\n", neutral, boosted, downweighted)
	fmt.Fprintf(&b, "- 共享读取约束由 `TestSharedReadWithUtilityEnabledDoesNotWriteAuthorStats` 覆盖：共享搜索与 `get_many` 不写回原作者 `access_count`、`injections`、`delivery_events`、`observation_links` 或 `observation_cues`。\n")
	fmt.Fprintf(&b, "\n## 口径与限制\n\n")
	fmt.Fprintf(&b, "- 复用口径：`exposures` = `injections(kind=observation)` 次数；`selections` = `delivery_events.selected_ids` 明确选择次数（数据库侧按 `agent_id`/`project`/候选 ID 过滤并用 `json_each` 或 `jsonb_array_elements_text` 去重聚合）；`detail_reads` = `verify/calibrate.go` 兼容代理 `access_count - surfaced`，仅用于避免误降权，不叠加正向奖励（避免与现有 `PolicyFactor` 的 `AccessCount` 重复计励）；正常 `supersedes` 替代记录保持中性。\n")
	fmt.Fprintf(&b, "- 首版仅当前调用者本人 `agent_id`+`project` 的反馈参与倍率；共享记录一律保持中性 `utility_factor=1.0`，且其反馈不被跨 Bot/跨项目读取。\n")
	fmt.Fprintf(&b, "- 低曝光（`exposures < 3`）一律中性 1.0；多次曝光未选择/未详情读取仅轻微降权，最低趋近 0.95；明确选择按比例给最多 +5%%；详情读取单独保持中性。\n")
	fmt.Fprintf(&b, "- 当前夹具为合成同文本关键词语料，不是生产真实分布；延迟受机器负载影响。启用 `[search].utility_enabled=true` 前仍需用真实语料和一期 `low_confidence_threshold` 复跑校准并人工复核。\n")
	if path := strings.TrimSpace(os.Getenv("MNEMOS_UTILITY_CALIBRATION_REPORT")); path != "" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}
