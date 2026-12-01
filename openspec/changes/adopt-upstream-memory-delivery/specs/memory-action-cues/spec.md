# Spec Delta

## Purpose

让保存的记忆在匹配的命令或文件路径 PreToolUse 请求中被选出，并随该工具结果出现在下一次模型请求；规则的创建、匹配和投递均可检查、可重试。

## ADDED Requirements

### Requirement: Cues are validated and scoped
写入接口 SHALL 接受命令和路径 cue，拒绝无效表达式，且 SHALL 保留记忆所属 agent 和项目的可见性边界。

#### Scenario: Invalid cue on save
- **WHEN** 保存请求包含无效 cue
- **THEN** 整个请求失败，记忆及其 cue 关联均不写入

#### Scenario: Another scope has a matching cue
- **WHEN** 另一 agent 或非当前项目的记忆带有匹配 cue
- **THEN** 当前调用不展示该记忆

### Requirement: Cues match the submitted tool action and accompany its result
命令和路径 cue SHALL 根据 PreToolUse 收到的工具名、命令或路径及工作目录匹配。Claude Code 的 `hookSpecificOutput.additionalContext` SHALL 随对应工具结果提供给下一次模型请求；它不影响已经发起的动作，且 SHALL NOT 改写工具输入、权限决定或执行结果。失效、过期或隔离的记忆 SHALL 不进入候选。

#### Scenario: Command includes options
- **WHEN** Claude Code 的 PreToolUse 收到命令 `git -C repo commit -m x`，且 `cmd:git commit` 匹配
- **THEN** 对应记忆通过 `additionalContext` 随该命令的工具结果出现在下一次模型请求，提交命令和权限保持不变

#### Scenario: File path matches a glob
- **WHEN** Claude Code 的 PreToolUse 收到文件编辑路径 `src/migrations/0013.sql`，且 `path:**/migrations/*.sql` 匹配
- **THEN** 对应记忆通过 `additionalContext` 随编辑结果出现在下一次模型请求，编辑输入和权限保持不变

#### Scenario: No cue or ordinary recall matches
- **WHEN** 已发起的命令或文件路径没有匹配的有效 cue，且既有检索没有找到可展示记忆
- **THEN** 不返回上下文或展示引用、不启动冷却，工具输入和权限保持不变

#### Scenario: Memory is no longer live
- **WHEN** cue 关联的记忆已退役或处于 raw tier
- **THEN** 该 cue 不触发投递

### Requirement: Cue delivery is bounded and truthful
投递 SHALL 使用宿主支持的实际上下文通道，遵守扫描和完整项预算，且仅对实际展示的记忆记录投递与冷却。

#### Scenario: Two matching rules exceed the budget
- **WHEN** 两条规则匹配但只有第一条的完整表示适合预算
- **THEN** 只选择第一条进入输出；没有可信回执时两条均不因展示而冷却

#### Scenario: Host cannot make hook context available on a later request
- **WHEN** 宿主事件不能把 hook 文本附到工具结果或后续模型请求
- **THEN** 该事件不声称规则已展示或启动冷却

#### Scenario: Output lacks a trusted receipt
- **WHEN** hook 生成或写出 additionalContext，或工具执行成功，但没有可关联的可信宿主回执
- **THEN** 不记录展示引用或启动冷却，宿主确认保持 false

### Requirement: Cues are manageable
CLI SHALL 支持列出、添加、删除、导入和测试 cue，测试操作 SHALL 返回匹配结果而不记录投递。

#### Scenario: Test a command
- **WHEN** 用户用 CLI 测试一个命令
- **THEN** 返回当前作用域下会匹配的记忆和 cue，且不启动冷却
