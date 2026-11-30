# Spec Delta

## Purpose

让同一仓库的子目录和关联工作树共享默认知识项目，同时保持会话续接使用独立工作区身份。

## ADDED Requirements

### Requirement: Default project follows repository identity
未显式提供知识项目时，入口 SHALL 从当前目录解析仓库归类。显式项目值 SHALL 优先，已有记忆的项目值 SHALL 不被改写。

#### Scenario: Work happens in a repository subdirectory
- **WHEN** 自动入口在仓库子目录运行且没有显式项目
- **THEN** 记忆使用该仓库的默认知识项目

#### Scenario: Project is explicit
- **WHEN** 调用者显式给出项目
- **THEN** 该值用于知识作用域

### Requirement: Knowledge project does not confer continuity ownership
共享知识项目 SHALL 不合并不同工作树或克隆的会话身份；非 Git 目录 SHALL 继续遵守显式工作区绑定规则。

#### Scenario: Linked worktree shares knowledge
- **WHEN** 主 checkout 和 linked worktree 使用同一默认知识项目
- **THEN** 两者仍不能互相自动恢复未授权的会话进度

#### Scenario: Non-Git directory is used
- **WHEN** 当前目录不属于 Git 仓库
- **THEN** 不凭目录 basename 推断其他工作区的续接身份
