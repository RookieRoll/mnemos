# Spec Delta

## Purpose

提供可选的标题目录，让 agent 在有限的启动上下文中发现记忆，并在确认相关后从同一作用域读取正文。

## ADDED Requirements

### Requirement: Retrieval mode is explicit
配置 SHALL 支持保留现有逐提示投递的默认模式及可选标题索引模式。未识别的模式 SHALL 在配置校验时失败。

#### Scenario: Existing configuration has no mode
- **WHEN** 原配置未设置检索模式
- **THEN** 逐提示投递行为保持一致

#### Scenario: Index mode is selected
- **WHEN** 会话以标题索引模式启动
- **THEN** 启动上下文包含有预算的标题目录，逐提示 hook 不注入检索正文

### Requirement: Index respects scope and context budget
标题目录 SHALL 只包含当前 agent 可见的当前项目和全局记忆，并与其他启动内容共同遵守最终预算及优先级。

#### Scenario: Other project has a matching title
- **WHEN** 另一项目的记忆标题匹配当前任务
- **THEN** 该标题不出现在目录中

#### Scenario: Recovery and pinned items use most of the budget
- **WHEN** 恢复和 pinned 内容消耗了启动预算
- **THEN** 目录只展示能完整放入剩余预算的项

### Requirement: Index entries can be opened safely
每个目录项 SHALL 带有能在同一读取作用域中解析的标识。短标识的歧义 SHALL 报错，不得读取错误记忆。只展示标题 SHALL 不计作正文投递。

#### Scenario: Handle is ambiguous
- **WHEN** 短标识在可见作用域内对应多条记忆
- **THEN** 读取请求报告歧义并要求使用完整标识

#### Scenario: Title is shown but body is not opened
- **WHEN** 目录展示一条标题
- **THEN** 投递日志不声称该记忆正文已被展示
