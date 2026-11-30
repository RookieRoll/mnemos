# Spec Delta

## Purpose

让保存的记忆在匹配的命令或文件编辑前及时出现，并使规则的创建、匹配和投递可检查、可重试。

## ADDED Requirements

### Requirement: Cues are validated and scoped
写入接口 SHALL 接受命令和路径 cue，拒绝无效表达式，且 SHALL 保留记忆所属 agent 和项目的可见性边界。

#### Scenario: Invalid cue on save
- **WHEN** 保存请求包含无效 cue
- **THEN** 整个请求失败，记忆及其 cue 关联均不写入

#### Scenario: Another scope has a matching cue
- **WHEN** 另一 agent 或非当前项目的记忆带有匹配 cue
- **THEN** 当前调用不展示该记忆

### Requirement: Eligible cues fire before an action
命令和路径 cue SHALL 在对应动作执行前匹配。失效、过期或隔离的记忆 SHALL 不进入候选。

#### Scenario: Command includes options
- **WHEN** `cmd:git commit` 遇到 `git -C repo commit -m x`
- **THEN** 对应记忆进入候选

#### Scenario: File path matches a glob
- **WHEN** 文件编辑路径匹配 `path:**/migrations/*.sql`
- **THEN** 对应记忆进入候选

#### Scenario: Memory is no longer live
- **WHEN** cue 关联的记忆已退役或处于 raw tier
- **THEN** 该 cue 不触发投递

### Requirement: Cue delivery is bounded and truthful
投递 SHALL 使用宿主支持的实际上下文通道，遵守扫描和完整项预算，且仅对实际展示的记忆记录投递与冷却。

#### Scenario: Two matching rules exceed the budget
- **WHEN** 两条规则匹配但只有第一条的完整表示适合预算
- **THEN** 只展示并记录第一条，第二条在之后仍可触发

#### Scenario: Host cannot inject pre-tool context
- **WHEN** 宿主的预工具事件不能把文本送到模型
- **THEN** 该事件不声称规则已交付或启动冷却

### Requirement: Cues are manageable
CLI SHALL 支持列出、添加、删除、导入和测试 cue，测试操作 SHALL 返回匹配结果而不记录投递。

#### Scenario: Test a command
- **WHEN** 用户用 CLI 测试一个命令
- **THEN** 返回当前作用域下会匹配的记忆和 cue，且不启动冷却
