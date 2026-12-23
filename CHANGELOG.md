# Changelog

本文件记录 SuperADE 的对外可见变更，格式遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。版本口径与发版流程见
[docs/versioning.md](docs/versioning.md) 与 [docs/release-process.md](docs/release-process.md)。

## [Unreleased]

### Added

- `superade version` / `superade version -json`：构建版本、提交、构建时间与平台可机器读取。
- `make dist`：darwin/linux × amd64/arm64 四平台交叉编译产物与 `sha256` 校验和。
- 发布的 GitHub Actions 工作流（`v*` tag 触发，产出草稿 Release）。
- 贡献、安全披露、架构说明与 PR/issue 模板等公开仓库配套文档。

### Changed

- README 重写：首屏给出定位、真实命令输出与项目结构，快速开始可完整复制。
- CI 的 Go 版本改读 `go.mod`，不再在工作流里手写版本号。

## [0.1.0] - 2026-12-23

首个可运行里程碑（Phase 1 · M4 闭环脚手架）。此版本尚处于 0.x：API 与库表可能随规格演进，
但破坏性变更一定在本文件中单独列出并给出迁移步骤。

### Added

- **持久层**：pgx v5 连接池 + sqlc 生成查询（`migrations/` 46 张表），内嵌迁移执行器与
  PostgreSQL 17 往返验证。
- **领域 API**（`/api/v1`）：workspace / project / issue / comment / run 的 REST 读写。
- **run 状态机落库**：14 个状态与迁移边是 `internal/domain` 的单一真相源；越级、跳步、终态回写
  一律 409 `illegal_transition`；进 `review` 必须过证据核验且证据不可自证；证据门拒绝时 run 落
  `blocked` 并释放租约，同时仍返回 409。
- **租约与 fencing**：占用态写入必须携带单调递增的 `lease_epoch`，旧代次 409 `fenced`；
  过期租约由 `POST /api/v1/runs/recover-expired` 按状态机回收。
- **审计事件脊柱**：每次写都在同一事务内追加链式事件（`HMAC-SHA256(chain_key, prev_hash || 事件)`），
  以 workspace 的 `chain_head` 行锁串行化。
- **身份与授权**：JWT 登录、邀请、成员角色；`authz.RBAC` 一处定义权限矩阵，`done`/`merge`/`review`
  仅 human 可做；`human_override` 仅空间 admin/owner 且强制写审计链。
- **评论触发**：意图（`assign`/`steer`/`block`/`wake`/`notify`/`pass_on`…）在服务端映射成动作，
  结果与评论同事务落 `trigger_outcome`。
- **keystore**：`jwt`/`chain`/`data` 三把密钥从文件（0600）或环境变量注入；有库却缺 `chain`
  密钥时 server 拒绝启动，而不是用公开默认值把审计链做成摆设。
- **CLI**：`superade init` / `superade login` / `superade migrate up|down|ls` 与 `scripts/first-run.sh`
  首启引导。

[Unreleased]: https://github.com/MisonL/superade/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/MisonL/superade/releases/tag/v0.1.0
