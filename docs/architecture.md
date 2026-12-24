# 架构说明

SuperADE 是 Go 单体：一个二进制 `superade-server` 提供 REST + WebSocket，`superade-daemon`
跑在用户/公司机器上执行 run，`superade` 是 CLI。依赖方向严格单向：

```
cmd/*            → internal/handler → internal/service → internal/domain
                                   → internal/audit   → internal/store/sqlc → PostgreSQL
                                   → internal/identity / authz / tenancy / keystore / crypto
```

| 目录 | 职责 |
| --- | --- |
| `internal/domain` | 纯领域模型与规则：run 状态机（14 态迁移边 + 守卫）、触发意图映射。不依赖数据库/HTTP |
| `internal/service` | 用例编排：同一事务内落业务写 + 审计事件 + 租约操作；状态机只能经由这里写库 |
| `internal/audit` | 审计事件脊柱：`Appender` 在事务内锁 `chain_head` 追加 `HMAC-SHA256(chain_key, prev_hash‖事件)` 链 |
| `internal/authz` | 授权矩阵 `RBAC`：一份 `verb → 角色/actor 类型` 表，`done/merge/review` 仅 human |
| `internal/identity` | 登录/邀请/成员/agent token（JWT），密钥来自 `internal/keystore` |
| `internal/tenancy` | 请求级 workspace 作用域注入与校验 |
| `internal/handler` | 传输层：路由、JWT 解析、作用域、授权收口、错误信封 `{"error":{code,message,details}}` |
| `internal/store` | 连接池打开、迁移执行器（嵌入 `migrations/`），`sqlc/` 为生成的查询代码，勿手改 |
| `internal/harness` | 执行 harness 适配接缝（Claude Code 等，M4-D 接入） |

## 一次写请求的路径

1. `handler.<Route>` → JWT 解析（`Require`）→ 作用域选定（`X-Workspace-ID` 或唯一成员关系）
   → `authz.RBAC.Decide` 授权。
2. `service.*`：`wsTx` 先 `SELECT … FOR UPDATE` 锁该 workspace 的 `chain_head`（同时串行化同一空间的
   写入，`issue.number` 发号不会撞），再做业务写。
3. 同一事务里 `audit.Appender.Append` 追加审计事件；提交即"业务变更与审计留痕"原子成立。
4. 状态机迁移唯一入口是 `service` 里的 transition 函数：先判边（`illegal_transition`），
   占用态再校验 `lease_epoch`（`fenced`），进 `review` 再过证据核验（`evidence_unverified`）。

## 项目可见性与仓库交汇（MISON-14）

- `project.visibility=private` 时，项目及其 issue/run/评论只对 **project_member**
  （`member_type/member_id` 与调用者匹配）可读；workspace owner/admin 是治理例外，
  system 主体（内部作业）与 run 的执行 agent（仅其名下 run）分别豁免。
  不可见与不存在一律同形 404 `not_found`，不泄露存在性。
- 成员管理（`GET|POST|DELETE /projects/{id}/members`）与仓库绑定
  （`GET|POST|DELETE /projects/{id}/repos`，天然幂等）仅 workspace owner/admin 可写；
  建项目者自动成为 `role=owner` 的成员，避免自锁。
- run 涉及的仓库：当 issue 所属项目声明了 `project_repo` 绑定时，登记 PR 与
  run.prepare 放行前都必须命中绑定（`repo_not_in_project`），且执行 agent 的
  `agent_reach_policy` 需授予该仓库（`repo_reach_denied`）；未声明绑定的存量
  项目行为不变。求值统一走 `service.ReachDecide` 单点。
- 以上每次实际写入同事务写事件脊柱（`project_member.add/remove`、
  `project_repo.bind/unbind`）；幂等重放不产生重复审计。

## 聚合与直读的可见性收窄（MISON-29）

- 看板三视图与成本归因（`GET /dashboard/progress`、`GET /usage?group=issue|
  agent|project`）在 SQL 内按调用者成员关系过滤：谓词与 `ListIssues` 完全同构
  （`admin_bypass` 放行 / 未挂项目放行 / 私有项目要求 `project_member` 命中），
  由 `service.viewerArgs` 单点翻译主体；私有项目的 run 计数、issue 标题与
  项目名不经聚合向非成员泄露。`usage?group=agent` 联 issue 表只为收窄，
  软删 issue 的历史用量仍计入 agent 归因（MISON-12 口径不变）。
- PR 直读（`GET /prs/{id}`、`GET /prs/{id}/diff`、`GET /runs/{id}/prs`）沿
  run→issue→project 链统一同形 404；无 run 归属（或 run 悬挂）的 PR 没有
  项目可关联，维持空间级可读，与 `guardIssue` 的悬挂放行同口径；执行 agent
  本人读自己 run 名下的 PR 不受限。以上均有 `mison29_rbac_tail_pg_test.go`
  正负用例钉死。
- `PATCH /projects/{id}/members/{memberType}/{memberId}` 是角色变更别名：
  成员不存在按 404（加人仍走 POST upsert），写路径复用同一 upsert + 审计单点
  （`previous_role` 记旧值，同角色重放不留痕）。
- workspace owner 转让即时生效：membership 角色每请求回源，旧 owner 降级后
  立即失去空间级治理例外（对其他人的私有项目及其 issue/聚合按不存在处理），
  但对本人入表的私有项目仍按 `project_member` 可读。

## 数据库

- PostgreSQL 17；DDL 在 `migrations/NNNN_*.up.sql`（附 `.down.sql`）。已编号：`0001_init`、
  `0002_identity`、`0003_issue_run_domain`。新增迁移顺延编号，不回改已发布的。
- 查询由 `sqlc` 从 `db/queries/*.sql` 生成到 `internal/store/sqlc`；修改后跑 `make sqlc` 并提交生成物。
