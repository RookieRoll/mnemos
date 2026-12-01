# Spec Delta

## ADDED Requirements

### Requirement: Alternative memory channels share final selection rules
标题索引和 cue 上下文 SHALL 与现有投递一起应用完整项预算、安全告警、确定性去重及准确的最终投递引用。标题目录中的正文 SHALL 仅在显式读取后计作正文交付。

#### Scenario: Cue and ordinary recall select the same memory
- **WHEN** 一次宿主调用的两个渠道选中同一记忆
- **THEN** 最终上下文中只出现一次；仅可信回执确认展示时记录一次投递引用

#### Scenario: Header consumes the budget
- **WHEN** 标题目录或 cue 的提示语占用剩余预算
- **THEN** 超预算项不展示，也不记录为已投递

#### Scenario: Selected output has no receipt
- **WHEN** 上下文已选择或写出但没有可关联的可信宿主回执
- **THEN** 不记录展示引用或启动展示冷却
