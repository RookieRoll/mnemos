# Proposal

## Why

上游在共同祖先 `abcea37` 之后增加了按动作触发、按标题读取、投递实验和 Claude 自动记忆搜索。本地 fork 已扩展检索、会话与配置契约，需要把有价值的行为转成适配本地架构的规格，再决定各能力的实施时机。评估依据见 `docs/research/2026-11-upstream-adoption.md`，对比上游 `2c126aa` 与本地 `bb5d8e0`。

## What Changes

- 为记忆增加可验证的命令与路径 cues，在 Claude 工具结果后的下一次模型请求提供适用规则。
- 增加可选的标题索引投递模式，允许在当前作用域内按需读取正文。
- 扩展投递观测，并规划可选的 push/index 随机对照、盲标抽样和报告。
- 增加可选的 Claude Code 自动记忆只读索引，作为独立来源检索。
- 统一默认知识项目归类，保留工作区会话续接的独立身份。
- 为纳入的存储结构追加新迁移，并验证现有 fork 数据库的升级路径。

## Capabilities

### New Capabilities

- `memory-action-cues`：记忆 cue 的写入、匹配、投递和管理。
- `memory-title-index`：可选标题索引模式和作用域内按需读取。
- `delivery-experiment`：投递决策观测、可选对照分组及报告。
- `native-memory-index`：Claude Code 自动记忆的可选只读检索。
- `knowledge-project-resolution`：默认知识项目的仓库归类规则。

### Modified Capabilities

- `memory-context-delivery`：标题索引与 cue 投递须遵守现有预算、安全和真实投递引用契约。
- `memory-evaluation`：增加基于真实投递与盲标结果的对照评估要求。
- `runtime-configuration`：明确 pi 的五字段 v1 非秘密配置投影及兼容边界。
- `pi-integration`：明确配置兼容性、启动投递和工具事件路由。

## Impact

涉及 `cmd/mnemos` 的 hook 和 CLI、`internal/mcp`、`internal/prewarm`、`internal/memory`、`internal/storage`、配置加载和 pi 适配器。新增结构使用 `0012` 之后的 SQLite 迁移，不修改历史迁移。无新增 Go 依赖。现有配置缺省行为、core/maintenance 工具集合、文件配置权威性和连续性工作区身份继续适用。
