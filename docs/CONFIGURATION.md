# 配置参考

Mnemos 的运行配置由 TOML 文件决定。默认文件为 `~/.mnemos/config.toml`；普通首次运行会创建它。可在命令前显式选择另一个文件：

```text
mnemos --config "D:/work/app config.toml" stats
```

同一条命令不能选择两个不同配置。相对的 `storage.path`、`vault.path`、`native_memory.root`、`experiment.export_path` 和 `[clients]` 路径都相对于所选 TOML 文件所在目录解析；`~` 表示当前操作系统用户的主目录。旧产品环境变量不再覆盖设置，迁移表见下文。

完整配置示例：

```toml
[storage]
path = "~/.mnemos/mnemos.db"

[search]
decay_rate = 0.05
default_limit = 20
max_context_tokens = 2000
prewarm_max_tokens = 500
hybrid_alpha = 0.5
near_dup_window = "24h"
low_confidence_threshold = 0.0
utility_enabled = false
rerank_enabled = false

[retrieval]
mode = "push"

[experiment]
enabled = false
start = ""
version = ""
collect_prompts = false
collect_commands = false
collect_paths = false
retention = "720h"
export_path = ""

[native_memory]
enabled = false
root = ""

[server]
transport = "stdio"
http_addr = ":8080"
api_key = ""

[mcp]
profile = "core"

[mcp_http]
enabled = false
listen_addr = "127.0.0.1:18765"
session_timeout = "30m"
# allowed_agents 留空（默认）时按 /mcp/<合法英文 Bot 标识> 动态放行并懒加载独立固定身份；
# 显式配置非空列表时只按白名单严格路由，列表项必须是互不重复的小写可读标识。

[maintenance]
enabled = true
interval = "24h"
max_pass_duration = "5s"
lease_duration = "15s"
renew_interval = "2s"

[embedding]
provider = "auto"
model = "nomic-embed-text"
dimension = 768
base_url = ""
api_key = ""

[vault]
enabled = false
path = "~/.mnemos/vault"
watch_interval = "5m"

[dream]
interval = ""
stale_days = 30
decay_amount = 1

[rumination]
enabled = true
skill_effectiveness_floor = 0.3
skill_min_uses = 10
stale_skill_days = 90
stale_skill_floor = 0.5
correction_repeat_n = 3
contradiction_threshold = 1
stale_raw_days = 14
raw_promote = "auto"

[integration]
disabled = false

[continuity]
enabled = false

[verification]
enabled = false
require_for_new_sharing = false

[verification.reviewers]
# 按项目授权核验者身份（绝不从请求体自报角色）：
# proj = ["reviewer-agent-id"]

[global_publication]
enabled = false
[global_publication.approvers]
# 独立于核验白名单的 global 发布审批者（按源项目）：
# proj = ["publisher-agent-id"]

[clients]
claude_config_dir = ""
pi_agent_dir = ""
claude_desktop_config_path = ""

[diagnostics.workspaces]
max_roots = 1000
max_candidates = 200
timeout = "10s"
```

Omitting a field uses the default shown above. Boolean `false`, empty strings and numeric zero have field-specific meaning; `search.hybrid_alpha = 0` is valid and requests pure semantic weighting, while zero-valued limits receive their default and cannot be used to disable a budget.

## 跨 Bot 核验与存量共享切换（Phase 2B）

- 数据库升级是增量的：SQLite 应用 `0019_observation_verifications.sql`，PostgreSQL 应用 `0002_observation_verifications.sql`；不修改 PG `0001_postgres_baseline.sql`，不新增 `pg_trgm`/GIN 索引，PG 保持 14 个 trgm 索引 / 9 个 `fastupdate=off`。升级与空库启动均幂等，失败迁移整事务回滚。
- 核验事件表 `observation_verifications` 仅追加，`id TEXT NOT NULL` 不使用主键，因此 SQLite 不会生成隐式 autoindex、PG 不会生成 PK 索引；两端实际索引目录（含隐式）均只有两组唯一普通 B-tree 索引：`(project, reviewer_id, event_key)`（同键同载荷幂等重放、同键异载荷冲突）和 `(observation_id, revision)`（并发 `expected_revision` 版本锁与最新决定查询）。历史不随 observation 级联删除：删除重建或导入恢复不会抹掉 `reject` / `revoke`。
- 旧记录 `content_hash` 为空时，核验事务内按与写入相同的 `ContentHash(type,title,content,rationale,structured)` 规则计算并条件回填（比较字段未变才更新），并发内容变化返回冲突；批准/拒绝/撤销均支持。
- 共享判据统一适用于 FTS、向量、混合检索、`get_many`、图扩展、`ListTitleIndex`、`conflict_hints`、prewarm：
  - 最新事件为可信 `approve`（`trusted=1`，仅由可信宿主绑定身份通过受限入口写入）且事件 `content_hash`、项目、作者与当前记录一致，记录为 8 类正式共享类型、同项目且当前有效、`trust_tier=curated` 时，允许其他 Bot 只读共享；返回原作者 `agent_id`、原始 `source_kind`（不篡改、不伪造成 `user`）及 `verification_status` / `verified_by`。可信宿主确认事件可直发：严格模式下新记录经该入口批准后立即共享，无需再走存量复核。
  - 最新事件为 `reject` 或 `revoke` 时立即停止共享；即使关闭 `verification.enabled`、关闭 `require_for_new_sharing` 或回滚服务配置，也不会重新开放该记录。记录被替代、失效、过期或 `content_hash` 变化后原 `approve` 不再适用。
  - **存量保留分批复核与兼容关闭**：迁移 `0019` / `0002` 在升级时把既有合规 `source_kind=user` + `trust_tier=curated` 正式类型记录写入服务端受信任切换依据表 `observation_verification_legacy`（无索引，不依赖调用者自报时间/来源）；升级后非严格模式下新写入的合规记录也在同一写入事务记录该依据。严格模式开启后这些存量标记记录继续共享以便分批复核，普通 Bot 在严格模式下新增或实质修改（新 ID、内容哈希变化）的记录没有标记，必须独立核验；一旦记录有任何核验事件（包括 reject/revoke 或失效 approve），存量回退立即失效。默认（`enabled=false`、`require_for_new_sharing=false`）且无核验事件时，所有合规 `user+curated` 按旧行为共享；关闭严格模式会恢复对未核验合规记录的旧共享行为，但不会重开已 reject/revoke 的记录。切换/删除不会删除核验历史。
  - **逻辑快照**：`export` / `import` 增加可选 `verifications` 段，保留全部核验历史用于审计与拒绝持久化；旧快照（无该段）继续兼容。导入 observations/links/verification events 在同一存储事务原子提交，事件冲突、非法事件或中断会整体回滚，不会留下可见但缺少撤销/拒绝历史的记录；导入事件一律以 `trusted=0` 恢复，且不导入 `observation_verification_legacy`：导入数据不能自行授予可信批准或存量身份；严格模式关闭或开启时已撤销/拒绝记录都不得复活，旧批准需由可信宿主重新核验。删除 observation 仅级联清除其存量标记，核验历史保留。
  - 核验不修改 9 个 core MCP 工具的权限与必选参数，也不新增第 10 个 core 工具；独立受限入口为 `mnemos verify observation --observation-id ID --project P --decision approve|reject|revoke --event-key KEY [--reviewer ID] [--reason TEXT] [--evidence-ref REF] [--expected-revision N]`（别名 `mnemos verify-obs`）。核验者身份只接受可信宿主绑定（managed/prebound session 或已注入固定宿主范围）；缺失绑定直接拒绝，`--reviewer` 仅用于校验与绑定身份一致，不能提供或覆盖身份。项目须与绑定一致且在 `[verification.reviewers]` 授权，默认禁止自审（`reviewer_id == author_id`）。成功回执只返回事件、`observation_id`、`verification_status` / `verified_by`，不返回目标正文或标题。

## 字段、默认值与作用

| TOML 字段 | 默认值 | 作用与限制 |
| --- | --- | --- |
| `storage.path` | `~/.mnemos/mnemos.db` | SQLite 数据库文件。相对路径按配置文件目录解析。 |
| `search.decay_rate` | `0.05` | 记忆新近度衰减率。`0.05` 保留按记忆类型校准的衰减；设置其他值时对所有类型使用该统一值。当前加载器不校验其取值范围。 |
| `search.default_limit` | `20` | 搜索没有显式 limit 时的结果上限；必须至少为 1。 |
| `search.max_context_tokens` | `2000` | 上下文组合的默认 token 预算；至少 100。 |
| `search.prewarm_max_tokens` | `500` | session-start prewarm block 的 token 预算；至少 100。 |
| `search.hybrid_alpha` | `0.5` | 关键词/向量混合权重，范围 `[0,1]`；0 表示纯语义，1 表示纯关键词。 |
| `retrieval.mode` | `push` | 自动记忆投递方式：`push` 保留逐提示正文推送，`index` 在启动和恢复时展示有预算的标题目录。其他值在加载配置时拒绝。 |
| `experiment.enabled` | `false` | 启用按可靠宿主会话身份分配 `push`/`index` 对照组；缺失身份不计入实验。 |
| `experiment.start` | 空 | 启用实验时必填的 RFC3339 统计窗口起点；投递策略或评分规则改变后须重新设定窗口。 |
| `experiment.version` | 空 | 启用实验时必填的策略和评分版本标识；报告按版本分开。 |
| `experiment.collect_prompts` | `false` | 显式允许采集原始用户提示；缺省不采集，需要同时启用实验。 |
| `experiment.collect_commands` | `false` | 显式允许采集原始命令；缺省不采集，需要同时启用实验。 |
| `experiment.collect_paths` | `false` | 显式允许采集原始编辑路径；缺省不采集，需要同时启用实验。 |
| `experiment.retention` | `720h` | 原始输入最多保留时长，必须为正 Go duration。普通投递统计不含原始输入。 |
| `experiment.export_path` | 空 | 原始输入盲标导出的目标目录；只要启用任一原始采集开关就必须显式填写。相对路径按 TOML 所在目录解析。 |
| `native_memory.enabled` | `false` | 显式启用 Claude Code 自动记忆的只读索引；默认不扫描来源目录。 |
| `native_memory.root` | 空 | 启用原生索引时必填的 Claude 配置根目录；相对路径按 TOML 所在目录解析。 |

| `server.transport` | `stdio` | 服务传输方式：`stdio` 或 `http`。 |
| `search.near_dup_window` | `24h` | 近重复合并窗口，非负 Go duration；`0s` 关闭近重复合并，精确内容去重保留。所有 CLI、MCP 和 HTTP 保存路径使用同一配置。 |
| `search.low_confidence_threshold` | `0` | 低置信度拒答门槛（composite score）；`0` 关闭并保持旧行为。启用后先在主命中/图扩展种子前过滤，再在图扩展与矛盾降分后的最终评分再次过滤；最终无命中达到门槛时 search 返回空 `results` 并附 `low_confidence_reason`（`below_threshold` 或 `no_results`）。 `hybrid_alpha=0` 表示纯向量模式（三路校准需显式构造参数）。 |
| `search.utility_enabled` | `false` | 实验性有用度倍率开关；默认关闭并保持旧排序且不读取有用度数据。开启后仅对已通过低置信门槛的结果应用 `[0.95,1.05]` 的受限倍率并在结果中给出 `utility_factor`，仅作同等相关性微调；低于门槛的记录不会因倍率重新过线，首版仅当前调用者本人 `agent_id`+`project` 的反馈参与计算（数据库侧按作者/项目/候选 ID 过滤），共享记录恒为中性 `1.0`，共享读取不写回任何访问/统计。首阶段用离线校准报告评估，详见 `internal/memory/utility_calibration_test.go` 的复现夹具。 |
| `search.rerank_enabled` | `false` | 2C 进程内词法精排开关；默认关闭且关闭路径无额外分配。开启后仅对 `SearchOutcome` 最终显式可见性复核与 utility 之后、最终截断之前的前 `min(10,len(kept))` 条稳定重排，第 11 条起不动，同分保序；冲突项固定在原位且不可跨越。只读取 `Observation.Title` 与 `Observation.Content`（不匹配 `Snippet` 或冲突警告），标题精确命中优先、其次词覆盖与词距；评分字段、模式、警告与截断前 ID 集合不变，小 `limit` 允许页成员随重排变化。内部 prompt/pre-tool hook 的召回使用单次跳过精排路径，避免低分精确标题挤占小页面后再被门槛过滤，普通检索仍按 J1 精排。查询超过 128 Unicode 码点或 8 个去重词则跳过；每条标题先限 128、正文先限 1024 码点再规范化，截断标题不判完整命中；异常、超预算或超限回退原序，不新增模型、依赖、SQL、表索引、读库次数或网络调用。需以双库开关对照的性能与质量结果决定是否启用；收益不稳定时保持关闭；验收语料与合成向量仅作测试夹具，不构成生产相关性证据。 |
| `server.http_addr` | `:8080` | HTTP 服务监听地址；仅 HTTP 模式使用。 |
| `server.api_key` | 空 | HTTP API bearer key；为空时不启用 key 校验。按密钥管理，不要提交到仓库。 |
| `mcp.profile` | `core` | 启动时固定工具面：`core` 只注册九个常用任务工具；`maintenance` 恢复完整既有 MCP 工具集合。未知值在启动前拒绝。默认值改变是 0.17.0 的 MCP 工具面破坏性变更；需要高级工具的宿主须显式设为 `maintenance` 并重启。 |
| `access.managed` | `false` | 显式开启受管宿主绑定：`serve` 的 MCP/HTTP 与 CLI hooks/prewarm/continuity 要求注入可信宿主策略或 HostPolicy/HostSession；缺失绑定、撤销或存储失败时拒绝且不回退独立客户端。未开启时保留独立 Agent/旧客户端路径。 |
| `access.mode` | `read_write` | 新受管会话的长期记忆模式：`closed`、`read_only` 或 `read_write`；其他值加载时拒绝。 |
| `access.writer_id` | 空（本地 serve 默认 `default`） | 指定允许长期写入的主体；只有 `read_write` 且写入方等于绑定主体时才允许写入。 |
| `access.recall` / `inject` / `capture` / `touch` | 均为 `true` | 独立控制受管会话的召回、注入、采集和文件 touch 能力；关闭相应能力后对应入口拒绝，不能用其他能力替代。 |
| `maintenance.enabled` | `true` | 是否在有效任务会话开始时尝试到期维护；也可独立关闭自动维护。显式 `mnemos dream` / `mnemos maintenance` 命令仍可执行。 |
| `maintenance.interval` | `24h` | 自动维护的到期周期，正 Go duration。未完成且租约过期的周期优先恢复，即使上次成功时间较近。 |
| `maintenance.max_pass_duration` | `5s` | 每轮维护最长执行时间；正数，严格短于租约，最大 `5m`。 |
| `maintenance.lease_duration` | `15s` | dream、watch 与自动机会共享的数据库租约时长；正数，最大 `10m`。 |
| `maintenance.renew_interval` | `2s` | 租约续期间隔；正数且短于租约。 |
| `embedding.provider` | `auto` | Provider：`auto`、`ollama`、`openai` 或 `none`。 |
| `embedding.model` | `nomic-embed-text` | Provider 使用的模型名。 |
| `embedding.dimension` | `768` | 预期向量维度；必须与模型输出一致。 |
| `embedding.base_url` | 空 | 可选 provider endpoint。 |
| `embedding.api_key` | 空 | 可选 embedding provider 密钥。按密钥管理，不要提交到仓库。 |
| `vault.enabled` | `false` | 是否允许 vault export/watch；关闭时 export/watch 会在产生文件副作用前报错，status 仍可读。 |
| `vault.path` | `~/.mnemos/vault` | Obsidian vault 目录。 |
| `vault.watch_interval` | `5m` | watcher 轮询间隔，启动 watcher 时按 Go duration 格式解析。 |
| `dream.interval` | 空 | 仅 `mnemos dream --watch` 读取此周期；留空时该命令使用 6 小时默认周期。未加 `--watch` 时 `mnemos dream` 只执行一轮。非空值在启动 watcher 时按 Go duration 格式解析。`mnemos serve` 不会自动启动 dream daemon。 |
| `dream.stale_days` | `30` | dream 清理/衰减使用的闲置天数阈值。 |
| `dream.decay_amount` | `1` | 每次 dream pass 的重要性衰减量。 |
| `rumination.enabled` | `true` | 是否在 dream pass 中运行阈值候选检测及暴露可选工具。 |
| `rumination.skill_effectiveness_floor` | `0.3` | 低于此 effectiveness 可触发候选；加载时验证范围 `[0,1]`。 |
| `rumination.skill_min_uses` | `10` | 技能进入 effectiveness 检查前的最少使用次数；至少 1。 |
| `rumination.stale_skill_days` | `90` | 技能闲置判断天数；当前加载器不单独验证此字段。 |
| `rumination.stale_skill_floor` | `0.5` | 闲置技能候选的 effectiveness 上限；当前加载器不单独验证此字段的范围。 |
| `rumination.correction_repeat_n` | `3` | 同主题纠错重复触发阈值；当前加载器不单独验证此字段。 |
| `rumination.contradiction_threshold` | `1` | 指向目标的 contradicts 关系最小数量；当前加载器不单独验证此字段。 |
| `rumination.stale_raw_days` | `14` | 未晋升 raw observation 的闲置天数阈值；当前加载器不单独验证此字段。 |
| `rumination.raw_promote` | `auto` | raw→promote 开关，只接受 `auto` 或 `never`。`auto` 保持现状：闲置超过 `stale_raw_days` 的 raw observation 会生成 stale-raw 候选并进入待 review 队列，可用 `mnemos_promote` 或 dismiss 处理。`never` 关闭该通路：raw 观测不再生成 stale-raw 候选，因此永远不会入队，但仍可在其产生处观测；其他 rumination monitor（effectiveness 下限、闲置技能、纠错重复、contradicts）不受影响。加载配置时其他取值直接报错并列出这两个值，不会静默回退默认值。 |
| `integration.disabled` | `false` | 为 true 时关闭自动 hooks/prewarm 集成；显式调用的 MCP 工具仍可用。 |
| `continuity.enabled` | `false` | 为 true 时启用支持该能力的自动 continuity 启动。Workspace root 仍需按现有 API/宿主规则显式提供，不是全局配置字段。 |
| `verification.enabled` | `false` | 独立跨 Bot 核验入口开关；默认关闭保证存量共享行为无缝兼容。开启后授权核验者须以可信宿主绑定身份通过受限 CLI `mnemos verify observation`（别名 `mnemos verify-obs`）追加 `approve` / `reject` / `revoke` 事件；缺失宿主绑定拒绝，`--reviewer` 仅校验一致性。 |
| `verification.require_for_new_sharing` | `false` | 严格共享模式。开启后新写入/实质修改的正式策展知识（8 类）只接受最新可信 `approve`（可信宿主确认事件可直发）；普通 Bot 自声明 `user+curated` 不能绕过独立核验。迁移回填及非严格模式写入的合规存量保留在服务端 `observation_verification_legacy` 标记中，开启后继续共享以便分批复核；关闭严格模式恢复旧兼容共享，但 reject/revoke 永不重开。 |
| `verification.reviewers` | `{}` | 按项目列出获授权核验者 `agent_id` 的 TOML 表（如 `[verification.reviewers] proj = ["reviewer-a"]`）；项目键和核验者必须非空且无重复，角色只来自此配置与可信宿主绑定身份，不信任请求体自报角色；`--reviewer` 只做一致性校验。项目必须匹配绑定项目，默认禁止自审（`reviewer_id == author_id`）。核验权不等同 global 发布审批权。 |
| `global_publication.enabled` | `false` | Global 发布审批/撤销/列表独立开关；关闭时三写工具 `scope="global"` 仅申请发布已有合格记录的请求被拒绝。 |
| `global_publication.approvers` | `{}` | 按源项目独立配置的发布审批者 `agent_id` 表（如 `[global_publication.approvers] proj = ["publisher-a"]`）；不从 `verification.reviewers` 推导。审批、撤销、列表均要求可信主体与匹配项目绑定；禁止自批；撤销记录撤销人/依据/版本，重放不恢复。 |
| `clients.claude_config_dir` | home 下的 `.claude` | 覆盖 Claude Code 配置目录；留空使用 `~/.claude`。 |
| `clients.pi_agent_dir` | home 下的 `.pi/agent` | 覆盖 pi agent 配置目录；留空使用 `~/.pi/agent`。 |
| `clients.claude_desktop_config_path` | home 下的 OS 常规路径 | 覆盖 Claude Desktop 配置文件路径；留空使用 `~/AppData/Roaming/Claude/claude_desktop_config.json`（Windows）或 `~/Library/Application Support/Claude/claude_desktop_config.json`（macOS）。如 AppData/known folder 重定向到其他位置，请显式填写完整路径；Linux 不自动探测 Claude Desktop。 |
| `diagnostics.workspaces.max_roots` | `1000` | `doctor --workspaces` 最多读取/探测的已有根数量；至少 1。 |
| `diagnostics.workspaces.max_candidates` | `200` | 最多输出的候选数量；只有找到额外候选或其他预算耗尽时报告 partial。 |
| `diagnostics.workspaces.timeout` | `10s` | 工作区诊断总时间预算，Go duration 格式且必须为正数。 |
| `mcp_http.enabled` | `false` | 为 true 时 `mnemos serve` 启动 loopback Streamable HTTP MCP；也可用 `serve --mcp-http ADDR` 显式启用。该模式不接受 `access.managed = true`。 |
| `mcp_http.listen_addr` | `127.0.0.1:18765` | 只接受显式 `127.0.0.1:<port>`；通配地址、主机名与 IPv6 监听在加载/启动时拒绝。 |
| `mcp_http.session_timeout` | `30m` | 有状态 Streamable HTTP 传输空闲超时，必须为正 Go duration；业务会话记录不会因此被关闭。 |
| `mcp_http.allowed_agents` | 空（动态放行） | 留空或 `[]` 时启动不拒绝，`/mcp/<Bot 标识>` 对任意满足校验规则的合法英文标识按需线程安全地懒加载/复用独立固定身份并服务；非法标识返回 HTTP 404。显式配置非空列表时只允许列表内的标识，未登记合法标识也返回 HTTP 404。每个标识均仅允许小写字母/数字/`-`/`_`，首字符为 `[a-z0-9]`，长度 1..64；空值、`default`、大写、空格、斜杠、`.`/`..` 与重复项在加载/启动时拒绝。固定 HTTP 模式下同项目跨 Bot 仅只读共享正式的 `curated` 知识，写入与会话仍严格隔离；不采用服务启动目录作为默认 `project`。`/healthz` 的 `routing_mode` 返回 `dynamic` 或 `allowlist`，`registered_identities` 与 `loaded_identities` 返回白名单数或已加载动态身份数；同一响应的 `write_stats` 提供低基数脱敏写入统计（请求数、延迟桶/累计微秒、new/deduped/replayed/rejected/conflict/commit_unknown、commit_succeeded、response_serialized/response_serialize_failed、response_send_ok/response_send_failed/response_send_unknown、response_host_confirmed/response_host_unknown、publication_requests/publication_submitted/publication_rejected/publication_replayed/publication_unknown，以及兼容别名 response_ok/response_failed；未知发送或宿主确认不计为成功），不记录内容、事件键、动作输入、私聊或凭据。固定 HTTP 写工具的 `session_id` 必须属于该固定 Bot 且绑定目标项目，`agent_id` 冲突或项目/会话不一致在提交前拒绝并计入 rejected。 |

`serve --http` 与 `[mcp_http] enabled = true` 或 `serve --mcp-http` 互斥，同时给出会直接报错退出而不会静默忽略显式 HTTP 标志。`serve --log-file <path>` 由服务端在运行期持续轮转日志（含 slog 与 Go 层 stdout/stderr）：`--log-max-bytes` 默认 20 MiB（单文件上限），`--log-max-archives` 默认 5（`.1`..`.5` 归档，旧归档自动淘汰），`--log-level` 默认 `info`。`scripts/start-mnemos-http.ps1` 与 `scripts/stop-mnemos-http.ps1` 用进程专属 Windows 命名事件触发优雅退出并等待在途请求，超时后才强制结束进程。

原生笔记的同步、作用域、读取校验和生命周期隔离见 [NATIVE_MEMORY.md](NATIVE_MEMORY.md)。
默认知识项目与 checkpoint/resume 工作区身份的区别见 [PROJECT_IDENTITY.md](PROJECT_IDENTITY.md)。

普通 `delivery_events` 只记录时间、渠道、agent/项目、候选和展示 ID、字符数以及宿主确认状态，不包含原始输入。只有实验启用且对应的 `collect_*` 开关打开时，原始 prompt、命令或路径才以 `experiment_inputs` 单独存储；每条记录关联事件 ID 和到期时间。单项超过 32 KiB 时跳过。到期输入在后续投递事件写入或运行 `mnemos prune` 时清理，普通统计事件保留。盲标导出只能写入显式配置的 `experiment.export_path` 目录。

配置投影 `mnemos config --client pi` 只输出非密钥字段：协议版本、自动集成开关、连续性开关、检索模式和实验开关。它不会打开数据库或初始化 embedding provider，也不暴露原始输入、导出路径、Claude 根目录或密钥。正常 `mnemos config` 会显示解析后的完整配置，因此输出可能包含服务或 provider 密钥；分享日志前先检查并遮蔽密钥。

`core`/`maintenance` 是启动时固定的 MCP 发现面，不是账号 ACL。`core` 注册 `session_start`、`session_end`、`search`、`get_many`、`save`、`correct`、`convention`、`checkpoint` 和 `resume_context`；profile 不会在进程运行中变化。需要高级 MCP 操作时设 `[mcp].profile = "maintenance"` 后重启。Pi adapter 会缓存 direct-tool 元数据；只切换 TOML profile 后，可在同一 Pi 会话运行 `mcp({ connect: "<Mnemos server name>" })` 或 `/mcp-adapter reconnect <server name>`，按 `/mcp-adapter` 显示的名称刷新列表和缓存。改了 Pi package 或 adapter 配置文件后再运行 `/reload`。使用 `core` 的活动宿主仍可通过 JSON CLI 桥接执行显式维护决策：

```text
mnemos maintenance list --limit 20
mnemos maintenance evidence --id CANDIDATE_ID
mnemos maintenance resolve --payload '{"candidate_id":"CANDIDATE_ID","resolved_by":"REVISION_ID","why_better":"The revised rule predicts this concrete case will now succeed."}'
mnemos maintenance dismiss --payload '{"candidate_id":"CANDIDATE_ID","reason":"The counterexample was a one-off and the rule still holds."}'
```

CLI 只验证必填字段与长度，并复用 MCP 同一决策服务；是否有足够证据以及是否应该修改知识由活动宿主 agent 判断。没有会话时不会唤醒 agent，也不会自动作语义 resolve/dismiss。安装、改配置、备份和迁移必须由明确任务或已配置策略授权；会话启动的机会维护不会自行做这些管理操作。

需要升级数据库 schema 时，由获明确授权的 Maintenance Agent 先调用现有一致性备份能力，再执行迁移。普通启动与每次会话开始不创建额外数据库快照；离线交付包不携带用户设置、凭据或 provider 密钥。

`examples/hooks/` 中的 HTTP hook 使用 Python 3.11+ 标准库 `tomllib` 和 `urllib`，从同一个 `config.toml` 读取 `[server].http_addr` 与 `[server].api_key`。可通过 `--config <绝对路径>` 选择文件，并通过 `--project <名称>` 显式给出 legacy project label；没有该参数时从 Git root 或当前目录派生名称。JSON 用标准库编码，包含引号或换行的文件名/提交正文不会拼接进 JSON 字符串。hook 示例不读取产品环境变量，也不增加第三方依赖。

## 迁移旧环境设置

旧版文档曾建议用环境变量选择二进制、关闭自动 hooks、传递 API key 或定位客户端目录。新版忽略这些产品设置环境变量。把配置迁入 TOML，再重启对应宿主；操作系统自身的 `HOME`/`PATH` 仍负责常规程序发现，Mnemos 不把它们当作产品开关。

| 旧环境变量 | 新位置 |
| --- | --- |
| `MNEMOS_CONFIG` | 改用命令前缀 `mnemos --config <绝对路径> <命令>`。 |
| `MNEMOS_DISABLED` | `[integration] disabled = true`。 |
| `MNEMOS_CONTINUITY` | `[continuity] enabled = true`。 |
| `MNEMOS_API_KEY` | `[server] api_key = "…"`；HTTP 服务配置使用同一文件。 |
| `MNEMOS_BIN` | 在安装器或 pi 的 `mcp.json` 路由中配置可执行文件；不要通过环境变量给 hooks 指定另一份二进制。 |
| `CLAUDE_CONFIG_DIR` | `[clients] claude_config_dir = "…"`。 |
| `PI_CODING_AGENT_DIR` | `[clients] pi_agent_dir = "…"`。 |
| `APPDATA` 重定向带来的旧路径依赖 | `[clients] claude_desktop_config_path = "…"`；Mnemos 不读该变量来重定向路径。默认使用 home 下的常规 Windows `AppData/Roaming` 路径；若用户文件实际位于重定向目录，应在 TOML 中写完整绝对路径。 |

示例：

```toml
[integration]
disabled = true

[continuity]
enabled = true

[clients]
claude_config_dir = "D:/Users/alex/.claude"
pi_agent_dir = "D:/Users/alex/.pi/agent"
```

绝对配置路径也应写入安装后的 MCP/hook 命令，避免不同工作目录加载不同数据库。显式 `--config` 指向不存在文件会失败；只读投影和 `doctor --workspaces` 在隐式默认配置不存在时使用内置默认值且不创建文件。
