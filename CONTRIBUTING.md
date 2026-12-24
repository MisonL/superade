# 贡献指南

SuperADE 采用 clean-room 方式从零实现，许可证为 AGPL-3.0。参与前请先读
[README](README.md)、[docs/architecture.md](docs/architecture.md) 与
[docs/versioning.md](docs/versioning.md)。

## 环境

- Go 版本以 `go.mod` 为准（当前 1.27.3；MyGo 桌面依赖抬上来后全仓统一）。
- PostgreSQL 17（本地集成测试）。`sqlc v1.30.0`（改了 `db/queries/` 或 `migrations/` 时需要）。
- 本机可用的 Docker（跑 `postgres:17` 做集成测试）。

## 本地检查（与 CI 一致）

```sh
gofmt -l .                      # 必须为空
go vet ./...
go build ./...
go test ./...                   # 不带 SUPERADE_TEST_DATABASE_URL 时 PG 集成用例会 skip
# 带库跑集成（本地起一个临时 PG17）:
docker run --rm -d --name superade-pg -p 5432:5432 \
  -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=superade_test postgres:17
SUPERADE_TEST_DATABASE_URL='postgres://postgres@localhost:5432/superade_test?sslmode=disable' go test ./...
docker stop superade-pg
```

改了 `migrations/` 或 `db/queries/`：`make sqlc` 重新生成 `internal/store/sqlc/` 并把生成物一起提交
（CI 会跑 `sqlc vet` 与 `sqlc diff` 校验未漂移）。新迁移按 `migrations/NNNN_name.{up,down}.sql`
编号顺延，必须自带可执行的 `down`。

## 提交与 PR

- 一个 PR 一件事；分支从 `main` 切出，合入走 PR，不直接推 `main`。
- 提交信息用 Conventional Commits 前缀：`feat:`、`fix:`、`docs:`、`refactor:`、`test:`、`chore:`。
- 描述写清：改了什么、为什么、怎么验证、风险与回滚、关联 issue。
- **对外可见的变更必须在 `CHANGELOG.md` 的 `[Unreleased]` 里加一条**（保持 Keep a Changelog 分类），
  破坏性变更单独标出并写迁移步骤。
- 不在仓库里放密钥、`.env`、本机构建缓存或大二进制；测试用假凭据一律带 `*-pass*` / `*test*` 字样，
  以免被密钥扫描误报（见 `.gitguardian.yaml`）。
- 遵循现有代码风格，不要顺手全量格式化无关文件。

## 安全

发现安全问题按 [SECURITY.md](SECURITY.md) 私密报告，不要开公开 issue。
