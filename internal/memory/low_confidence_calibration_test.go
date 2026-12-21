package memory_test

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/polyxmedia/mnemos/internal/memory"
	"github.com/polyxmedia/mnemos/internal/storage"
)

// calibrationHashEmbedder is a deterministic feature-hashing embedder used
// only by the offline low-confidence calibration fixture. It has no network
// or model dependency, so the report is reproducible across runs and machines.
type calibrationHashEmbedder struct{ dim int }

func (e calibrationHashEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	vec := make([]float32, e.dim)
	add := func(token string) {
		if token == "" {
			return
		}
		h := fnv.New32a()
		_, _ = h.Write([]byte(token))
		vec[int(h.Sum32())%e.dim]++
	}
	lower := strings.ToLower(text)
	runes := []rune(lower)
	for i := 0; i < len(runes); i++ {
		if unicode.IsLetter(runes[i]) || unicode.IsDigit(runes[i]) {
			add(string(runes[i]))
		}
		if i+1 < len(runes) && unicode.IsLetter(runes[i]) && unicode.IsLetter(runes[i+1]) {
			add(string(runes[i : i+2]))
		}
	}
	for _, field := range strings.FieldsFunc(lower, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		add(field)
	}
	var norm float64
	for _, x := range vec {
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return vec, nil
	}
	norm = math.Sqrt(norm)
	for i := range vec {
		vec[i] /= float32(norm)
	}
	return vec, nil
}
func (e calibrationHashEmbedder) Dimension() int { return e.dim }
func (e calibrationHashEmbedder) Model() string  { return "cal-hash-v1" }

type calibrationDoc struct {
	id, title, content string
	typ                memory.ObsType
}
type calibrationQuery struct {
	class      string
	query      string
	relevantID string
}

var calibrationCorpus = []calibrationDoc{
	{"cn-db-migration", "数据库迁移规范", "数据库结构迁移只允许追加新的 SQL 脚本，禁止修改已经发布的迁移文件，回滚必须单独评审。", memory.TypeConvention},
	{"cn-auth-bearer", "接口鉴权约定", "HTTP 接口鉴权使用 Bearer 令牌，由网关统一校验并透传用户身份，服务间调用必须校验签名。", memory.TypeArchitecture},
	{"cn-release-rollback", "发布回滚流程", "发布失败时先停止新增流量，再按版本回滚并核对健康检查与关键指标。", memory.TypeProcedural},
	{"id-trgm-14", "索引编号 PG-TRGM-14", "索引核对基线编号 PG_TRGM_14，fastupdate 关闭数量为 FASTUPDATE_OFF_9，禁止新增 GIN 索引。", memory.TypeDecision},
	{"id-error-40917", "错误码 E-40917", "网关错误码 E-40917 表示幂等事件键相同但载荷冲突，请核对原始事件后重试。", memory.TypeBugfix},
	{"id-order-90417", "订单标识 ZX-90417", "回归夹具订单号 ZX-90417 只用于测试，不属于真实业务数据。", memory.TypeSemantic},
	{"noise-frontend", "前端样式约定", "前端组件间距统一使用八像素栅格，颜色变量由设计令牌生成。", memory.TypePattern},
	{"noise-docker", "容器日志轮转", "容器日志按大小和保留份数轮转，运行目录定期归档清理。", memory.TypeContext},
	{"noise-python", "Python 环境管理", "项目使用独立虚拟环境锁定依赖版本，避免污染系统解释器。", memory.TypePattern},
}

var calibrationQueries = []calibrationQuery{
	{"中文项目知识", "数据库 迁移 追加 脚本", "cn-db-migration"},
	{"中文项目知识", "接口 鉴权 Bearer 令牌", "cn-auth-bearer"},
	{"中文项目知识", "发布 回滚 健康检查", "cn-release-rollback"},
	{"精确编号/标识符", "PG_TRGM_14", "id-trgm-14"},
	{"精确编号/标识符", "E-40917", "id-error-40917"},
	{"精确编号/标识符", "ZX-90417", "id-order-90417"},
	{"无答案问题", "火星基地氧气配额", ""},
	{"无答案问题", "量子香蕉食谱", ""},
	{"无答案问题", "银河系税务申报流程", ""},
}

type calibrationModeResult struct {
	name           string
	alpha          float64
	floor          memory.SweepReport
	positive       int
	negative       int
	posMin         float64
	posMax         float64
	posAvg         float64
	negMin         float64
	negMax         float64
	negAvg         float64
	top1Neg        int
	queries        int
	positiveTotal  int
	noAnswerTotal  int
	positiveBefore int
	positiveAfter  int
	noAnswerBefore int
	noAnswerAfter  int
	classAgg       map[string]memory.SweepReport
	misses         []string
}

func newCalibrationService(db *storage.DB, embedder memory.Embedder, clock func() time.Time, alpha, threshold float64) *memory.Service {
	return memory.NewService(memory.Config{
		Store: db.Observations(), Embedder: embedder, Clock: clock,
		Hybrid: memory.HybridParamsWithAlpha(alpha), LowConfidenceThreshold: threshold,
	})
}

func TestLowConfidenceCalibrationFixtureSweepGateReport(t *testing.T) {
	ctx := context.Background()
	db, err := storage.Open(ctx, filepath.Join(t.TempDir(), "calibration.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 20, 8, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	embedder := calibrationHashEmbedder{dim: 32}
	for _, doc := range calibrationCorpus {
		vec, err := embedder.Embed(ctx, doc.title+"\n"+doc.content)
		if err != nil {
			t.Fatal(err)
		}
		o := &memory.Observation{
			ID: doc.id, AgentID: "bot-a", Project: "calibration", Title: doc.title, Content: doc.content,
			Type: doc.typ, Importance: 5, CreatedAt: now, ValidFrom: now,
			SourceKind: memory.SourceUser, TrustTier: memory.TrustCurated,
			Embedding: vec, EmbeddingModel: embedder.Model(),
		}
		if err := db.Observations().Insert(ctx, o); err != nil {
			t.Fatalf("seed %s: %v", doc.id, err)
		}
	}

	modes := []struct {
		name     string
		alpha    float64
		useEmbed bool
		svc      *memory.Service
	}{
		{"hybrid", 0.5, true, newCalibrationService(db, embedder, clock, 0.5, 0)},
		{"keyword-only", 1.0, false, newCalibrationService(db, nil, clock, 1.0, 0)},
		{"vector-only", 0.0, true, newCalibrationService(db, embedder, clock, 0.0, 0)},
	}

	results := make([]calibrationModeResult, 0, len(modes))
	for _, mode := range modes {
		if got := mode.svc.HybridAlpha(); got != mode.alpha {
			t.Fatalf("%s effective alpha=%v, want %v", mode.name, got, mode.alpha)
		}
		res := calibrationModeResult{name: mode.name, alpha: mode.alpha, classAgg: map[string]memory.SweepReport{}}
		var samples []memory.GateSample
		classSamples := map[string][]memory.GateSample{}
		var pos, neg []float64
		for _, cq := range calibrationQueries {
			res.queries++
			out, err := mode.svc.Search(ctx, memory.SearchInput{Query: cq.query, Project: "calibration", Limit: 5})
			if err != nil {
				t.Fatalf("search %s %q: %v", mode.name, cq.query, err)
			}
			class := cq.class
			if cq.relevantID == "" {
				res.noAnswerTotal++
				if len(out) > 0 {
					res.noAnswerBefore++
				}
			} else {
				res.positiveTotal++
			}
			for i, hit := range out {
				onTopic := cq.relevantID != "" && hit.Observation.ID == cq.relevantID
				if i == 0 && cq.relevantID == "" {
					res.top1Neg++
				}
				sample := memory.GateSample{Score: hit.Score, OnTopic: onTopic}
				samples = append(samples, sample)
				classSamples[class] = append(classSamples[class], sample)
				if onTopic {
					pos = append(pos, hit.Score)
				} else {
					neg = append(neg, hit.Score)
				}
			}
			if cq.relevantID != "" {
				found := false
				for _, hit := range out {
					if hit.Observation.ID == cq.relevantID {
						found = true
					}
				}
				if found {
					res.positiveBefore++
				} else {
					res.misses = append(res.misses, cq.class+":"+cq.query)
				}
			}
		}
		res.floor = memory.SweepGate(samples)
		for class, cs := range classSamples {
			res.classAgg[class] = memory.SweepGate(cs)
		}
		res.positive, res.negative = len(pos), len(neg)
		res.posMin, res.posMax, res.posAvg = scoreStats(pos)
		res.negMin, res.negMax, res.negAvg = scoreStats(neg)

		// Reference-threshold comparison on the same fixture: before = default
		// threshold 0 (legacy), after = SweepGate floor. Query-level no-answer
		// false recall counts any returned hit; positive retention counts the
		// expected relevant record still present in Top 5.
		var modeEmbed memory.Embedder
		if mode.useEmbed {
			modeEmbed = embedder
		}
		gated := newCalibrationService(db, modeEmbed, clock, mode.alpha, res.floor.Floor)
		for _, cq := range calibrationQueries {
			out, err := gated.SearchOutcome(ctx, memory.SearchInput{Query: cq.query, Project: "calibration", Limit: 5})
			if err != nil {
				t.Fatalf("gated search %s %q: %v", mode.name, cq.query, err)
			}
			if cq.relevantID == "" {
				if len(out.Results) > 0 {
					res.noAnswerAfter++
				}
				continue
			}
			for _, hit := range out.Results {
				if hit.Observation.ID == cq.relevantID {
					res.positiveAfter++
					break
				}
			}
		}
		results = append(results, res)
	}

	// Determinism: identical fixture inputs yield identical sweep reports.
	for _, mode := range modes {
		var samples []memory.GateSample
		for _, cq := range calibrationQueries {
			out, err := mode.svc.Search(ctx, memory.SearchInput{Query: cq.query, Project: "calibration", Limit: 5})
			if err != nil {
				t.Fatal(err)
			}
			for _, hit := range out {
				onTopic := cq.relevantID != "" && hit.Observation.ID == cq.relevantID
				samples = append(samples, memory.GateSample{Score: hit.Score, OnTopic: onTopic})
			}
		}
		again := memory.SweepGate(samples)
		for _, got := range results {
			if got.name == mode.name && got.floor != again {
				t.Fatalf("%s sweep not deterministic: %+v vs %+v", mode.name, got.floor, again)
			}
		}
	}

	// Default behavior stays ungated: all modes keep legacy results (including
	// no-answer queries, which only become empty once an operator opts in).
	for _, mode := range modes {
		out, err := mode.svc.SearchOutcome(ctx, memory.SearchInput{Query: "火星基地氧气配额", Project: "calibration", Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if out.LowConfidence || out.LowConfidenceReason != "" {
			t.Fatalf("default threshold must stay disabled: %+v", out)
		}
	}

	report := formatCalibrationReport(results)
	t.Logf("\n%s", report)
	if path := os.Getenv("MNEMOS_CALIBRATION_REPORT"); path != "" {
		if err := os.WriteFile(path, []byte(report), 0o644); err != nil {
			t.Fatalf("write calibration report: %v", err)
		}
	}
}

func scoreStats(scores []float64) (min, max, avg float64) {
	if len(scores) == 0 {
		return 0, 0, 0
	}
	min, max = scores[0], scores[0]
	sum := 0.0
	for _, s := range scores {
		if s < min {
			min = s
		}
		if s > max {
			max = s
		}
		sum += s
	}
	return min, max, sum / float64(len(scores))
}

func formatCalibrationReport(results []calibrationModeResult) string {
	var b strings.Builder
	b.WriteString("# 低置信度检索离线校准报告（确定性夹具）\n\n")
	b.WriteString("- 夹具规模：中文项目知识 3 题、精确编号/标识符 3 题、无答案问题 3 题；每条查询取 Top 5。\n")
	b.WriteString("- 方法：确定性 32 维字符 n-gram 哈希向量 + 固定时钟；三路参数由 `HybridParamsWithAlpha` 显式构造并断言生效 Alpha：hybrid=0.5、keyword-only=1.0、vector-only=0.0；`SweepGate` 仅作分布与门槛参考，**默认门槛保持 0（关闭）**。\n")
	b.WriteString("- 评分口径：composite score contract（上限 1.2）；相关命中为正例，其余命中为负例。\n\n")
	b.WriteString("| 模式 | 生效 Alpha | 查询数 | 正例/负例 | 正例分数 min/avg/max | 负例分数 min/avg/max | SweepGate floor | penalty | balanced_acc | 未命中 |\n")
	b.WriteString("|---|---:|---:|---:|---|---|---:|---:|---:|---|\n")
	for _, r := range results {
		misses := "0"
		if len(r.misses) > 0 {
			misses = strings.Join(r.misses, "; ")
		}
		fmt.Fprintf(&b, "| %s | %.4f | %d | %d/%d | %.4f / %.4f / %.4f | %.4f / %.4f / %.4f | %.4f | %.2f | %.3f | %s |\n",
			r.name, r.alpha, r.queries, r.positive, r.negative, r.posMin, r.posAvg, r.posMax,
			r.negMin, r.negAvg, r.negMax, r.floor.Floor, r.floor.Penalty, r.floor.BalancedAcc, misses)
	}
	b.WriteString("\n## 参考门槛前后对比（阈值 = 各模式 SweepGate floor）\n\n")
	b.WriteString("口径：无答案误召回率=3 条无答案查询中返回任一结果的查询占比；正例保留率=6 条有答案查询中目标记录仍出现在 Top 5 的查询占比。前=默认门槛 0，后=参考门槛启用后（含图邻居与矛盾降分后的最终过滤）。\n\n")
	b.WriteString("| 模式 | 生效 Alpha | 参考门槛 | 无答案误召回率(前 → 后) | 正例保留率(前 → 后) |\n")
	b.WriteString("|---|---:|---:|---|---|\n")
	for _, r := range results {
		fmt.Fprintf(&b, "| %s | %.4f | %.4f | %s → %s | %s → %s |\n",
			r.name, r.alpha, r.floor.Floor,
			formatRatio(r.noAnswerBefore, r.noAnswerTotal), formatRatio(r.noAnswerAfter, r.noAnswerTotal),
			formatRatio(r.positiveBefore, r.positiveTotal), formatRatio(r.positiveAfter, r.positiveTotal))
	}
	b.WriteString("\n## 分类 SweepGate 分布\n\n")
	b.WriteString("| 模式 | 类别 | samples | on_topic | floor | penalty | balanced_acc |\n")
	b.WriteString("|---|---|---:|---:|---:|---:|---:|\n")
	classes := []string{"中文项目知识", "精确编号/标识符", "无答案问题"}
	for _, r := range results {
		for _, class := range classes {
			rep := r.classAgg[class]
			fmt.Fprintf(&b, "| %s | %s | %d | %d | %.4f | %.2f | %.3f |\n",
				r.name, class, rep.Samples, rep.OnTopic, rep.Floor, rep.Penalty, rep.BalancedAcc)
		}
	}
	b.WriteString("\n## 结论与限制\n\n")
	for _, r := range results {
		fmt.Fprintf(&b, "- **%s**（Alpha=%.4f）：Top 1 无答案命中 %d 次；建议阈值参考 floor=%.4f；参考门槛前后无答案误召回 %s → %s，正例保留 %s → %s（仅作后续灰度参考，未改默认配置）。\n",
			r.name, r.alpha, r.top1Neg, r.floor.Floor,
			formatRatio(r.noAnswerBefore, r.noAnswerTotal), formatRatio(r.noAnswerAfter, r.noAnswerTotal),
			formatRatio(r.positiveBefore, r.positiveTotal), formatRatio(r.positiveAfter, r.positiveTotal))
	}
	b.WriteString("- 哈希向量仅用于离线可复现对比，不代表现网 `bge-small-zh-v1.5` 的绝对分数；正式灰度前应在真实语料重跑。\n")
	b.WriteString("- 图扩展种子门槛 0.45 保持独立，不作为拒答阈值；启用拒答后低于门槛的种子不会挂载图邻居，最终评分后的低分邻居/被矛盾降分结果也会再次按拒答门槛过滤。\n")
	return b.String()
}

func formatRatio(n, total int) string {
	if total == 0 {
		return "0/0 (0.0%)"
	}
	return fmt.Sprintf("%d/%d (%.1f%%)", n, total, 100*float64(n)/float64(total))
}
