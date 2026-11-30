# Mnemos 上游改动吸纳评估

评估日期为 2026-11-30。对比本地 fork `bb5d8e0`（0.18.1）与上游 `main` 的 `2c126aa`，共同祖先为 `abcea37`。本地独有 37 个提交，上游独有 5 个提交，涉及 56 个文件。临时克隆中的 Git 试合并发现 13 个文件存在文本冲突，SQLite 另有迁移编号冲突。本评估依据源码、测试代码和上游实验协议，集成效果仍待验证。 [上游提交差异](https://github.com/polyxmedia/mnemos/compare/abcea37...2c126aa) · [本地基线](https://github.com/RookieRoll/mnemos/commit/bb5d8e051df476ab13d41a1e94f0aaff5f49a4f6)

建议按能力移植。动作触发规则最贴近本地需求，可选标题索引适合验证按需读取，投递观测可以复用本地溯源。完整实验和原生记忆索引分别取决于采集授权与实际使用需求。下面的依赖用于判断接入条件，功能可以组合实施。

## 上游改动地图

| 提交 | 改动 |
| --- | --- |
| [`b536d35`](https://github.com/polyxmedia/mnemos/commit/b536d35) | 新增标题索引、会话实验分组和 Claude Code 自动记忆搜索，并调整项目推断。 |
| [`1716b1a`](https://github.com/polyxmedia/mnemos/commit/1716b1a) | 修正实验模式已开启时的 CLI 提示。 |
| [`516d09a`](https://github.com/polyxmedia/mnemos/commit/516d09a) | 新增命令和路径 cues、投递决策事件、盲标抽样与评分，并更新实验协议。 |
| [`663562e`](https://github.com/polyxmedia/mnemos/commit/663562e) | 将以上功能合入上游 `main`。 |
| [`2c126aa`](https://github.com/polyxmedia/mnemos/commit/2c126aa) | 整理 prompt hook 的 writer 类型声明。 |

## 能力对照与接入条件

### 动作触发规则（cues）

上游为记忆绑定 `cmd:git commit` 或 `path:**/migrations/*.sql`，在匹配的命令或编辑前投递。命令匹配区分位置参数与选项，路径匹配支持跨目录通配。上游提供 `mnemos cue list|add|rm|import|test`，三个记忆写入工具也接受 `cues`。匹配限定当前项目与全局记忆，排除失效、过期和 raw-tier 记忆，并按项目和记忆记录约 30 分钟的投递冷却。 [上游 Hook](https://github.com/polyxmedia/mnemos/blob/2c126aa/cmd/mnemos/hook.go) · [Cue 存储](https://github.com/polyxmedia/mnemos/blob/2c126aa/internal/storage/cues.go) · [MCP 工具说明](https://github.com/polyxmedia/mnemos/blob/2c126aa/docs/MCP_TOOLS.md)

**建议吸纳。** 本地预工具路径已有编辑前检索和写入护栏，cues 可以在动作明确时直接找到适用规则。复用现有 hook 入口，在查询候选时使用本地 agent、项目和可见性规则。上游命令路径逐条裁剪正文后直接拼接，移植时把标题、正文、提示语及其他同通道内容一起纳入扫描和总输出预算。冷却按实际投递计数，并明确它在 agent、项目、会话之间的共享范围。写入时验证 cue 语法，明确相同记忆重存、近重复合并和退役后 cue 的归属，确保关联写入失败时可以安全重试。Claude Code 可以通过 `PreToolUse.additionalContext` 展示，pi 应遵循适配器可用的上下文通道。 [本地 Hooks 规范](../../openspec/specs/harness-neutral-hooks/spec.md) · [pi 集成规范](../../openspec/specs/pi-integration/spec.md) · [记忆演进规范](../../openspec/specs/memory-evolution/spec.md)

### 标题索引与按需读取

上游新增 `[retrieval].mode`。默认 `push` 延续逐提示投递，`index` 在启动和压缩后展示约 1,000 token 的标题索引，按当前项目、全局、其他项目排序，正文通过 `mnemos_get` 加 8 字符短 ID 读取。逐提示正文在 `index` 模式下停止注入，常规预热、捕获及编辑前提示继续工作。索引只展示标题，因此上游没有按正文投递计入注入日志。 [上游索引代码](https://github.com/polyxmedia/mnemos/blob/2c126aa/internal/prewarm/index.go) · [实验协议](https://github.com/polyxmedia/mnemos/blob/2c126aa/docs/experiment.md)

**建议作为可选能力。** 使用本地 core profile 的 `mnemos_get_many` 和现有作用域验证，默认列出当前项目与全局记忆。将标题和读取提示一起计入最终上下文预算，保留 pinned 项、明确的会话恢复信息和来源告警。若引入短 ID，解析必须在同一作用域完成，并有可验证的碰撞处理。以实际打开且有用的记忆、遗漏率、上下文体积和额外工具调用成本共同判断收益。 [本地读取规范](../../openspec/specs/memory-reading/spec.md) · [上下文投递规范](../../openspec/specs/memory-context-delivery/spec.md) · [MCP 工作流规范](../../openspec/specs/agent-workflow/spec.md)

### 投递事件与 A/B 实验

上游 `experiment` 模式用 Claude host session ID 稳定分配 `push` 或 `index`，并持久化分组。事件记录候选和已展示记忆 ID、分数、渠道、字符数及查询文本，支持盲标抽样。最新实验协议以每 100 条用户提示中被回复提及的记忆为主指标，以用户纠偏为护栏，以注入字符为成本，并要求每组至少 40 个会话、400 条提示及至少 80% 的 prompt hook 事件覆盖率。协议采用按会话重采样的区间，提及数仍是代理指标。现有架构页保留了旧实验口径，复用时以更新的协议和实现为准。 [实验协议](https://github.com/polyxmedia/mnemos/blob/2c126aa/docs/experiment.md) · [报告实现](https://github.com/polyxmedia/mnemos/blob/2c126aa/internal/experiment/report.go)

**建议吸纳观测设计，完整实验按需接入。** 本地注入溯源已经能记录实际投递，额外观测适合补充候选数、投递数、渠道和输出字符数。上游 hook 记录原始 prompt 和触发命令，采集这些内容前应明确启用范围、保留期限和导出约定。完整 A/B 依赖两个定义清楚的本地投递模式、可靠的宿主会话归属、独立的评测配置及足够样本。阈值、评分逻辑或任一实验组行为变更后重新划定统计窗口。上游历史样本约 6% 的逐提示检索精确率可作为动机，不能当成本地基线。 [上游事件写入](https://github.com/polyxmedia/mnemos/blob/2c126aa/cmd/mnemos/hook.go) · [本地评测规范](../../openspec/specs/memory-evaluation/spec.md) · [检索评分契约](../../openspec/specs/memory-retrieval/spec.md)

### Claude Code 原生记忆搜索

上游通过默认关闭的 `[native_memory]` 将 Claude Code 自动记忆 Markdown 增量复制到独立 SQLite FTS5 索引。CLI 和 MCP 搜索返回独立的原生结果，按配置根目录隔离，同时允许跨项目搜索。MCP 的 `project` 过滤不约束原生结果。源文件只读，索引可重建。 [索引实现](https://github.com/polyxmedia/mnemos/tree/2c126aa/internal/native) · [搜索契约](https://github.com/polyxmedia/mnemos/blob/2c126aa/docs/MCP_TOOLS.md)

**有明确使用需求时吸纳。** 配置根目录采用 fork 的 TOML 路径解析与客户端配置约定，跨项目搜索作为显式选择。结果保留来源、项目和更新时间，正文复用扫描和输出预算。验证根目录隔离、文件修改与删除、索引重建以及搜索与读取的作用域一致性。原生索引保持独立数据面，避免被自动衰减、提升或合并成 Mnemos 自己的记忆。 [本地运行时配置规范](../../openspec/specs/runtime-configuration/spec.md) · [本地读取规范](../../openspec/specs/memory-reading/spec.md)

### 项目归类

上游通过文件系统查找 Git 根目录，为子目录和 linked worktree 推断项目标签。主 checkout 和 linked worktree 可以共用知识项目。这有助于减少同一仓库的知识被目录名拆散。 [项目解析代码](https://github.com/polyxmedia/mnemos/blob/2c126aa/cmd/mnemos/project.go)

**建议仅用于默认知识项目归类。** 显式项目优先，已有记忆的项目值继续有效。会话所有权、checkpoint 和 resume 仍使用各自规范化的工作区根。验收同时覆盖主 checkout、子目录、linked worktree、独立 clone、submodule 和非 Git 工作区。 [本地会话续接规范](../../openspec/specs/session-continuity/spec.md)

## 集成约束与共同验收

- **SQLite 升级。** 上游 `0007`–`0009` 分别添加实验分组、原生索引和 cues/事件表。本地同号迁移分别用于记忆演进、宿主会话 ID 和会话续接，当前末尾为 `0012`。迁移器按数值版本记录，文件名不同也会冲突。纳入的结构作为 `0012` 之后的新迁移追加，历史迁移保持原样。测试空库、现有 fork 库升级、重复启动及并发迁移，并验证旧数据可读。如果承诺支持直接打开上游数据库，先按实际 schema 识别历史分支，再单独验证该升级路径。 [本地迁移器](../../internal/storage/migrations.go) · [上游迁移目录](https://github.com/polyxmedia/mnemos/tree/2c126aa/internal/storage/migrations)
- **配置与 MCP。** 遵守文件配置权威性、默认 core 工具集合与 maintenance 的边界。现有配置加载后应保持原行为，新增配置的默认值、启用条件和支持的客户端要有显式说明。 [运行时配置](../../openspec/specs/runtime-configuration/spec.md) · [Agent 工作流](../../openspec/specs/agent-workflow/spec.md)
- **投递与会话。** 验证有用的规则能出现在目标宿主的实际上下文中。检查作用域、扫描结果、正文去重、字节或 token 预算，以及记录的投递引用是否与实际输出一致。覆盖压缩恢复、并行会话和工作区隔离。 [上下文投递](../../openspec/specs/memory-context-delivery/spec.md) · [会话续接](../../openspec/specs/session-continuity/spec.md)
- **构建与评估。** 功能接入后运行 Go 单测、`go vet ./...` 和 CGO 禁用构建。用隔离配置和数据库执行检索评测。涉及实际宿主投递的功能应增加对应的集成验证，实验结论应可追溯到配置、代码版本和样本窗口。 [本地评测规范](../../openspec/specs/memory-evaluation/spec.md)

cues 和标题索引都可独立接入。投递统计可先基于已有渠道验证，完整 A/B 再依赖明确的对照模式和采集约定。原生记忆搜索可独立评估，项目推断则适合由各入口共用同一知识项目解析逻辑。
