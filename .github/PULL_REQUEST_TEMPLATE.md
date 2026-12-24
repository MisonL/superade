## 改了什么

<!-- 一两句说清改了什么、为什么。关联 issue: Closes #N / Refs #N -->

## 怎么验证

<!-- 贴命令与结果；UI 改动附截图。集成测试是否在 PostgreSQL 17 上跑过 -->

- [ ] `gofmt -l .` 为空
- [ ] `go vet ./...` / `go build ./...` / `go test ./...` 通过
- [ ] 改了 migrations 或 db/queries 时 `make sqlc` 且生成物已提交
- [ ] 对外可见变更已在 `CHANGELOG.md` 的 `[Unreleased]` 加条目

## 风险与回滚

<!-- 是否有破坏性变更（API/库表/配置）、怎么回滚 -->

## 评审人请看

<!-- 希望重点看哪几处 -->
