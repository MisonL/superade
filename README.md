# SuperADE

面向超级个人用户与国内企业团队的 AI 数字员工研发协作环境。纯开源、AGPL-3.0、无商业化。
后端 / daemon / CLI 全部使用 Go；Web 端 TypeScript + React + Next；桌面端 MyGo；移动端后置。

## 状态
Phase 1 进行中。已落地：核心领域模型、授权入口、事件脊柱（HMAC 审计链）、Harness 适配接口、
内嵌数据库迁移与迁移执行器；持久层接通 pgx 连接池，查询由 sqlc 从 `db/queries/` 生成
（DDL 见 `migrations/`，45 张表）。M4-B 起，issue / run 的领域服务与状态机已真正落库并对外提供 REST。

## 领域 API（M4-B）
`/api/v1` 下的 workspace / project / issue / comment / run 读写，规则一律在服务端强制（SPEC-P1-03）：

- **run 状态机**：14 个状态与迁移边是 `internal/domain` 的单一真相源；越级、跳步、终态回写都返回 409
  `illegal_transition`。进 `review` 必须带证据，且证据不可自证（`ci_mode=ci` 时无可信 CI 结果即
  `evidence_unverified`，无流水线的仓库降级为 `verified_by=daemon`）。被证据门挡下的 run 会落到
  `blocked` 并释放租约，同时仍返回 409 —— 拒绝是结果，不是空转。
- **人的专属动作**：`review` / `merge` / `done` 只有 user 能做，agent 与 system 走授权门即被拒。
- **租约与 fencing**：占用态的 agent 写入必须带 `lease_epoch`（TTL 45s，`/runs/{id}/lease/renew` 续租），
  旧代次一律 409 `fenced`；过期租约由 `POST /api/v1/runs/recover-expired` 按状态机回收
  （`claimed|preparing -> queued`、`working|interrupted -> orphaned`、`cancelling -> cancelled`）。
- **审计脊柱**：每次写都在同一事务里追加事件（`hash = HMAC-SHA256(chain_key, prev_hash || 事件 JSON)`，
  payload 先过 `jsonb::text` 规范化，保证写侧与读回侧字节一致），并以 workspace 的 `chain_head` 行锁
  串行化 —— 它同时保证 `issue.number` 不发号重复。
- **评论触发**：意图（`assign`/`steer`/`block`/`wake`/`notify`/`pass_on`…）在服务端映射成动作，
  结果落 `trigger_outcome`（`queued`/`coalesced`/`deferred`/`blocked`/`steered`/`passed_on`），与评论同事务。

身份与作用域沿用 M4-C：`Authorization: Bearer <JWT>` + `X-Workspace-ID`，判定统一走 `authz.RBAC`
（`done`/`merge`/`review`/`delete` 在矩阵里就是 user-only）；成功体 `{"data":...}`，错误体
`{"error":{code,message,details}}`。空间的创建/列举仍走 identity 路由（它会同时写 membership），
领域侧只保留 `PATCH`/`DELETE /workspaces/{id}`，避免出现"建了空间却没人是成员"。
issue 状态目录惰性补齐，因此不管空间是谁建的都能直接建需求。

server 需要 keystore 的三把密钥（`SUPERADE_KEY_FILE` 或 `SUPERADE_KEY_JWT/CHAIN/DATA`）：配了数据库
却缺 `chain` 密钥时拒绝启动，而不是用一把公开默认密钥把审计链做成摆设。

    SUPERADE_DATABASE_URL=... SUPERADE_KEY_FILE=./data/master.key make run-server
    scripts/first-run.sh   # 首启引导：建 owner 与个人空间

集成测试（迁移往返 + 状态机/租约/审计链落库 + REST 契约）需要 PostgreSQL 17：

    SUPERADE_TEST_DATABASE_URL='postgres://postgres@localhost:5432/superade_test?sslmode=disable' make test-db

## 构建与测试
    make build       # 编译 server / daemon / cli
    make test        # 单元测试；未设置 SUPERADE_TEST_DATABASE_URL 时跳过 PG 迁移往返测试
    make vet
    make sqlc        # sqlc generate + vet（需 sqlc v1.30.0，生成代码入库）
    make sqlc-check  # 校验生成代码未漂移（CI 同款）

`internal/store/sqlc/` 由 sqlc 从 `migrations/` 的 DDL 与 `db/queries/` 生成，勿手改。

数据库迁移与 PostgreSQL 17 往返验证：

    SUPERADE_TEST_DATABASE_URL='postgres://postgres@localhost:5432/superade_test?sslmode=disable' make test-db
    make migrate-up / make migrate-down   # 需 SUPERADE_DATABASE_URL

本地无 PostgreSQL 时可用容器（演示用 trust 认证，无密码）：
`docker run --rm -d -p 5432:5432 -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=superade_test postgres:17`。

## 设计文档
架构决策记录（ADR）与 Phase 1 实施规格见 Multica 工作区文档库：
- SPEC-P1-01 需求 PRD / SPEC-P1-02 数据模型 / SPEC-P1-03 接口·状态机·适配器 / SPEC-P1-04 决策锁定+建表 DDL+后端骨架
- ADR-001..018

## 许可
AGPL-3.0。详见 LICENSE。
