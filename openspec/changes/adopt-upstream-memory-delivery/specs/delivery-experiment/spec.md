# Spec Delta

## Purpose

记录记忆投递决策的可核查统计，并允许在显式启用时比较逐提示推送和标题目录两种方式的效果。

## ADDED Requirements

### Requirement: Delivery decisions are observable
系统 SHALL 区分候选、最终展示和有可信宿主回执确认收到的内容，记录渠道、计数与字符成本。`host_confirmed` 只有在宿主接口提供明确且可绑定到该投递的确认信号时才可为 true；本地 hook 输出、写入成功、会话标识或其他本地准备结果均不构成确认，无回执时 SHALL 保持 false/未验证。观测失败 SHALL 不妨碍投递。

#### Scenario: Candidate is dropped by budget
- **WHEN** 候选记忆因预算未进入最终输出
- **THEN** 事件可记录候选，但展示集合不含该记忆

#### Scenario: Event writer fails
- **WHEN** 观测存储写入失败
- **THEN** 已选择的上下文仍可返回宿主

#### Scenario: Hook output has no host receipt
- **WHEN** Mnemos 生成或写出 hook 上下文，但宿主没有返回可信回执
- **THEN** 事件可以记录候选和输出字符成本，但展示引用为空、无展示冷却且 `host_confirmed` 保持 false

#### Scenario: Trusted host receipt confirms delivery
- **WHEN** 支持确认的宿主接口为某条投递返回明确且可关联到该投递的可信回执
- **THEN** 只将该回执覆盖的最终展示内容记录为 `host_confirmed = true`

### Requirement: Experiment assignment is stable and scoped
实验模式 SHALL 按同一宿主会话身份稳定分配 push 或 index，并保持该会话后续调用的一致性。缺失可靠宿主身份时 SHALL 不纳入实验。

#### Scenario: Duplicate startup
- **WHEN** 同一宿主会话重复执行启动 hook
- **THEN** 返回相同实验组

#### Scenario: No host identity
- **WHEN** 自动调用没有可验证的宿主会话身份
- **THEN** 不生成可计入实验的分组

### Requirement: Experiment data has an explicit collection window
完整实验 SHALL 显式配置采集内容、开始时间和保留策略。报告 SHALL 标明样本不足、hook 覆盖不足或实验组不平衡，且 SHALL 不据此给出胜出结论。

#### Scenario: Sample is below the threshold
- **WHEN** 任一组少于 40 个会话或 400 条用户提示
- **THEN** 报告显示不足条件且不给出胜出结论

#### Scenario: Delivery changes after experiment start
- **WHEN** 组内投递行为或评分门槛在窗口内变更
- **THEN** 新版本数据使用新的实验开始时间，与旧窗口分开报告

### Requirement: Labels and reports are reproducible
CLI SHALL 支持导出不暴露实验组和展示状态的盲标样本，并根据固定样本、标签和规则重复生成同一报告。

#### Scenario: Same labelled sample is scored twice
- **WHEN** 相同样本和标签被重复评分
- **THEN** 指标、区间和判定一致
