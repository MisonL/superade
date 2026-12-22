# SuperADE

面向超级个人用户与国内企业团队的 AI 数字员工研发协作环境。纯开源、AGPL-3.0、无商业化。
后端 / daemon / CLI 全部使用 Go；Web 端 TypeScript + React + Next；桌面端 MyGo；移动端后置。

## 状态
Phase 1（M1）脚手架。本仓库当前为可编译的骨架：核心领域模型、授权入口、事件脊柱（HMAC 审计链）、
Harness 适配接口、内嵌数据库迁移与迁移执行器；持久层已接通 pgx 连接池，查询由 sqlc 从
`db/queries/` 生成（DDL 见 `migrations/`，45 张表）。

## 构建与测试
    make build       # 编译 server / daemon / cli
    make test        # 单元测试；未设置 SUPERADE_TEST_DATABASE_URL 时跳过 PG 迁移往返测试
    make vet
    make sqlc        # sqlc generate + vet（需 sqlc v1.30.0，生成代码入库）
    make sqlc-check  # 校验生成代码未漂移（CI 同款）

`internal/store/sqlc/` 由 sqlc 从 `migrations/0001_init.up.sql` 与 `db/queries/` 生成，勿手改。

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
