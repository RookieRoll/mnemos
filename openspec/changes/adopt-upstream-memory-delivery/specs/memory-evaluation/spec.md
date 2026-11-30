# Spec Delta

## ADDED Requirements

### Requirement: Delivery comparison reports evidence and limits
push/index 对照 SHALL 标识代码与配置版本、统计窗口、每组会话与提示数量、hook 覆盖率、注入成本及结果区间。记忆标题在回复中的提及 SHALL 明确标为代理指标。

#### Scenario: Coverage is incomplete
- **WHEN** 任一实验组的用户提示 hook 覆盖率低于 80%
- **THEN** 报告指出覆盖不足并停止胜出判定

#### Scenario: Version changed within the window
- **WHEN** 一个统计窗口混入不同投递策略版本
- **THEN** 报告分开这些数据或声明无法比较
