# SuperADE

面向超级个人用户与国内企业团队的 AI 数字员工研发协作环境。纯开源（AGPL-3.0）、无商业化：
不设席位与配额门控，默认全解锁。后端 / daemon / CLI 全部 Go，单二进制交叉编译；Web 端
TypeScript + React + Next；桌面端 MyGo。

[![ci](https://github.com/MisonL/superade/actions/workflows/ci.yml/badge.svg)](https://github.com/MisonL/superade/actions/workflows/ci.yml)
[![go](https://img.shields.io/badge/go-1.27-00ADD8?logo=go&logoColor=white)](go.mod)
[![license](https://img.shields.io/badge/license-AGPL--3.0-blue)](LICENSE)
[![release](https://img.shields.io/github/v/release/MisonL/superade?display_name=tag&include_prereleases)](https://github.com/MisonL/superade/releases)

## 这是什么

SuperADE 把「人、AI 数字员工、代码库」放进同一个协作域：issue 经评论触发分配给 agent，
agent 在租约（lease）保护下执行 run，状态机、证据核验、审计链全部由服务端强制，人的
`review` / `merge` / `done` 动作只有 human 能做。

当前状态：Phase 1 进行中，P1a 垂直闭环与 P1b 团队化差异均已交付（特性矩阵见下节）。已落地 ——
46 张表的持久层（PostgreSQL 17 + sqlc）、身份与 RBAC、`/api/v1` 的 workspace / project / issue /
comment / run 领域 API、14 态 run 状态机落库与租约 fencing、HMAC 审计事件脊柱、评论触发映射、
keystore 三把密钥、首启 CLI 漏斗；P1b：Gitee 托管适配、第二 harness（Qwen Code）、飞书入站
（出站长连接）与回推、外部身份认领队列、Skills 最简集、MyGo 桌面开箱。

### 特性矩阵（P1a / P1b）

P1b（M3）各项均已交付，入口如下；端到端联合验收见
`internal/handler/mison37_m3exit_pg_test.go`（一条链：飞书群消息 → 建 issue → 认领 →
国产 harness 执行 → Gitee PR → CI 回读 → 人审 → 群回推）。

| 能力 | 状态 | 入口 |
| --- | --- | --- |
| 需求→run→证据→人审闭环（P1a） | 已交付 | Web 闭环 UI、`superade issue/run/review`、`internal/handler/e2e_pg_test.go` |
| 验收门分级：关键路径 Verifier 第二路评审 / 60 分钟降级留痕（M3.1，ADR-019） | 已交付 | `superade gate` 子命令、`POST /prs/{id}/gate/requests` 与 `/gate/requests/{id}/verdict`、判定目录 `internal/domain/acceptance.go`、`internal/service/mison39_gate_pg_test.go` |
| 治理地基：事件脊柱 / RBAC / 多租户 / 回调三要件（P1a） | 已交付 | `internal/audit`、`internal/authz`、`docs/observability.md` |
| 隔离执行与出网 allowlist（P1a） | 已交付 | `internal/daemon/isolation`、`internal/daemon` 单元目录 |
| run 工作副本回收（终态即收 / 孤儿巡检 / 手动 gc，ADR-010 §1） | 已交付 | `internal/daemon/gc`、`superade daemon gc --workdir <root> [--apply]`、`--gc-interval/--gc-retention` |
| 小团队 M2：看板 / 成本归因 / 通知收件箱（P1a 收尾） | 已交付 | `/dashboard/progress`、`/usage`、`/notifications`、`docs/architecture.md`（MISON-26/29 段） |
| Gitee 代码托管适配（P1b） | 已交付 | `internal/vcs/gitee*.go`、`POST /repos/{id}/verify`（host_kind=gitee）、契约测试 `internal/vcs/gitee_test.go`、`internal/handler/mison30_gitee_inbound_pg_test.go` |
| 第二 harness：Qwen Code（国产 CLI，P1b） | 已交付 | `internal/harness/qwencode.go`、`superade daemon start --harness auto|qwen-code|claude-code`、`superade doctor` 枚举本机 harness |
| 飞书入站：出站长连接事件 → 身份映射 → 建 issue（P1b） | 已交付 | `internal/integration/feishu`、`PUT/GET /integrations/feishu` + `/verify`、认领队列 `superade claim list|bind|dismiss` |
| 飞书回推（channel_binding 出站，P1b） | 已交付 | 关键节点自动回原 chat/话题（`internal/service/feishu_outbound.go`）、通知偏好页、`POST /integrations/feishu/test-message` |
| Skills 最简集（P1b Should） | 已交付 | `superade skill list|get|create|bind`、`/skills` 与 `/agents/{id}/skills`、run 注入（`internal/service/skills.go`）；绑定与已绑定技能的正文修订只由空间 owner/admin 真人操作（`skill.bind_manage`，MISON-46） |
| MyGo 桌面开箱（内置 daemon / WebView 降级，P1b） | 已交付 | `make desktop`、`superade-desktop run|doctor`、`internal/desktop`、README 桌面小节 |

真实构建输出（示例为打 tag 后的发布构建；本地裸构建会显示 commit 与 `-dirty`）：

```console
$ make build && ./bin/superade version
superade v0.1.0 commit=abc1234 built=2026-12-23T08:00:00Z go1.27.3 linux/amd64

$ ./bin/superade version -json
{
  "version": "0.1.0",
  "commit": "abc1234",
  "date": "2026-12-23T08:00:00Z",
  "go_version": "go1.27.3",
  "platform": "linux/amd64",
  "dirty": false
}
```

## 快速开始

前置：Go（版本见 `go.mod`，当前 1.27.3——桌面开箱的 MyGo 依赖要求）、PostgreSQL 17（或 Docker）。

```console
# 1. 起一个本地 PostgreSQL 17（演示用 trust 认证，仅限本机）
docker run --rm -d --name superade-pg -p 5432:5432 \
  -e POSTGRES_HOST_AUTH_METHOD=trust -e POSTGRES_DB=superade_test postgres:17

# 2. 构建
make build

# 3. 迁移（迁移按序整文件执行、无版本表，-url 必须指向空库）
./bin/superade migrate -url 'postgres://postgres@localhost:5432/superade_test?sslmode=disable' up

# 4. 生成三把密钥（jwt / chain / data，各 32 字节、base64 编码）并起服务
export SUPERADE_KEY_JWT="$(openssl rand -base64 32)"
export SUPERADE_KEY_CHAIN="$(openssl rand -base64 32)"
export SUPERADE_KEY_DATA="$(openssl rand -base64 32)"
SUPERADE_DATABASE_URL='postgres://postgres@localhost:5432/superade_test?sslmode=disable' make run-server

# 5. 首启引导：建 owner 与个人空间，再登录
./bin/superade init --server http://127.0.0.1:8080 --email owner@example.com \
  --password 'choose-a-passphrase' --workspace demo --workspace-name 演示空间
./bin/superade login --server http://127.0.0.1:8080 --email owner@example.com --password 'choose-a-passphrase'
```

起 Web 界面（个人档最小闭环：登录/建项目/建需求/派 run/看 diff/审合并）：

```console
cd web
npm ci
SUPERADE_API_BASE=http://127.0.0.1:8080 npm run dev   # http://localhost:3000
```

首启在登录页切到「初始化」建 owner；已有账号直接登录。

完整自动走一遍首启漏斗（自己起 server、init、login、校验 `auth/me` 与重复 bootstrap 409）：

```console
SUPERADE_DATABASE_URL='postgres://postgres@localhost:5432/superade_test?sslmode=disable' \
  SUPERADE_KEY_JWT="$(openssl rand -base64 32)" \
  SUPERADE_KEY_CHAIN="$(openssl rand -base64 32)" \
  SUPERADE_KEY_DATA="$(openssl rand -base64 32)" \
  bash scripts/first-run.sh
```

## CLI（agent-first，SPEC-P1-03 §10）

```console
superade version | init | login | migrate up|down|ls
superade issue create|list|show        # 多行描述走 --description-file，不用 here-doc
superade sample                        # 一键建示例项目：项目 + 3 条带 DoR 验收与意图示例的需求
superade run list|show|log             # log = 转录回放（--tail 只看最后一段）
superade run cancel|interrupt          # 服务端下发取消/打断（--reason 进审计；返回当前态，终态等 daemon 回执）
superade review list|approve|reject    # reject 必须 --reason；评审门由服务端强制仅 user 可决策
superade claim list|bind|dismiss       # 外部身份待认领队列（飞书/Gitee 来件挂起后绑到成员）
superade skill list|get|create|bind    # 技能最简集：建技能、整组绑定 agent（run 注入正文；bind 需管理员真人 token）
superade daemon start                  # --harness auto|claude-code|qwen-code；agent token 走 SUPERADE_AGENT_TOKEN
superade daemon gc --workdir <root>    # 回收 run 工作副本：缺省 dry-run 列清单，--apply 才删；--retention 24h
superade doctor                        # 四查：server 可达、凭据有效、runtime 在线、本机 harness 枚举
```

输出契约全部机器可读：`--output json`（默认）成功为 `{"ok":true,"data":…}`，失败为
`{"error":{"code","message","recover"}}` 且非 0 退出（1 运行时/API 失败，2 用法参数错误）；
`--output text` 供人快速查看。token 只从登录态文件（`~/.superade/credentials.json`，0600）
或环境变量读取，不上命令行明文历史；`--server` / `--workspace` 缺省沿用登录态。
CLI 只走公开 `/api/v1` REST，不开特权通道——agent token 调 `review` 会如实收到服务端 403。

## 桌面（MyGo 开箱，P1b）

个人档桌面端（ADR-001 / ADR-015）：单个 Go 二进制把 server 与 embedded daemon
以子进程拉起并监管，Web UI 用系统 WebView 开原生窗口，检测不可用自动降级系统
默认浏览器——绝不白屏卡死。数据默认全本地（127.0.0.1 + `~/.superade/desktop`），
呼应「开箱即用 + 代码不出本机」。

```console
make build && make desktop       # 桌面需 Go >= 1.27（MyGo 依赖）；bin/superade-desktop
export SUPERADE_DATABASE_URL='postgres://postgres@localhost:5432/superade?sslmode=disable'
./bin/superade-desktop run       # 起本机 server（首启自动生成密钥，0600）+ 打开 UI
```

行为与配置：

| 项 | 说明 |
| --- | --- |
| 单实例 | 内核级文件锁；桌面被强杀后锁随进程消亡，重开自动回收残留子进程组 |
| 监管 | server/daemon 崩溃有界重启（10 分钟窗口 5 次，指数退避封顶 30s），超限停下并指向日志 |
| 日志/状态 | 归集 `~/.superade/desktop/logs/{server,daemon}.log` 与 `runtime.json`（0600） |
| WebView 检测/降级 | 系统 WebView 可用（macOS WKWebView / Linux WebKitGTK / Windows WebView2）则开原生窗口；否则降级 `xdg-open`/`open`/`rundll32` 打开 `--ui-url` 并在 CLI 给出指引。默认二进制未带窗口绑定时同样走降级 |
| embedded daemon | 配置 `SUPERADE_AGENT_TOKEN`（或写入数据目录 `agent-token` 文件，0600）后随桌面一起起；未配置则明示跳过与获取方式，不静默 |
| 前端选择 | `--frontend auto\|webview\|browser`（默认 auto；显式指定不可用时直接报错给指引，不静默换路） |
| 自检 | `superade-desktop doctor --output json`：二进制/端口健康/进程态/数据库/WebView 可用性/前端决策逐项 pass-fail |
| 停机 | Ctrl-C / SIGTERM 优雅停掉 server 与 daemon 后退出（Windows 无跨进程 SIGTERM，按终止处理） |

### 手工验收清单（GUI 不进 CI）

1. **启动**：`make build && make desktop`，起好 PostgreSQL 后跑 `./bin/superade-desktop run`——
   server 就绪提示出现，Web UI 打开（原生窗口或浏览器，取决于 WebView 检测）。
2. **窗口显示**：带 `-tags superade_mygo` 的桌面二进制 + 有 WebView 运行时：原生窗口加载
   Web UI；关闭窗口即优雅停止本机服务并释放单实例锁。
3. **降级路径**：用默认二进制（无 tag）或 `--frontend browser` 跑 run：CLI 打印降级原因，
   系统默认浏览器打开 UI；无图形会话时打印两路皆不可用的手动指引，前台不挂死。
4. **强杀后重开**：`kill -9` 桌面进程，直接重跑 `run`——锁已随进程释放，残留 server/daemon
   进程组被自动回收，服务重开恢复正常（首启生成物不重复创建）。

边界（后置，见 issue MISON-34）：不做自动更新、签名公证与安装包分发；桌面复用
`superade init/login/daemon/doctor` 的既有契约，不重写首启引导。

## 效率指标（SPEC-P1-01 §6，M2 起可采）

`GET /api/v1/metrics/summary` 汇总团队级效率与成本（可选 `?window=7d|30d|90d` 与
`?project_id=`，只统计调用者可见的数据——私有项目对非成员不计入任何指标）：

| 指标 | 口径 | 数据源 |
| --- | --- | --- |
| lead_time | issue.created_at → 交付 run 最新 approve 的 decided_at（秒，count/avg/p50） | issue ⋈ run ⋈ review_decision |
| first_pass_rate | 已交付 run 中从未被评审打回的占比 | review_decision（reject 存在性） |
| rework_rate | 已交付 run 中经历过 reject→重队列（attempt+1）的占比；另报打回总次数 | 同上 |
| review_wait | run.review_requested_at → approve.decided_at（末段；旧段被返工覆盖不虚构） | run ⋈ review_decision |
| per_project_cost | 按项目聚合的权威成本：终态核验 recost 优先，未知价只计数不按 0 入账 | run ⋈ run_usage ⟕ run_cost_check |

口径逐条注释在 `internal/service/metrics.go`，取数 SQL 在 `db/queries/metrics.sql`；
`GET /api/v1/templates/dor` 提供 DoR 验收模板（服务端化，Web 建需求表单读取预填），
`POST /api/v1/projects/sample`（或 CLI `superade sample`）一键建示例项目帮新装用户
理解「需求→run→评审→成本」闭环。M2 exit 联合 e2e（多成员一天流程 + 指标与手写 SQL
对账）见 `internal/handler/mison19_m2exit_pg_test.go`。

## 常用命令

```console
make build        # 编译 server / daemon / superade 到 bin/（注入版本信息）
make desktop      # 编译 bin/superade-desktop（MyGo 系统 WebView，Go >= 1.27；见 README 桌面小节）
make test         # 单元测试；未设置 SUPERADE_TEST_DATABASE_URL 时跳过 PG 测试
make test-db      # 含 PostgreSQL 17 迁移往返与落库契约测试
make vet          # go vet ./...
make sqlc-check   # 校验 sqlc 生成代码未漂移（CI 同款）
make dist         # 四平台交叉编译 + sha256 校验和 -> dist/
make clean        # 清掉 bin/ dist/
```

本地完整门禁（与 CI 一致）：`gofmt -l .` 为空、`sqlc vet && sqlc diff`、`go vet ./...`、
`go build ./...`、`go test ./...`（需 `SUPERADE_TEST_DATABASE_URL`）。详见 [CONTRIBUTING.md](CONTRIBUTING.md)。

## 项目结构

| 路径 | 说明 |
| --- | --- |
| `cmd/server` | HTTP/WebSocket 服务端（REST `/api/v1`、健康检查） |
| `cmd/daemon` | 跑在用户机器上的执行器：领取 run、执行 agent、上报证据 |
| `cmd/cli` | `superade` 命令行：version / init / login / migrate / issue / sample / run / review / daemon / doctor |
| `cmd/desktop` | `superade-desktop`：run / doctor / version（MISON-34 桌面开箱） |
| `internal/desktop` | 本机进程监管、单实例锁、WebView 检测/降级决策（依赖按 build tag 隔离） |
| `web/` | Web 端（Next.js + TypeScript + React）：闭环 UI、看板、路由预览、评审 |
| `internal/daemon` | daemon 客户端与 OS 级最小隔离（单元目录/env 洗除/出网 allowlist）；`gc/` 工作副本回收（旁车清单归属、终态即收、孤儿巡检与安全边界，MISON-40） |
| `internal/harness` | 执行 harness 适配（Claude Code / Qwen Code）与 registry 选型（`--harness auto`） |
| `internal/vcs` | 代码托管适配：GitLab / Gitee 客户端、webhook 验签与 provider 路由 |
| `internal/integration` | 外部生态协议：飞书出站长连接、事件规范化与自检（`feishu/`） |
| `internal/observability` | Prometheus 指标、结构化日志与脱敏（`/metrics`，详见 `docs/observability.md`） |
| `internal/domain` | 纯领域规则：run 状态机（14 态 + 守卫）、触发意图映射，不依赖 DB/HTTP |
| `internal/service` | 用例编排：同事务落业务写 + 审计事件 + 租约 |
| `internal/audit` | 审计事件脊柱：`HMAC-SHA256(chain_key, prev_hash ‖ 事件)` 链 |
| `internal/authz` | 授权矩阵 `RBAC`：`done/merge/review` 仅 human |
| `internal/identity` | 登录 / 邀请 / 成员 / agent token（JWT） |
| `internal/keystore` | `jwt` / `chain` / `data` 三把密钥的加载与信封加密 |
| `internal/handler` | 传输层：路由、JWT、workspace 作用域、审计、错误信封 |
| `internal/store` + `internal/store/sqlc` | pgx 连接池与 sqlc 生成查询（勿手改生成代码） |
| `internal/version` | 版本信息单一来源（ldflags 注入 + 构建信息回退） |
| `migrations/` | 内嵌 DDL 与迁移执行器（`0001_init` … `0003_issue_run_domain`） |
| `db/queries/` | sqlc 查询源文件 |
| `docs/` | [架构](docs/architecture.md) · [版本号体系](docs/versioning.md) · [发版流程](docs/release-process.md) |
| `scripts/` | 首启漏斗 `first-run.sh` 等脚本 |

依赖方向严格单向：`cmd/* → internal/handler → internal/service → internal/domain`，
基础设施（store / identity / audit）只由 service 调用。详见 [docs/architecture.md](docs/architecture.md)。

## 文档索引

- [CHANGELOG.md](CHANGELOG.md)：所有对外可见变更（Keep a Changelog）
- [docs/architecture.md](docs/architecture.md)：分层、目录职责、一次写请求的路径
- [docs/versioning.md](docs/versioning.md)：版本号口径（git tag 为唯一真相源）
- [docs/release-process.md](docs/release-process.md)：发版步骤与回滚约定
- [CONTRIBUTING.md](CONTRIBUTING.md)：本地开发、提交与 PR 规则
- [SECURITY.md](SECURITY.md)：漏洞私下报告方式与威胁模型边界

## 许可

[AGPL-3.0](LICENSE)。无商业化，无付费墙。
