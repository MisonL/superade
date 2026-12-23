# 发版流程

发布是人工门：代码合并到 `main` 不等于发版。以下步骤由有写权限的人执行。

## 前置条件

- `main` 上 CI 全绿（`go vet` / `go build` / `go test` 含 PostgreSQL 17 集成 + 迁移往返）。
- `CHANGELOG.md` 的 `[Unreleased]` 已按 `Added/Changed/Fixed/Security/Deprecated/Removed` 归类，
  破坏性变更单独写出并给迁移步骤。
- 需要的数据迁移已在全新 PG17 上跑过 `up -> down -> up`（CI 已覆盖；手改迁移时本地也要跑）。

## 步骤

1. 在 `CHANGELOG.md` 把 `[Unreleased]` 改成新版本号并补日期，底部链接补一条；同时更新
   `[Unreleased]` 的 compare 链接指向新 tag。
2. 提交并开 PR 合入 `main`（提交信息 `chore(release): vX.Y.Z`）。
3. 打附注 tag 并推送：`git tag -a vX.Y.Z -m "vX.Y.Z" && git push origin vX.Y.Z`。
   tag 推送触发 `.github/workflows/release.yml`：四平台交叉编译 + 校验和 + **草稿 Release**。
4. 在 GitHub Releases 核对草稿：标题/正文来自 `CHANGELOG` 对应段，附四份 `.tar.gz` 与
   `superade_<tag>_checksums.txt`。确认无误后点 Publish。
5. 发布后从 Release 下载一个产物 `sha256sum -c` + `superade version` 复核，再在发布通知里给链接。

## 回滚

- **不要移动或删除已发布的 tag**。发错了就立刻发下一个 PATCH 版本（revert PR 后正常发版）。
- 草稿还没点 Publish 时可以直接删草稿改 tag 重新推（未公开前不构成已发布版本）。
- 二进制产物不需要回滚：本身份的数据库迁移都带 `down`，回退到上一个二进制前先按
  [versioning.md](versioning.md) 的迁移说明降级库结构。
