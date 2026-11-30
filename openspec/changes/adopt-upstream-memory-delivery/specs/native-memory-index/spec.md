# Spec Delta

## Purpose

在用户显式启用后，以独立且可重建的只读索引检索 Claude Code 自动记忆，并保留其来源和作用域信息。

## ADDED Requirements

### Requirement: Native indexing is explicit and source-preserving
原生记忆索引 SHALL 默认关闭，仅从文件配置指定的根目录读取，且 SHALL 不修改源笔记。

#### Scenario: Feature is disabled
- **WHEN** 配置未启用原生记忆
- **THEN** 搜索结果不含原生笔记，源目录不被扫描

#### Scenario: Note changes or disappears
- **WHEN** 已索引笔记修改或删除后执行同步
- **THEN** 搜索反映新内容或不再返回已删除笔记

### Requirement: Native results remain separate and scoped
搜索 SHALL 将原生笔记作为独立来源返回，标示项目、配置根目录和更新时间。跨项目查找 SHALL 由调用者显式选择，读取 SHALL 应用相同根目录与项目边界。

#### Scenario: Another project contains a matching note
- **WHEN** 当前查询没有显式选择跨项目
- **THEN** 另一项目的笔记不出现在结果中

#### Scenario: Another configuration root contains a matching note
- **WHEN** 查询限定一个配置根目录
- **THEN** 其他根目录的笔记不能通过搜索或按 ID 读取

### Requirement: Native content is safe to present
原生笔记正文 SHALL 通过现有安全扫描和输出预算，且 SHALL 不参与 Mnemos 记忆的衰减、提升、合并或导出。

#### Scenario: Indexed note contains instruction-like text
- **WHEN** 该笔记被选入响应
- **THEN** 响应保留来源和扫描告警，并符合输出预算
