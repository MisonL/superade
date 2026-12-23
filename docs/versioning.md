# 版本号体系

## 口径

- 语义化版本 `MAJOR.MINOR.PATCH`（[SemVer 2.0](https://semver.org/lang/zh-CN/)）。git tag 是唯一的真相源，
  写作 `v0.2.1`、`v0.3.0-rc.1`；仓库里不维护版本号常量，代码中的版本由构建时注入或从模块信息读回。
- **0.x 阶段**：`MINOR` 可能含不兼容变更，但每一条都必须写进 `CHANGELOG.md` 的「Changed / 迁移步骤」。
  1.0 之后按标准 SemVer 执行。
- 预发布：`vX.Y.Z-rc.N` / `-beta.N`；打到 `main` 的合并不会自动发版，发版动作见
  [release-process.md](release-process.md)。

## 版本从哪来

| 场景 | 来源 | 结果示例 |
| --- | --- | --- |
| 发布产物（CI 或 `make dist`） | `-ldflags -X internal/version.Version=<tag>` | `superade v0.2.1 commit=abc1234 ...` |
| `go install github.com/superade/superade/cmd/cli@v0.2.1` | `runtime/debug.ReadBuildInfo` 的模块版本 | `superade v0.2.1 ...` |
| `go build ./...` / `go run` | VCS 构建信息（`vcs.revision` / `vcs.time`） | `superade v0.0.0-20261223...-2b6494f+dirty commit=...` |
| 没有任何 VCS 信息 | 兜底 | `superade dev ...`（明确告诉你不是发布版） |

`superade version -json` 输出 `version / commit / date / go_version / platform / dirty`，
daemon 的 `User-Agent` 用同一份信息（`superade/<version> (<go>) (<os>/<arch>)`）。

## 哪里写版本号

只有当它属于"对外合同的某一部分"时才写，否则一律引用 tag：

- `CHANGELOG.md` 的 `## [X.Y.Z] - YYYY-MM-DD` 段与底部链接；
- GitHub Release（由 tag 触发、正文来自 `CHANGELOG` 对应段）；
- 文档里的安装命令建议写 `@latest` 或明确的 `@vX.Y.Z`，不要写"当前版本是"。
