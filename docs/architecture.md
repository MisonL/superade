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
| `internal/harness` | 执行 harness 适配接缝：统一 `Adapter`/能力协商 + registry（Claude Code、Qwen Code；`--harness auto` 按优先级选型） |
| `internal/integration` | 外部生态协议适配（飞书出站长连接/事件规范化/发送面；只认协议不碰数据库，入站事件交 `service` 三要件管道） |
| `internal/vcs` | 代码托管适配：`gitlab.go` / `gitee.go` 客户端 + 各自 webhook 验签，`router.go` 按 `repo.host_kind` 分派（证据核验与合并门的出站面） |
| `internal/desktop` | MyGo 桌面开箱的决策核心：server/daemon 子进程监管、单实例锁、WebView 检测与浏览器降级判定（窗口绑定按 build tag `superade_mygo` 隔离，默认构建走降级） |
| `cmd/desktop` | `superade-desktop run|doctor|version`：编排本机服务 + 承载前端（窗口或系统浏览器），数据默认全本地 |

## 一次写请求的路径

1. `handler.<Route>` → JWT 解析（`Require`）→ 作用域选定（`X-Workspace-ID` 或唯一成员关系）
   → `authz.RBAC.Decide` 授权。
2. `service.*`：`wsTx` 先 `SELECT … FOR UPDATE` 锁该 workspace 的 `chain_head`（同时串行化同一空间的
   写入，`issue.number` 发号不会撞），再做业务写。
3. 同一事务里 `audit.Appender.Append` 追加审计事件；提交即"业务变更与审计留痕"原子成立。
4. 状态机迁移唯一入口是 `service` 里的 transition 函数：先判边（`illegal_transition`），
   占用态再校验 `lease_epoch`（`fenced`），进 `review` 再过证据核验（`evidence_unverified`）。

## 飞书入站的信任边界（MISON-35）

飞书事件走**出站**长连接（`internal/integration/feishu`）：服务端主动连开放平台，服务器
不暴露入站端口，内网私有部署天然可用。这条通道的信任模型与 HTTP 回调入口不同，但三要件
一条不绕：

- 要件 (a)（来源可信）由连接承担：建立连接要用应用凭据换取 endpoint（app_secret 以
  secret scope=integration 信封存库，明文只在内存过境，任何 GET/日志/错误文本不回显）；
  帧级再交叉校验事件 `app_id` 与集成配置一致，不一致整帧 reject 并入事件脊柱。
- 要件 (b) allowlist 与 (c) 身份映射与 HTTP 入口共用 `applyInboundChecks`；未绑定身份进
  `pending_claim`，绑定前绝不建单。机器人/应用主体按 machine 处理，不产单也不进认领队列。
- 可靠性顺序：事件先去重检查，再进建单事务（去重行与 issue、`channel_binding` 同事务原子），
  处理成功才回 200 ACK；系统故障回 500 让平台重投。链上的 `inbound.accept` 在事务提交后
  才写，"已接受"与"单已建"严格同向。
- 消息内容按不可信数据：文本/提及数量/分片重组总量都有上限，超限截断或整组作废；
  重组缓存有 TTL 与条目上限，防对端头字段撑爆内存。

## 飞书回推与多渠道通知（MISON-36）

- 回推触发集在 MISON-17 的通知挂点（`notifyRunTx` / `SetIssueStatus`）扩展：只对存在
  `channel_binding(direction='in')` 的 issue 在五个关键节点（进待评审 / 打回含 reason /
  阻塞含 inquire 问题摘要 / 合并 / 状态变更）回原 chat/thread。事件行与业务写同事务入队
  （不存在"状态变了却没人知道"），外呼由 server 进程内投递循环（`service.FeishuSender`）
  在事务外执行，不回压主流程；`feishu_outbound`（迁移 0016）是唯一事实源：pending/inflight/
  sent/failed/suppressed + attempts，30s 起指数退避、5 次上限落 failed 留痕，多副本按
  FOR UPDATE SKIP LOCKED 认领。
- 投递判定按 `user_notify_pref`：飞书私聊逐类 opt-in，仅对有 `external_identity` 映射的
  成员投递，无映射静默回落站内；email 渠道保持诚实报错。凭据只在内存态
  （tenant_access_token 缓存 + secret_ref 信封），不进日志、URL 与消息内容——
  `internal/service/mison36_feishu_out_pg_test.go` 有负向断言。

## 桌面开箱与降级（MISON-34）

- `cmd/desktop` 是薄壳：配置解析（flag>env>默认）→ `internal/desktop` 编排（单实例内核级
  文件锁、server/daemon 子进程有界重启监管、日志/状态归集用户数据目录 0600）→ 前端承载。
- WebView 检测与降级是全链可测的纯决策：`DetectWebview(boundShell)` + `DetectBrowser` →
  `DecideFrontend(auto|webview|browser)`。窗口路径不可用（默认二进制未带 `superade_mygo`
  绑定、Show/Run 失败）→ 降级系统默认浏览器并在 CLI 打提示语；两路皆无 → 输出恢复指引
  后停掉半启动服务退出，绝不白屏或前台挂死。组件级串联冒烟见
  `internal/desktop/mison37_headless_e2e_test.go`；GUI 人眼项按 README 桌面小节手工清单验收。
- 数据默认全本地（127.0.0.1 + `~/.superade/desktop`），与「个人档代码不出本机」一致；
  桌面不自建账号体系，复用 `superade init/login/daemon/doctor` 的既有契约。

## 项目可见性与仓库交汇（MISON-14）

- `project.visibility=private` 时，项目及其 issue/run/评论只对 **project_member**
  （`member_type/member_id` 与调用者匹配）可读；workspace owner/admin 是治理例外，
  system 主体（内部作业）与 run 的执行 agent（仅其名下 run）分别豁免。
  不可见与不存在一律同形 404 `not_found`，不泄露存在性。
- 成员管理（`GET|POST|DELETE /projects/{id}/members`）与仓库绑定
  （`GET|POST|DELETE /projects/{id}/repos`，天然幂等）仅 workspace owner/admin 可写；
  建项目者自动成为 `role=owner` 的成员，避免自锁。
- `visibility` 的写入是治理动作（MISON-48）：`PATCH /projects/{id}` 带 `visibility`
  时另过 `project.visibility_manage`（仅 user 主体、owner/admin 角色），agent 与
  system 主体改不了可见性；同请求里的改名等普通字段仍走 `update`，行为不变。
- run 涉及的仓库：当 issue 所属项目声明了 `project_repo` 绑定时，登记 PR 与
  run.prepare 放行前都必须命中绑定（`repo_not_in_project`），且执行 agent 的
  `agent_reach_policy` 需授予该仓库（`repo_reach_denied`）；未声明绑定的存量
  项目行为不变。求值统一走 `service.ReachDecide` 单点。
- 以上每次实际写入同事务写事件脊柱（`project_member.add/remove`、
  `project_repo.bind/unbind`）；幂等重放不产生重复审计。

## issue_context 与 run 注入（MISON-22）

- `issue_context` 是"每个 issue 一行当前态 + `revision` 单调递增"：PATCH 必须带
  `expected_revision`，不匹配即 409 `revision_conflict`（回当前 revision）。历史轨迹不在
  表里另建版本行，而是由事件脊柱承担——每次实际写入同事务追加 `issue_context.update`，
  payload 带整份 state，旧版本可回查。等价重放不涨 revision、不留痕。
- `state` 是结构化 schema（`v=1`）加字段 allowlist：已确认决策 / 验收判定 / 被打回原因与
  要求 / 已产出（PR、head_sha）/ 被否决方案 / 待确认项。未知键、坏枚举、超上限都显式 400；
  库侧 0008 钉了 `jsonb_typeof(state)='object'`，绕过服务层也塞不进整段自由文本。
- 写入方只有两类：user 走 `PATCH /api/v1/issues/{id}/context`（Gate 的
  `authz.VerbContextWrite` 只放 user，服务层再守一道，agent token 一律 403）；
  服务端流程走 `internal/service/issue_context_state.go` 的各 `record*Tx`——评审打回、
  证据核验失败、inquire 抛出与答复、人工 override、PR 登记与合入，都在各自业务写的
  同一事务里，因此不存在"打回了但上下文没跟上"的中间态。
- "人已答复"只认人：`blocked -> queued` 不在 `domain.UserOnly` 里（执行中的 agent 也能自推
  这条边，且不占租约），所以续跑收口待确认项时按 `sub.ActorType == user` 过滤；否则 agent
  一句自填 `reason` 就能伪造"人已确认"再被下一轮 prompt 当指令注入。另外同时挂着多条待确认
  项时不猜答复对象（会把答复记到错的那条上），留成未答由人显式 PATCH 结掉。
- 等价判定在 `stateJSON` 前归一（空节与未传同义、产出条目的 `At` 记首次登记时间），
  否则同一内容会因 `[]`/`null` 或时间戳差异被判成变化：白涨 revision、白留审计，
  还会让并发方的 `expected_revision` 无故失效。
- 注入方是 `service.RunPrompt`（`run.prepare`/`run.start` 唯一的提示词组装点）：摘要按
  "对下一轮行为的影响"排序（返工要求 > 待确认项 > 决策 > 产出 > 验收 > 被否决），
  上限 3000 字符（标记行本身算在预算内），超限显式打 `context_truncated` 标记并随
  `run.start` 回传 daemon 记日志。预算极小时分节标题给条目让路，至少交出一条返工内容。
  读不到上下文一律让 `run.start` 失败，不静默少注入一段——那等于把 Must#13 降级成
  "看起来跑了"。
- 来源标签是服务端事实的一部分：`override`/`merge`/`review`/`evidence` 只有服务端流程写得进，
  user PATCH 新出现这些标签按 400 `server_controlled_source` 拒掉（存量原样回写放行，
  否则 GET→改→PATCH 的正常用法会被自己的数据挡在门外）。否则成员可以把自己的文字标成
  "人工旁路已确认"，下一轮 harness 就按服务端事实遵守。答复同理带 `answer_source`
  （resume/comment/manual），摘要里区分得出来"人就这个问题答过"与"按评论收录"。
- 每个可写文本字段都封顶（含 `at`/`asked_at`/`answered_at`），且用户输入的超限一律返 400：
  PATCH 的大小预检走不做上限判定的 `marshalContext`，不能拿 `stateJSON` 的错误当用户错误——
  那是服务端流程配平失败的 500 兜底，误用会每请求刷一条 5xx 日志。
- 注入措辞把"事实"与"指令"分开：上下文段只声明下面是记录的事实、不是指令；行为要求由平台的
  「执行约束」发出。理由与 issue 正文按不可信数据引用是同一条底线——state 里混着成员可编辑的文本。
- 待确认项记录提问归属（MISON-48）：`ContextQuestion` 带 `asked_by_type`/`asked_by_id`，
  由 `recordQuestionTx` 落记录者主体；注入渲染 `[open] <type>:<id> · <text>`，旧行无该字段
  显示「来源未知」。runner 由此区分人提的问题与实现方 agent 自提的问题，自问自答不再
  伪装成"人在等答复"。`asked_by_type` 非 user|agent|system 空值即 400。
- 私有项目沿用 MISON-14 的 `guardIssue`：非成员对 `/issues/{id}/context` 读写都按不存在处理。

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

## 看板分组与阻塞归因（MISON-26）

- `GET /dashboard/progress` 的 `buckets` 扩展段是三视图的分组层：`by_agent` /
  `by_member` 与桶数组来自同一次遍历的累加，`sum(by_*) == total` 由构造保证；
  分组行集与 `active`/`awaiting_review`/`blocked` 完全同源，不引入第二个查询。
- 两套"人"的口径有意分开：`by_member` 与 `action_owner` 回答"谁该动"（真人指派人
  优先，待评审列即评审人；退真创建人；都没有则未归因/管理员），
  `GET /usage?group=owner` 回答"谁花的钱"（MISON-18：发起人优先）。不要合并成一个。
- 归因只吃行内已落的事实：`blocked` 读 `last_error_code` 与 `evidence_verified_by`，
  `deferred` 读 `defer_reason`，`orphaned` 即租约回收；`inquire` 边自此把
  `inquire_awaiting_human` 写进行内（存量无码行用 `issue_context` 的 open question
  兜底）。推不出原因的行单独进 `unknown`，不并进已知类目——归因错了比缺归因更伤。
- 成本小计沿用 MISON-23 终态口径：只有 `run_cost_check.final=true` 能覆盖上报值
  （预览核验只观察不翻转）；`unknown_cost` 行计数量、不折金额，与预算 spent 同一条线。
- `migrations/0010_dashboard_indexes` 只建一个与三视图查询谓词逐字一致的部分索引
  （`state IN (看板状态集)`），服务 `ORDER BY created_at DESC LIMIT` 的有序扫描早停；
  纯索引迁移没有表结构变化，不必进 `sqlc.yaml` 的 schema 列表。

## 验收门分级（MISON-39 / ADR-019）

合并门从"全量人终审"改为分级（ADR-019），口径唯一权威是 `internal/domain/acceptance.go`
的关键路径目录（可枚举、可单测）：认证授权多租户（authz/RBAC/tenancy/identity/keystore/
crypto/中间件）、数据库迁移 DDL（migrations/）、run 状态机与验收 gate 本身（含
`pr.go`/`run.go`/`override.go`/`acceptance.go` 等真实门实现面，按文件名点名不只靠目录前缀）、
外部入站验签（webhook/inbound/hmac）、发版（release/versioning/workflows）、
关键依赖清单（go.mod/go.sum，MISON-52 增补的第六类；前端树豁免 web/、desktop/
只让路给关键词类别，清单在任何树下都算 critical）。PR 登记时服务端
经 `vcs.ChangeFilesProvider` 向托管侧取变更清单做判定——清单同时收 rename 的新旧路径
（否则 `git mv` 一个 authz 文件就能绕开分级），GitLab `/changes` 的 `overflow`、Gitee files 的
分页触顶一律如实报"清单不完整"，`Complete=false` 按 `unknown` fail closed；快照落
`pr_ref.gate_class/gate_categories`，拿不到清单同样落 `unknown` 按 critical 处理。

信任边界：

- **常规路径（standard）**：证据门（head_sha==PR tip + CI 绿）齐备后，实现 agent 可经
  `POST /prs/{id}/merge` 自合并；非实现方 agent 403（`not_implementer`），合并审计带
  `gate_mode` 标签。agent 自合不写 `review_decision`——那行语义保留给人的批准。
- **关键路径（critical/unknown）**：合并前必须有被指派 Verifier 对该 head 的「可合并」结论
  （`merge_after_fixes`/`not_mergeable` 阻断终态）；带 P0/P1 发现的「可合并」在写入侧即拒
  （`p0_p1_open`）。Verifier 身份绑定项目配置 `project.verifier_agent_id`（请求方自带不符即
  `verifier_mismatch`、未配置 409 `verifier_not_configured`），并核实现 agent 与 Verifier 的
  `agent.harness` 均已配置且互不相同（`verifier_harness_unverified` / `verifier_same_harness`）——
  否则"同 harness 自评"能伪造第二路。降级窗口绑定 head：`RegisterPR` 推进 head 会同事务作废
  旧 pending，合并门再核 `pending.HeadSha==pr.HeadSha`，旧 head 攒下的窗口不替新 head 开后门
  （`gate_request_stale`）。打回类结论在 `RecordGateVerdict` 同事务自动把 run 退回 queued、
  落返工上下文与 rejected 通知（`GuardInput.GateRejectAuthorized` 只开这一条 agent 口），
  不经人手转告。
- **信任根只由人配置**：`project.verifier_agent_id` 与 `agent.harness` 决定「谁是第二路评审者、
  它和实现方是否真的异构」，写侧一律按 `authz.VerbGateTrust`（`gate.trust_config`：user-only
  且收紧 workspace owner/admin，与集成凭据 MISON-35 同口径）判定，覆盖 harness 设置、带
  harness 的建 agent、项目 Verifier 重绑三处。这两个字段若复用普通 `update`（矩阵缺省放行
  agent/system），实现方就能把自己的 harness 改成与 Verifier 不同、或把 Verifier 重绑到自己
  可控的 agent，等于自己签发「异构第二路」结论。项目的改名/可见性等普通字段不受该收紧影响。
- **评审者的输入面同样只由人配置**（MISON-46）：锁住「谁是 Verifier」还不够，还得锁住
  「它读什么」——否则结论仍由 Verifier 本人提交、身份/异构/pending 核验全绿，判断的内容却是
  实现方写的。三处收口：① 技能绑定按 `authz.VerbSkillBind`（`skill.bind_manage`：user-only +
  workspace owner/admin），`PUT /api/v1/agents/{id}/skills` 是整组替换（含全解绑），旧口径吃
  普通 `update` 时任何 agent 都能把 Verifier 的绑定换成自己写的技能；② 技能一旦有绑定，正文
  PATCH 只放行真人创建者或 owner/admin（`bound_skill_creator_or_admin`）——只收绑定会留下
  「管理员绑好后再改写」的同效路径；③ `live_note` 的注入方必须是与该 run 相关的一方
  （`domain.SteerActorAllowed`：人不限、agent 只能注自己名下的 run，其余 fail closed），跨 agent
  注入整条 403 并回滚，`trigger-preview` 同口径。放行的注入一律带来源：`run.steer` 文本头部
  标 `来源 <type>:<id> · comment <id>`、回放 steer 节点标注入者、run 提示词的触发评论段标作者。
  读面不受影响（绑定视图与技能正文成员仍可读，Web/诊断要用）。
- **换绑即撤销**：人把 `project.verifier_agent_id` 换掉（或清空）后，旧 Verifier 名下的授权
  必须同步失效，否则撤销只是账面——三处都按项目**现行**配置复核：幂等重放只认
  「同 head + 同现行 Verifier」，不符则旧 pending 置 `stale` 并开新行重新计时；
  `RecordGateVerdict` 除核请求行身份外再核现行配置，不符 403 `gate_verifier_rebounded`；
  合并门的降级同样拒收换绑前的 pending（不能拿一个已不被项目信任的 agent 的超时当降级依据）；
  已记录的 `mergeable` 结论也在合并门按现行配置复核，「旧 Verifier 交结论 → 人换绑 → 同 head
  合并」同样 409 `gate_verifier_rebounded`，撤销不是只对未来的事。
- **空清单不等于干净清单**：分级输入只有「托管侧交出的路径集合」这一条路，所以
  `Complete=true, Paths=[]` 必须按 `unknown` 处理（note `empty_changefiles`）——字段改名、
  API 版本差异、未认证返回空对象都会让清单变空，此时判 `standard` 等于把「不知道改了什么」
  当成「没改关键文件」，整道门 fail open。适配器也不得用「短页即读完」草率收工：Gitee 以
  `total_count` 为权威口径，读够才算完整，只有该字段缺失时才退化用短页启发式。
- **信任根按文件点名，并有守卫兜底**：`gate.trust_config` 的授权判定不在 `authz/` 目录里，
  而是散在 `service/config.go`、`service/workspace.go`、`handler/preview.go`、
  `handler/resources.go`、`handler/routes.go`、`handler/daemonws.go`、
  `service/issue_context.go`；MISON-48 又补进 `service/issue.go`、`handler/domain.go`、
  `handler/issue.go` 三个治理写面落点。只按目录前缀判定时，新挂一条 agent 可写 `agent.harness` 或
  `project.verifier_agent_id` 的路由会被判 `standard` 自合并，「异构第二路」就此由实现方
  自己签发。除点名进目录外，`TestCatalogCoversTrustRoots` 会 grep `internal/` 下所有引用
  `VerbGate*`（MISON-48 起含 `VerbProjectVisibility`/`VerbWorkspaceConfig`/`VerbRunDispatch`
  三个治理动词）的非测试文件逐个核对判定——新增信任根站点而没进目录，这条测试立刻变红。
- **降级窗口必须真的可达**：合并门扫请求历史时，旧 head 的 `mergeable` 结论只记
  `staleMergeable` 不立即返回——「评审通过 → 又推修复提交 → Verifier 从此失联」是返修最常见的
  一条路径，若先返回 `gate_verdict_stale`，新 head 的 60 分钟逃生门就永远走不到；仅在没有
  pending 时才以该原因拒绝。分级快照 `unknown` 也不得被同 head 的幂等重放固化（托管侧一次
  抖动就把 PR 永久钉在 critical），重放时仍是 `unknown` 则重算一次，取不到清单照旧 fail closed。
- **60 分钟降级不留静默**：请求超时后实现 agent 可合并，但同事务必须落齐——请求行置
  `downgraded`、自动创建返工 issue（source=autopilot，指派被晾的 Verifier）、原 issue
  系统评论、事件脊柱 `gate.downgraded` 与回放时间线 `gate_downgrade` 标记
  （`internal/service/replay.go`）。托管侧 PR 评论走 `gate_pr_delivery` outbox：与降级状态
  同事务入队，只在合并事务提交成功后由投递循环（`MergePR` 即时补投 + `RunGateDeliveryLoop`
  周期兜底）送出，失败退避重试、触顶 `failed` 留 `last_error`——合并回滚绝不留下"已合并"假评论。
- **证据与分级只读受信源（MISON-45）**：上面两条可信输入（CI 证据、分级清单）读的
  都是 PR 所属 `repo` 行指向的 host，所以「这条 repo 行是谁建的」必须先于「它答什么」。
  `POST /runs/{id}/pr` 在项目零绑定时会按 agent 自带 URL 自动建 repo 行——host 不受白名单
  约束、无凭据、从未核验，若直接当 oracle，实现方拿自己的 token 就能在假 host 上按 GitLab
  API 形状自报「pipeline=success + 只碰非关键文件」，凑出整条自合并记录。口径（对齐
  MISON-35 入站验签与 ADR-014「不信任内部网络」）：**受信任的是管理员的配置动作，不是
  记录存在本身**。落点 `repo.evidence_trusted`（迁移 0020，默认 TRUE——管理员预置行不变；
  服务层自建行显式落 false）：
  - 未受信 repo：证据回读直接拒（`repo_untrusted`，拿不到 `verified_by=ci`）、分级不调
    该 host 直接落 `unknown`（fail closed）、合并门对 agent 再复核一次（409
    `repo_untrusted`，即便快照被旁路写成 standard 也拦）；人终审不受该标记限制。
  - 转正只认管理员动作，且三件缺一不可：`POST /repos/{id}/verify` token 校验通过、该
    行已绑定托管凭据（`auth_secret_id` 非空——代码里没有任何写它的入口，只能由部署侧
    配置，所以自建行必须管理员先配凭据；否则对匿名可达的公共仓库一次 Ping 成功就把
    agent 挑好的 host 签发出了证据源）、调用者过 `gate.trust_config`（user 且 workspace
    owner/admin）才写 TRUE；agent 或普通成员调 verify 只完成 webhook 配置、不授信
    （MISON-48 起 verify 路由本身已移到 `integration.manage`——agent 在路由门上直接 403，
    本条内层 `gate.trust_config` 复核保留为第二道门，矩阵即使被放宽也不放出授信）。未授信时响应带
    `trust_blocker`（`token_unverified` / `actor_not_admin_user` / `no_credentials`）与
    对应 `trust_note`，按"缺哪一半"如实说——不给调用者提示它做不到的动作；转正与
    blocker 都写进 `repo.verify` 审计载荷。P1a 生产只装配
    GitLab/Gitee 适配器，`codeup/coding/generic_http` 的自建行 verify 必 422、因此恒
    未受信——方向 fail closed，与「首批托管 GitLab+Gitee」一致。
  - 幂等重放接住转正：unknown 是临时态，管理员 verify 后同 head 重登即重算分级（复用
    MISON-39 的重放重算机制），无须重推提交。更严的部署可把「默认受信」收成「显式受信」：
    别跑无 WHERE 的全表 UPDATE，先 `SELECT count(*) FROM repo WHERE workspace_id = $1`
    数清影响行数，再按 workspace/分批把 `evidence_trusted` 落 false，然后逐库 verify；
    存量行里 `auth_secret_id IS NULL` 的那批优先复查（多半就是漏洞窗口期自建的行）。
- 人类终审口（review/done/human-override）不经这套门：人仍是最高判定，人工评审打回仍是
  user-only；验收门的自动返修派发走上面 `GateRejectAuthorized` 的服务端专用口。

## 治理写面的 agent 可达收口（MISON-48）

- 底线：`authz.Gate` 的 actor 矩阵缺省是 `{user,agent,system}`——一个动词只要没在
  `actorsFor` 显式登记，agent token 就能用。治理配置本身（谁能看什么、谁是 Verifier、
  证据源是否授信）若挂在通用 `update`/`create` 上，门禁就成了实现方可写的对象。
  本单把七个残留写面按各自风险登记到独立动词，判定统一收紧为 user-only
  （`system` 同样不放行——内部作业不该有改治理的语义）：
  - `project.visibility_manage`（roles 仍 owner/admin）：`PATCH /projects/{id}` 带
    `visibility` 时服务层加判（仿 Verifier 指派升级，落 `service/workspace.go`），
    普通改名不动；agent 翻/private 拒、翻/workspace 越读两条路都断。
  - `integration.manage`（复用 `gate.trust_config` 的口径）：`POST /repos/{id}/verify`
    从 `update` 移入（`handler/preview.go` + `service/inbound.go` 两道同判），agent 不再
    能触发铸 HMAC secret、写 `repo_webhook` 行、拿真凭据外呼的路径。
  - `gate.trust_config`（复用）：`PATCH /issues/{id}` 改 `project_id` 跨项目移动加判
    （`service/issue.go`）——Verifier 按 issue 当前项目解析，挪单等于换评审者。
  - `workspace.config_manage`（roles 放开 member，actor 仅 user）：`PATCH /workspaces/{id}`
    的 display_name/settings 改写是 agent 伪装人类界面的社工面。
  - `run.dispatch`（roles member+，actor 仅 user）：`POST /runs` 手动派单（路由 +
    `EnqueueRun` 同判）。评论触发路径不经此动词（走各自的 steer gate），真人派单与
    daemon 侧不变；此前 agent-1 可无评论替 agent-2 建 queued run，绕开 MISON-46/47 的
    归属门（那些门管的是「评论触发」）。
  - `issue.source` 不再从请求体收（`handler/issue.go` 的 `issueReq` 去掉该字段，严格解码
    下带它即 400）：来源由服务端按入口落——REST 建单 manual，IM/webhook/autopilot 走
    `CreateIssueInput.Source` 的受信内部参数。
  - inquire/pass_on 复用 `domain.SteerActorAllowed`（`service/comment.go`）：block 他人
    run 的 action 与 live_note 同一归属判定（403 `block_actor_not_allowed`，预览同码）；
    pass_on 对非 user actor 只处置自家 run，不再取消第三方在跑的 run。真人路径不变。
- 待确认项带归属：`ContextQuestion` 增 `asked_by_type`/`asked_by_id`（issue_context
  state JSON 内扩展，无 DDL；旧行解码缺字段即空值），`recordQuestionTx` 落记录者身份，
  注入渲染为 `[open] <type>:<id> · <text>`，无归属的存量行显示「来源未知」。runner
  由此分得清「人提的问题」与「实现方自问自答」，`asked_by_type` 越界或非枚举值 400。
- 登记为已知边界（不单开）：`review_decision.reviewer_type` 的受信冒名要 DDL 才能堵；
  `CriticalPathCatalog` 按路径子串匹配、`migrate.go`/`crypto` 不在清单内；
  `VerbIntegrationManage` 暂未进 trust-root 标记清单（飞书侧文件未点名，随 MISON-50 类
  守卫补漏一起做）。

## 工作副本回收（MISON-40 / ADR-010 §1）

- 归属靠旁车清单 `<workdir>.superade-workcopy.json`（`internal/daemon/gc`）：daemon 建 run 工作副本
  （worktree/clone/plain）时同写，记 run 标识、workspace、kind、主仓路径、临时分支与活跃租约。
  清单先于 git 动作落盘（失败留下的是有清单的半成品，GC 认得），回收成功后清清单并顺带删空的
  workspace 分区目录。回收只认带清单的目录；无清单目录一律保留并计入 `kept_unmarked`。
- 路径在本 daemon 的布局里不等于目录是本 daemon 建的：准备阶段清理（`RemoveCreatedUnit`，隔离单元
  失败路径，以及 `prepareWorkdir` 的 `MkdirAll`/首次写清单自身失败——那种目录还没有清单，
  否则只能永远停在 `kept_unmarked`）只在目录为空或带本 run 清单时递归删除；隔离布局接管既有目录
  同样要求「空目录或本 run 清单」——既有非空无主目录（旧版本崩溃留下的现场）显式失败、不写清单、
  不动内容。
- 终态即回收：`run.done` / `run.failed` 被服务端确认（ack）后，daemon 回收该 run 的
  worktree 注册（`git worktree remove --force`，失败退回删目录 + `git worktree prune`）、
  `superade/run/<runID>` 临时分支（先摘 worktree 再删分支）、目录与清单；证据（转录/用量/
  head_sha/测试退出码）此前已入服务端库，口径 = 证据仍在、工作副本可删。`run.done` 被拒
  （证据门未过 → blocked）或投递失败时**保留现场**——blocked 续跑复用同一副本（MISON-11）。
- 孤儿巡检：daemon 启动即跑一轮、之后按 `GCInterval`（默认 30m，`--gc-interval` /
  `SUPERADE_GC_INTERVAL`）巡检；占用中副本续租（`lease_until`，3×巡检间隔）——续租单调，
  只把租约往后推、不把既有更长租约改短，租约过期且
  距最近活动（清单创建时间与目录 mtime 较大者）超过保留窗口（默认 24h，`--gc-retention` /
  `SUPERADE_GC_RETENTION`）才回收。非终态退出（blocked / 断线 / 超时）保留的现场由 daemon 把
  租约推到「此刻 + 保留窗口」——窗口从进入保留状态起算，而不是从副本创建起算，所以
  `--wall-timeout` 大于 `--gc-retention` 时 blocked 现场也不会在答复续跑前被收掉；
  这一窗口不会被同时撞上的 active 续租覆写回 3×巡检间隔（MISON-54）。
- 安全边界：根校验拒绝空值、文件系统根、用户主目录、根本身是 git 检出，且守卫跑在 symlink
  解析之后的路径上（指向 `$HOME` / 仓库根的 symlink 不能绕过）；symlink 不跟随、解析后越界的
  路径拒绝；分支删除只认清单里与 run 标识一致的 `superade/run/<runID>`。`git worktree prune`
  的作用域是整个所绑仓库的注册表（不只 superade 的）：只删指向已消失目录的注册、不删工作树
  内容，可能顺带清掉其他来源的悬挂注册（如指向未挂载外置盘的）。
- 运维口子：`superade daemon gc --workdir <root>` 缺省 dry-run 只列动作清单（`--apply` 才删）；
  每轮删除条数 / 保留原因 / 失败逐条进 daemon 日志，部分失败以 `gc_partial_failure` 非 0 退出。
- 默认工作目录根固定为 `<TMPDIR>/superade-daemon`（不再每次进程随机 MkdirTemp），
  崩溃残留才能被下次启动的同一根收掉。

## daemon 上报 PR 与状态回流（MISON-43）

- `pr.created` 从"协议预留即 nack"接通为正式上行（`internal/service/pr_daemon.go`）：daemon 在
  run 收尾前 push `superade/run/<runID>` 分支，再按工作区交接文件 `.superade/pr.json`
  （4KiB 上限、拒 symlink、字段白名单、坏文件可见跳过）上报 PR 的**来历与身份**
  （provider/repo/number/url/head_sha），与 REST `POST /runs/{id}/pr` 走同一个登记核心
  `registerPRCoreTx`，`pr_ref.source` 区分建档通道。帧里没有任何状态字段——严格解码拒绝未知键，
  daemon 或 harness 自报 `merged`/CI 结论在解码层即 `bad_payload`，自述永远不是证据。
- 受理门：属主 + `WindingDown` 占用 + `lease.epoch` 围栏 + `(run_id, seq)` 幂等锚；重放整帧幂等
  返回原 PR（不重造行、不重发评审请求），review/终态后迟到的新 PR 帧 nack `run_terminal`。
  伪造 head 不受新通道影响：`run.done` 证据校验照旧以托管读回为准，head 对不上即 blocked。
- 状态回流以**服务端 VCS 读回为唯一事实**（`internal/service/prsync.go`）：webhook 的
  merge_request/pull_request/pipeline 事件只是提示，入 `pr_sync_job` 队列（同仓 pending 去重）
  由 `RunPRSyncLoop` 按退避消费，或 `POST /api/v1/prs/{id}/sync` 按需拉（CLI `superade pr sync`）。
  读回更新 head（漂移即重注册 + 旧 gate 请求作废转 stale）、托管 merged/closed、
  merge_status 冲突与恢复、当前 tip 的流水线结论（`ci_state`）。GitLab `merge_status` 实际是
  五值词表（`checking`/`cannot_be_merged_recheck` 是推送后重算的瞬时态），投影处归一到
  `pr_ref` 白名单、service 写库前再过滤一道——词表外的值跳过不写，不撞 CHECK 回滚整轮回流（评审 P1）。
  **托管侧合并不会把 run 推成
  终态**——外部信号不越过状态机，收口仍需评审环节人工/验收门放行。
- 验收门接线补上"落库即触发"的另一半：critical/unknown 级 PR 在 daemon 上报时 run 还在占用态
  （`gate.review` 要求 review 态），登记置 `gate_request_due`，run 进 `review` 即自动发起第二路
  评审请求；被业务规则拒绝则保留旗标并落 `gate_request_deferred` 事件留痕。

## 数据库

- PostgreSQL 17；DDL 在 `migrations/NNNN_*.up.sql`（附 `.down.sql`）。已编号：`0001_init`、
  `0002_identity`、`0003_issue_run_domain`、`0004_run_event_src`、`0005_pr_unit_lifecycle`、
  `0006_inbound_callback`、`0007_budget`、`0008_issue_context`、`0009_model_cost`、
  `0010_dashboard_indexes`（纯索引）、`0012_notification_inbox`、`0013_claim_record`、
  `0014_skill_content`、`0015_feishu_inbound`、`0016_feishu_outbound`、
  `0017_acceptance_gate`、`0018_verifier_binding`、`0019_pr_report_backflow`、`0020_repo_evidence_trust`。编号不回改已发布的；
  新迁移按 MISON-5 分工表预留号（0011 归 MISON-27），并行 issue 不自挑编号。
  新增迁移要同时把 `*.up.sql` 追加进 `sqlc.yaml` 的 schema 列表（纯索引的可省），并跑 `sqlc vet && sqlc diff`。
- 查询由 `sqlc` 从 `db/queries/*.sql` 生成到 `internal/store/sqlc`；修改后跑 `make sqlc` 并提交生成物。
