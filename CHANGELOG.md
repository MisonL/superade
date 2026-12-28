# Changelog

本文件记录 SuperADE 的对外可见变更，格式遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/)，
版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。版本口径与发版流程见
[docs/versioning.md](docs/versioning.md) 与 [docs/release-process.md](docs/release-process.md)。

## [Unreleased]

### Added

- **run 取消的 ack 超时扫尾：无 live 租约的 `cancelling` 收口补全**（MISON-51，M3.1 / ADR-020
  「边界」收口项，SPEC-P1-03 §3 同步）：MISON-41 的已知边界——`cancelling` 的自动兜底只看
  租约到期——在这里闭环。实测口径先摆正：`orphaned` 被人工取消、持有者换机/改名后再取消这两类
  run 的租约行仍在（`ReleaseLease` 释放不删行），旧的 `ExpireLeases` 其实看得见它们——问题是
  它按 `lease_expired` 直收：原始取消意图的来源/原因/`request_id` 全丢、不写 `cancel_acked`
  事件、`tree_gone` 未确认也不留痕，更糟的是租约 TTL（45s~10m）通常短于进程树真实收完加掉线
  重投的时间，把 `fenceEpochOnly` 明确允许的有效迟到 ack 抢在门外。改法：
  - `cancelling` 的收口从租约回收手里**移交**给与租约无关的 ack 超时扫尾
    （`sweepStalledCancelling`，挂在 `RecoverExpiredLeases` 同入口、同事务；`ExpireLeases`
    的状态过滤不再含 `cancelling`）。候选 = `cancelling` 且没有 live 租约
    （`NOT EXISTS(lease.expires_at > now)`）——有 live 租约的仍归"持有者回执或租约失效后的
    扫尾"，一个 run 的收口只有一套机制，不存在租约回收与扫尾双重迁移。触发方随租约回收同入口
    （`POST /api/v1/runs/recover-expired`，user/system actor），仓库暂无内置 cron——超窗后的实际
    收口延迟跟着运维/外部调度打这个入口的节奏走（与既有租约回收同前提），接 autopilot/内置调度
    为后续项。
  - 计时锚点 = 新列 `run.cancel_requested_at`（迁移 0021，expand-only，历史 `cancelling` 行按
    最新 `cancel_requested` 事件回填、没有事件的退回 `updated_at`）：`applyRunTransition`
    在**所有**入态路径统一落列（含无意图事件的 REST `transitions` 直推），窗口默认 30m
    （`DefaultCancelAckWindow`，`Options.CancelAckWindow` 可覆盖，测试注入小值）。
  - 超窗收口按**原始意图**落终态：`run.transition(cancelled)` 审计与 `cancel_acked` 事件
    带原 `request_id`/来源/原因，`cancel_escalation=ack_timeout`、`tree_gone=false`、
    `residual_pids=1`（下界）——没确认收干净就不写收干净，行内落
    `last_error_code=cancel_residual_process`（与评审返修 F2 同一诚实口径）；无意图事件的
    老行来源如实记 `unknown`。收口后补一次终态成本核验，与取消 ack 出口同规格。
  - **打断确认复用**：取消前是 `interrupted`、且最新一轮 `interrupt_requested` 与最新一条
    `interrupt_acked` 按 `request_id` 配对、`ack.tree_gone=true` 时，直接收口
    （`cancel_escalation=interrupt_reuse`、`tree_gone=true`），不再多等一个窗口。配对的完备性
    靠"任何入 `interrupted` 的路径都带 `request_id` 界标"成立（评审返修 P1）：控制面自落，
    通用 `transitions` 直推 `working → interrupted` 由 `applyRunTransition` 补写一条新
    `request_id` 的界标（顺带补上人工直推挂起在 `run_event` 里毫无留痕的回放缺口），被打断
    轮次之后的任何续跑或人工再挂起都会令"最新一轮"换 id、配对失效；配对不上、旧 daemon 不带
    `request_id`、ack 报 `tree_gone=false`、或取消意图的 from 不是 `interrupted`（如 `orphaned`——
    它可能来自 `working` 失联，那条路径没有"树已收"的当轮确认）一律回落窗口路径，宁可多等也
    不把过期确认当事实。
  - 未超窗不动：窗口内迟到的有效 daemon ack 仍是第一优先（拿真 `escalation`/`tree_gone`/
    `residual_pids` 落库），扫尾不抢有效确认。
  - 同源的"打断后自动续跑"（服务端消费 `session_ref` 自动 `interrupted → working`）一并定案：
    Phase 1 不做——`session_ref` 只对原持有 daemon 有意义，服务端没有安全依据决定何时唤醒；
    续跑仍由持有者按状态机走。另按评审 P1-既有摆正一条口径（已登记 MISON-55 跟进单）：
    "挂起按 TTL 收成 `orphaned` 停放"今日未落地——状态机边集缺 `interrupted → orphaned` 边、
    回收分支静默跳过，挂起的 run 停在原地（还占住同 agent 同 issue 的串行位）；跟进单补齐前，
    挂起的出口是持有者续跑或人工取消（取消后的收口由本扫尾接住）。ADR-020 文案已按此修正，
    决策与理由见 ADR-020「边界」。
  - 测试：`internal/service/mison51_cancelsweep_pg_test.go`（PG17）钉住超窗收口的留痕口径与
    幂等（重复扫尾无操作、扫尾后迟到 ack 不产生第二条终态迁移）、未超窗不动且有效 ack 优先、
    live 租约不被扫尾、确认复用三条反向守卫（新一轮未回执/`tree_gone=false`/无 `request_id`
    都不许复用）、评审返修两条守卫（人工 `transitions` 直推 `interrupted` 补写界标、令旧轮
    `tree_gone=true` 确认不可复用且超窗按 `ack_timeout` 收口；from=`orphaned` 的取消不复用、
    等满窗口）、REST 直推 cancelling 的锚点兜底、与租约回收同入口互不干扰（共 9 组用例）。
- **daemon 上报 `pr.created`，接通 PR 生命周期与状态回流**（MISON-43，M3.1-E / SPEC-P1-03 §1/§2 同步）：
  - 上行接通（`internal/service/pr_daemon.go` + `internal/handler/daemonws.go`）：协议里预留即 nack 的
    `pr.created` 帧正式接入 MISON-11 的服务端核心 `registerPRCoreTx`（与 REST `RegisterPR` 同一入口，
    语义一致），`pr_ref.source='daemon'` 与 REST 建档可区分。帧只带**来历与身份**
    （provider/repo/number/url/head_sha/base_sha/title），严格解码拒绝未知字段——自报 `merged`、
    自报 CI 结论在解码层就死掉（`bad_payload` nack），不存在"自述状态"的通道。
    受理前置：run 属主 + `WindingDown` 占用 + `lease.epoch` 围栏 + `(run_id,seq)` 幂等锚
    （重放整帧幂等返回原 PR，不重造行、不重发评审请求；review/终态后迟到的新 PR 帧 nack `run_terminal`）；
    校验不过零副作用。daemon 侧投递步骤（`internal/daemon/deliver.go`）：run 收尾前 push
    `superade/run/<runID>` 分支，再读工作区 `.superade/pr.json` 交接文件上报（4KiB 上限、拒 symlink、
    白名单字段、坏文件可见跳过不静默）；无远端（代码不出本机的个人档形态）如实留痕不报错。
    交接文件按外部不可信输入处置：daemon 只转述，服务端读回校验才作数。
  - 状态回流（`internal/service/prsync.go`）：**webhook 只是"去看看"的提示，事实一律来自服务端 VCS 读回**。
    `merge_request`/`pull_request`/`pipeline` 事件入 `pr_sync_job` 队列（同仓 pending 合并去重），
    `RunPRSyncLoop` 按退避重试消费；另有 `POST /api/v1/prs/{id}/sync`（CLI `superade pr sync`）按需拉。
    读回映射：head 漂移 → 重注册（旧 pending 评审请求作废转 stale）、托管侧 merged → `merged=true`
    并映射 `merged_by`（外部账号对不上平台用户就留 NULL，不编造）、closed → 关闭态、
    `merge_status` 冲突与恢复、当前 tip 的流水线结论 → `ci_state`（success/failed/running/missing）。
    GitLab `merge_status` 实为五值（多出 `checking`/`cannot_be_merged_recheck` 两个重算瞬时态）：
    投影处归一到白名单（重算态→`unchecked`、词表外→不写），写库前 service 层再按 CHECK 词表过滤
    ——词表外的值只跳过这一维，不会撞约束掀翻本轮已回流的 head/merged 事实（评审 P1）。
    **托管合并不会把 run 推成终态**——外部信号不越过状态机，收口仍需人在评审环节放行；
    PR 在托管被删只留痕 `pr_not_found_on_vcs`，不猜状态。全程 `pr.sync` 审计 + 有变化才在 run 转录留行。
  - 验收门接线（ADR-019 的"落库即触发"补齐）：critical/unknown 级 PR 在 daemon 上报时 run 还在占用态
    （`gate.review` 要求 review 态，MISON-39 不变量），登记时置 `gate_request_due`，
    run 进 `review` 的那一刻 `fireDueGateRequestsTx` 自动发起第二路评审请求；被业务规则拒绝
    （如 verifier 未绑定）不吞错——保留旗标并落 `gate_request_deferred` 事件供转录/排查。
    ack 应答回 `gate_class`/`gate_request`（requested/replayed/deferred[:code]/not_required）。
  - 伪造 head 的闭环不变：`pr.created` 登记后，`run.done` 的证据校验仍按 MISON-11
    `verifyWithVCS` 读回托管 tip——上报 head 对不上真实 tip 的 run 落 `blocked`
    （`head_sha_not_pr_tip`），上报通道不提供任何绕过。
  - 回归面：MISON-11 `RegisterPR`/`MergePR` 与 MISON-39 验收门行为不变（核心提取为 tx 内函数，
    REST 路径语义零改动）；e2e/`run.done` 时序不变（投递步骤在 done 之前，失败不阻断收口）。

- **run 取消/打断的服务端下发 + 大输出有界分段**（MISON-41，M3.1-C / 新增 ADR-020，SPEC-P1-03 §2/§3/§6/§7 与 SPEC-P1-02 §8 同步）：
  - 服务端主动控制面（`internal/service/runcontrol.go` + 新增 `POST /api/v1/runs/{id}/interrupt`
    与既有 `/cancel` + `superade run cancel|interrupt --reason`）：取消/打断意图先落库
    （`run_event` 的 `cancel_requested` / `interrupt_requested` 带 `request_id`、来源、原因），
    提交后经 daemon WS 下发 `run.cancel` / `run.interrupt` 控制帧（新接口
    `service.RunControlRouter`，由 `internal/handler` 的 daemon hub 实现，接线同 MISON-37 的 steer）；
    daemon 以 `run.cancelled` / `run.interrupted` 回执收口。占用态取消走
    `working/preparing/claimed → cancelling → cancelled`，打断落非终态 `interrupted`
    （ack **不**释放租约：`interrupted → working` 续跑与 `→ cancelling` 都要持有者带
    同代次 epoch 走，没人续跑的挂起今日停在 `interrupted`（`interrupted → orphaned` 的 TTL 收成
    尚未落地——状态机缺这条边，缺口登记 MISON-55）；ack 带回 `session_ref` 留痕）。
  - 终态写明"谁取消的、怎么收的、收干净没有"（`internal/service/run.go` 的
    `TransitionInput.CancelSource/CancelEscalation/CancelTreeGone`）：`cancelled` 那条
    `run.transition` 审计带 `cancel_source`/`cancel_escalation`/`cancel_tree_gone`，
    转录流另落 `cancel_acked`；SIGKILL 也没收干净时终态照落但行内写
    `last_error_code=cancel_residual_process` 并记 `residual_pids`，不静默吞残留进程。
  - 进程树收口（`internal/harness`）：新契约 `harness.Reaper`（`Reap(ReapRequest) ReapResult`），
    unix 侧 `proc_unix.go` 按进程组 SIGINT→SIGTERM→SIGKILL 分级、每级宽限期可注入，
    用有界轮询确认整组消失（不做单点 `kill(pid,0)` 取样——僵尸期它会仍然成功）；每一级要
    "组长已退出 + 进程组清空"同时成立才收手，组长退了但组内还有成员（非交互 shell 的后台
    子进程按 POSIX 继承 SIGINT=ignore，SIGINT 带不走）就升级到下一级，不带着残留收兵；
    claude-code 与 qwen-code 适配器实现 Reap；非 unix（`proc_other.go`）没有进程组语义，
    只终止直接子进程并标 `escalation=kill`（孙进程残留登记为后续项），不支持 Reap 的适配器
    退回 Interrupt+Stop 并标 `stop_fallback`——都不谎报"按进程组收干净"。取消中的 run 允许续租
    （`domain.WindingDown` = 占用态 ∪ cancelling），避免租约抢在 ack 前过期。
  - 权限围栏（评审返修 F1）：占用态的取消/打断走控制面（`CollabDriven` 不要求 epoch），
    agent actor 只能对自家名下、取消/打断走控制面的 run（占用态与 `orphaned`）下达
    （越权 403 `not_your_run`），人类 actor 不受限，`queued/deferred/blocked` 维持
    "可见即可取消"。
  - 幂等与竞态：取消与 `run.done` 以先落库者为准（done 先到 → `review`，再取消 409；
    取消先到 → `cancelling` 吸收迟到的 done，`internal/service/daemonio.go`，不产生第二个终态）；
    重复取消/打断与 ack 重放幂等返回、不二次落审计；打断 ack 的重放锚点按 `request_id`
    配对（`interrupted` 非终态，锚点兜重投；换新 `request_id` 才算新一轮确认，评审返修 F7）；
    结论已定的 run（`review`/`failed`/`orphaned`/`cancelled`…）收到迟到的取消/打断 ack
    按吸收处理（幂等返回、不再迁移、不写留痕），只有占用态且意图未成立才 409
    `not_cancelling`/`not_interrupted`（评审返修 F3）。
  - 掉线补投（`ListRunsWithPendingControl` + `Service.PendingRunControls` +
    `run.attach` 应答的 `control` 字段）：daemon 断线期间的取消是持久意图，重连后按同一
    `request_id` 补投直到回执，且只投给租约上记着的 runtime 持有者（非持有者连上不签收，
    评审返修 F5）；`run.attach` 应答真正带回待生效意图（`data.control`，此前 service 算好
    的 `Control` 没被 `internal/handler/daemonws.go` 映射出去，重连的 daemon 只能把 run
    跑到自然结束，评审返修 F3）；本地已没有该 run 句柄时 daemon 照样收口（复用该场收口
    结论，从没见过就如实记 `escalation=no_record` 且 `tree_gone=false`——daemon 没有启动期
    孤儿回收、Setpgid 子进程不随它退出，服务端同样留 `cancel_residual_process`，评审返修 F2）。
  - 大输出有界策略（MISON-10 遗留第 4 条；Phase 1 **不接对象存储**，决策见 ADR-020）：
    单条 `run.event` 正文上限 256KiB，超限由 daemon 按 rune 边界切成最多 8 块
    （`internal/daemon/protocol/chunk.go`，每块自占一个 seq 并随块携带
    `index/count/total_bytes/kept_bytes/full_sha256/kept_sha256/truncated` 封套，
    JSON 转义膨胀也在块内收敛；封套带形态版本 `{chunked:true,v:1,chunk:{…},text}`，
    判读同时认 `chunked` 与 `v`，只有 `chunked` 键不算封套），装不下的尾段置
    `truncated=true` 绝不静默丢；某块编不出来时按可送出的**连续前缀**重算留痕头再送，
    不丢一块还沿用旧自报值；
    `full_sha256` 是切块前全文哈希、`kept_sha256` 是实际上报正文的哈希，两者不等即
    "这里被截了"的可核验证据；服务端受理侧核验封套自报值（`chunk_invalid`，含
    超块数与 1GiB 总量上限拒绝），不采信 daemon 自证；`run.done` 收尾时服务端
    （`checkRunChunkIntegrity`）再把该场分块自己拼一遍——缺块（`missing_indexes`）、
    自报头不一致（`header_mismatch`）、重复块（`duplicate_indexes`）、正文与自报
    `kept_sha256` 不符（`kept_sha256_mismatch`）都落 `chunk_incomplete` 服务端事件
    （不阻断收尾，评审返修 F8）。`run.log_hash` 仍由适配器在**全量**输出上计算，
    分块不改变证据链语义。
  - 回放与界面（`internal/service/replay.go` + `web`）：新增 `cancel_requested` /
    `cancel_ack` / `interrupt` / `interrupt_ack` / `truncated` 标记，超限分块节点带
    字节数与两个哈希；回放结果新增 `output_truncated` 让"本场有输出被截"在 run 页
    一眼可见，issue 页补「打断」按钮并把「取消」覆盖到 `interrupted`。
  - 与 MISON-40 工作副本回收的接缝（评审 N1，合并 main 时定口径）：收口回执不一律当
    "终态即收"——只有「取消 + `tree_gone=true`」才置 `terminal`（runLoop 退出即
    `releaseWorkcopy`）；`tree_gone=false`（`no_record`/`timeout`/仍有残留）保留现场交 GC
    保留窗口，打断（非终态挂起）即便 `tree_gone=true` 也保留（`stopReclaimsWorkcopy`）。
  - 分块核验收口（评审 N3/N5）：`chunk_incomplete` 分组按 `(src, seq)` 连续性切——同一
    run 里两次内容完全相同的超限输出不再被并成一组误报 `duplicate_indexes`；回放新增
    `chunk_incomplete` 标记与摘要（缺口 reason、缺/重块序号、自报与实收字节/哈希），并把
    有缺口的本场置 `output_truncated`（web 补 marker tone）。
  - 已登记、本期未做的收口项见 ADR-020「边界」：N4 核验一次性把该场正文读进内存且无预算、
    N6 只在 `run.done` 收尾核验、N7 迟到回执被吸收时不留事件、N9 封套 `v` 与
    `protocol.Version` 的兼容口径；N8（`queued/deferred/blocked` 跨 agent 取消）登记在 MISON-47。
  - 已知边界（登记 MISON-51）：本条合入时 `cancelling` 的自动兜底仍走租约过期回收，没有
    与租约无关的 ack 超时 sweep——该边界由 MISON-51 条目补全（扫尾接管 cancelling 收口，
    含"孤儿 run 被人工取消""持有者换机后不再回连"两类）；打断后的**自动续跑**
    （`session_ref` 的服务端消费方）随 MISON-51 一起定案：Phase 1 不做，续跑仍由持有者
    按状态机走 `interrupted → working`，口径见 ADR-020「边界」。
  - 测试：`internal/daemon/protocol/chunk_test.go`（分块有界性/封套核验/哈希口径）、
    `internal/harness/reap_unix_test.go`（真进程树的 SIGINT→SIGTERM→SIGKILL 升级与
    tree_gone 判定）、`internal/service/mison41_runcontrol_pg_test.go`（下发/回执/竞态/
    重放幂等/残留留痕/租约保留与续跑/第二轮打断 ack/跨 agent 403/runtime 过滤/迟到 ack
    吸收/服务端 `chunk_incomplete`，PG17）、`internal/handler/mison41_cancel_pg_test.go`
    （真 daemon 客户端 + 假 harness 脚本端到端：取消真在跑且忽略 SIGINT 的进程树确实退出
    并落 cancelled、掉线期间的取消重连后补投收口（`no_record` 不谎报收干净）、超限输出
    分块截断且 `log_hash` 不变、打断走 SIGINT 软停并可续跑/再取消收口；另用原始 WS 客户端
    验 attach 应答带回 `control`、非持有者 runtime 不收控制帧、跨 agent 取消/打断 403）。
- **run 工作副本回收（daemon GC）**（MISON-40，M3.1-B / ADR-010 §1「隔离工作副本，结束回收（并入
  daemon GC）」）：补齐 P1 遗留的"结束回收"缺口，杜绝任务目录与 worktree 注册无限堆积。
  - 归属清单：daemon 建 run 工作副本时在同级写 `.superade-workcopy.json` 旁车清单
    （run 标识、workspace、kind=worktree/clone/plain、主仓路径、临时分支、活跃租约），
    回收只认带清单的目录；无清单目录一律保留并计入 `kept_unmarked`——绝不递归删除不属于自己的路径。
    「路径在 daemon 的布局里」不等于目录是 daemon 建的：准备阶段清理（`RemoveCreatedUnit`）
    只在目录为空或带本 run 清单时递归删；隔离布局接管既有目录同样要求空目录或本 run 清单，
    既有非空无主目录（崩溃现场）显式失败、不写清单、不动内容。清单先于 git 动作落盘，
    写/建失败留下的是有清单的半成品（GC 认得），不是永久无主残账；回收成功后顺带删空分区目录。
  - 终态即回收：`run.done` / `run.failed` 被服务端确认（ack）后回收 worktree 注册（
    `git worktree remove --force` → 失败退回删目录 + `git worktree prune`，不留悬挂注册）、
    临时分支 `superade/run/<runID>`（摘注册之后才删，避免 git 拒绝占用分支）、目录与清单；
    证据链（转录/用量/head_sha/测试退出码）此前已入服务端库，口径 = 证据仍在、工作副本可删。
    `run.done` 被拒（证据门未过 → 落 blocked）或投递失败时保留现场——blocked 续跑复用同一
    副本（MISON-11「blocked 保留 active」），长期没人续跑由 GC 保留窗口收掉
    （mison37 联合验收里现成钉了这条反向口径）。
  - 工作副本形态对齐 ADR-010 §1：本机仓从 `git worktree add --detach` 改为
    `-B superade/run/<runID>`（分支带 run 标识，与服务端 `workspace_unit` 记录一致）；
    崩溃/打回留下的半成品（kind=plain）由同 run 下次认领清掉重建；
    已有目录无清单/清单属于别的 run 时拒绝复用覆盖（可见失败，不碰别人的目录）。
  - 孤儿巡检：daemon 启动即跑一轮 GC、之后每 `--gc-interval`（默认 30m，env
    `SUPERADE_GC_INTERVAL`）巡检；占用中的 run 保留并续租（`lease_until`），租约过期且超过保留
    窗口（`--gc-retention` 默认 24h，env `SUPERADE_GC_RETENTION`，按清单创建时间与目录 mtime
    较大者起算）的孤儿才被回收；窗口内保留现场（blocked 续跑复用同一副本、人工排障）。
    非终态退出（blocked / 断线 / 超时）保留的现场，由 daemon 把租约推到「此刻 + 保留窗口」——
    窗口从进入保留状态起算而不是从副本创建起算，`--wall-timeout` 大于 `--gc-retention` 时
    也不会在答复续跑前被收掉。
  - 默认工作目录根从"每次进程随机 MkdirTemp"改为固定 `<TMPDIR>/superade-daemon`——
    否则崩溃残留下次启动换了根就永远收不到（桌面端 embedded daemon 同样受益）。
  - 运维口子：`superade daemon gc --workdir <root>` 手动巡检，缺省 dry-run 只列动作清单
    （`--apply` 才真删）、`--retention` 调窗口；根校验拒绝空值、文件系统根、用户主目录、
    根本身是 git 检出（仓库根），守卫跑在 symlink 解析之后（指向主目录/仓库根的 symlink 不能
    绕过），symlink 目标不跟随、越界路径直接拒绝；每轮删除条数/保留原因/
    失败逐条进 daemon 日志（`daemon: gc 巡检 …`），部分失败以 `gc_partial_failure` 非 0 退出，
    不静默吞。
  - 测试：`internal/daemon/gc/gc_test.go`（worktree+分支+注册表全链路回收、dry-run 只列不动、
    悬挂注册 prune、租约/保留窗口/占用保护、无清单与 symlink/越界负向、主目录/仓库根拒绝、
    symlink 指向主目录/仓库根拒绝、`RemoveCreatedUnit` 归属证据、`RetainLease` 挡巡检、
    空分区清理）；`internal/daemon/workcopy_test.go`（清单归属与复用/半成品重建、崩溃孤儿下一轮
    收掉、占用中绝不删、隔离布局拒绝接管既有非空无主目录、失败留下可回收清单、保留窗口续期、
    隔离单元续跑保权限与清单）；`internal/daemon/isolation/isolation_test.go`（`PrepareUnit`
    的 created 口径）；`cmd/cli/daemon_gc_test.go`（CLI 契约：默认 dry-run、--apply、缺参/危险根）；
    `internal/handler/daemonws_pg_test.go` 增终态回收断言（真 daemon 端到端：run 进 review 后
    目录消失、`git worktree list` 只剩主检出、`superade/run/*` 分支与清单清零）。

- **验收门分级：ADR-019 从文档落成产品机制**（MISON-39，M3.1-A / ADR-019、ADR-010 §4 同步）：
  - 关键路径判定目录（`internal/domain/acceptance.go`，表驱动单测）：认证授权多租户、
    迁移 DDL、run 状态机与验收 gate、外部入站验签、发版五类，按 PR 变更文件路径小写
    包含匹配，任一命中即 critical；PR 登记（`POST /runs/{id}/pr`）时服务端经
    `vcs.ChangeFilesProvider` 回读变更清单落 `pr_ref.gate_class/gate_categories` 快照
    （迁移 `0017_acceptance_gate`，expand-only、down 可执行），拿不到清单落 `unknown`
    并按 critical fail closed。
  - 第二路评审请求与结论回流（`internal/service/acceptance.go` +
    `POST /prs/{id}/gate/requests` / `POST /gate/requests/{id}/verdict` /
    `GET /prs/{id}/gate` + `superade gate` CLI + `internal/handler/register_gate.go`）：
    实现方指派异构 Verifier agent（自评/指派实现 agent 写入侧即拒 `self_verification`），
    Verifier 回「可合并 / 修后可合并 / 不可合并」+ P0~P3 最高发现；带 P0/P1 的「可合并」
    拒绝（`p0_p1_open`，ADR-019 决策 5）；结论绑定 head_sha（推新 head 旧 pending 置
    stale 重开）；结论回流三处——服务端请求行、原 issue 系统评论 + issue_context
    权威决策（source=gate，进 `ctxServerOnlySources` 防伪造）、事件脊柱。
  - 合并门分级（`internal/service/pr.go mergePRTx` + `internal/authz/gate.go`）：常规路径
    实现 agent 凭证据门自合（`gate_mode=standard`，非实现者 403 `not_implementer`，
    ci_mode=none/human_override 证据仍须人终审 `requires_human_review`）；关键路径无请求
    409 `gate_verdict_missing`、窗口内 409 `gate_pending`、未通过 409
    `gate_verdict_blocked`；人终审口不受门（`gate_mode=human`），agent 自合不再冒充写
    `review_decision`。状态机 `domain.Guard` 增加 `GateSatisfied`（仅 agent 的
    review→merged，HTTP transitions 请求体拿不到该真值）。
  - 60 分钟降级不留静默（`GateDowngradeWindowDefault=60m`，`Options.GateDowngradeWindow`
    可注入）：超时允许实现 agent 合并，同事务落齐五件——请求置 `downgraded`、自动建返工
    issue（source=autopilot、指派被晾 Verifier、挂同项目）、原 issue「未经独立评审 + 已跑
    证据」评论、托管侧 PR 评论（新能力 `vcs.MergeRequestCommenter`，GitLab/Gitee 实现；
    失败不阻断但如实记审计 `pr_comment`）、审计 `gate.downgraded` + 回放时间线
    `gate_downgrade` 标记（web 回放页与 PR 卡片同步呈现分级）。
  - 测试：`internal/service/mison39_gate_pg_test.go`（PG17）钉死 issue 验收三条——
    伪造"未评审就合并"被拒（critical/unknown 双场景）、降级路径触发返工单且六处留痕可查
    （请求行/返工单/issue 评论/PR 评论/事件脊柱/回放时间线）、PR 评论失败可见；
    `internal/domain/acceptance_test.go` 目录逐类命中/不命中；`TestMergeGateGuards`、
    `TestAgentTokenDeniedDoneMerge`、authz 矩阵用例按 ADR-019 新口径同步。
  - 返修（独立评审"修后可合并"后，逐条 P1/P2 清零，同 issue 同 PR）：
    - 分级清单改走新 `vcs.ChangeFilesProvider`（GitLab `/changes` 解 overflow、
      Gitee files 按 `per_page` 分页对 `total_count` 判完整），同时收 rename 的新旧
      路径——只读 new_path 会让 `git mv internal/authz/gate.go …` 绕开分级；清单截断
      （overflow / 分页触顶）按 `unknown` fail closed（P1-1）。
    - 降级窗口绑定 head：`RegisterPR` 推进 head 时同事务 `StalePendingGateRequestsByPR`
      作废全部旧 pending，合并门再核 `pending.HeadSha==pr.HeadSha`，不符报
      `gate_request_stale`——旧 head 攒下的 60 分钟不再替新 head 开降级后门（P1-2）。
    - Verifier 身份绑定项目：请求只认 `project.verifier_agent_id`（自带不符
      `verifier_mismatch`），并核实现 agent 与 Verifier 的 `agent.harness` 均已配置且
      互不相同（`verifier_harness_unverified` / `verifier_same_harness`）；配置面补
      `PATCH /agents/{id}` 与项目 `verifier_agent_id` 三态更新（P1-3）。
    - PR 留痕改持久投递：`applyGateDowngrade` 不再在合并事务里同步外呼，改同事务入队
      `gate_pr_delivery`（迁移 `0018_verifier_binding`），`MergePR` 提交成功后即时补投、
      失败退避、`RunGateDeliveryLoop` 周期兜底——合并回滚不再留下"已合并"假评论（P2-4）。
    - 打回自动返修：`merge_after_fixes` / `not_mergeable` 结论在 `RecordGateVerdict` 同事务
      把 run 退回 queued（`GuardInput.GateRejectAuthorized` 专用口）、落 `review_decision(reject)`
      与 source=gate 的 issue_context 返工要求、投 rejected 通知；`RecordGateVerdict` 锁序
      改 pr→run→gate_request 与合并路径对齐防死锁（P1-5）。
    - 每条返修各配绕过场景负向用例（rename 分级、清单截断、旧窗口降级、Verifier 自指 /
      同 harness / 未配置、合并失败无假留痕、打回自动返修）。
  - 返修二轮（独立评审按新 head 复核时因渠道中断未出结论，其转录里已给出的新 P1 就地修住）：
    - 验收门信任根的写侧此前复用普通 `update`（矩阵缺省放行 agent/system、角色到
      member），实现 agent 因此可以 `PATCH /agents/{id}` 改写自己或 Verifier 的
      `agent.harness`、或经 `PATCH /projects/{id}` 把 `project.verifier_agent_id`
      重绑到自己可控的 agent——等于自己签发「异构第二路」结论，P1-3 的修复被架空。
      新增动作 `authz.VerbGateTrust`（`gate.trust_config`，user-only 且收紧
      owner/admin，与 MISON-35 集成凭据同口径），落在 harness 设置、带 harness 的
      建 agent、项目 Verifier 重绑三处；项目改名/可见性等普通字段不受影响。
      负向用例覆盖 agent/成员两种身份，并核拒绝后库里原值未变
      （`internal/authz/gate_test.go`、`internal/service/mison39_gate_pg_test.go`、
      `internal/handler/mison39_gate_pg_test.go`）。
    - 独立自查再收三条：`gate.request` 补显式 `actorsFor`（此前吃缺省值，system 主体可开
      第二路请求，而服务层的实现方核验只看 `ActorType == agent`）；分级快照写失败改为以
      `gate_class_snapshot` 真实原因返回错误，不再只记日志、让调用方拿到下一条语句那个
      不相干的 500（`TestMison39GateClassSnapshotFailsClosed` 用 PG 触发器注入写失败，钉住
      head 更新与分级快照同成同败）；`internal/handler/pr.go` 顶部注释仍写 merge 是
      user-only，与 ADR-019 分级后的矩阵矛盾，按现口径改写。
    - 同一轮自查另挖出三条不属于本 issue 的 P1（PR 登记的 repo/host 未受信、第二路评审者
      的输入可被实现方改写、REST 侧 run 归属与租约 fencing 缺校验）和一批治理写面残留，
      已分别登记为 MISON-45 / MISON-46 / MISON-47 / MISON-48，不在本 PR 内改。
  - 返修三轮（同 harness 新上下文的独立评审给出三条 P2 + 两条 P3，逐条修住；异构
    Verifier 结论本轮仍未取得，见下方「合并口径」）：
    - **60 分钟逃生门曾对一类 PR 永久不可达**：合并门扫请求历史时，旧 head 的
      `mergeable` 结论会直接返回 `gate_verdict_stale`，把后面 pending 分支整个跳过——
      「Verifier 评审通过 → 又推了修复提交 → Verifier 从此失联」这条最常态的返修路径
      上，新 head 的降级窗口永远走不到。改为只记 `staleMergeable` 继续扫，无 pending
      时才以该原因拒绝（`TestMison39DowngradeReachableAfterStaleMergeable`）。
    - **换绑 Verifier 不撤销旧授权**：幂等重放只比 head，结论回写只核请求行里的
      `verifier_agent_id`，降级也只核 pending 行——人把 `project.verifier_agent_id`
      换掉（或清空）后，被撤的 agent 仍能凭旧行交 `mergeable` 满足门，或让旧 pending
      替新配置降级。现按项目现行配置复核三处：重放不复用换绑行（旧行置 stale、开新行
      重新计时）、迟到结论 403 `gate_verifier_rebounded`、旧 pending 不得作降级依据
      （`TestMison39VerifierReboundInvalidates` 三个子用例）。
    - **`unknown` 被幂等重放固化**：托管侧一次抖动（超时 / 导出失败 / 清单截断）落
      `unknown` 后，同 head 重复登记直接回放旧行、不重算，该 PR 就被永久钉在 critical，
      Verifier 收到一批本不需要的评审请求。重放分支上若仍是 `unknown` 则重算快照，
      取不到清单依旧落 `unknown`，fail closed 方向不变（`TestMison39UnknownReplayRecomputesClass`）。
    - `gate_class` 的分级来源接口在 CHANGELOG 首条仍写成 `vcs.DiffProvider`，与交付的
      `vcs.ChangeFilesProvider` 不符，按实际口径改正，避免发版说明残留旧名。
    - PR 留痕投递的结算语句带 `state='inflight'` 条件，此前不核影响行数：发送期间行被
      超时回收重投时会静默掩盖竞态。现按 outbox 的「至少一次」口径显式记日志，
      不重复发送也不假装从未发生。
  - 返修四轮（异构 Verifier 在 Oh-My-Pi + DeepSeek 上跑通后的独立结论：无 P0/P1，
    两条 P2 + 三条 P3，逐条修住后才合并）：
    - **分级清单盲信 `Complete` 是 fail open**（P2-A）：托管侧返回 200 而清单为空
      （字段改名、版本差异、未认证返回空对象）时 `Complete=true, Paths=[]` 会直接判
      `standard`，实现 agent 既不需要 Verifier、也不需要降级留痕即可自合并；Gitee
      适配器的完成判定是 `短页 || 读够 total_count`，`total_count=350` 而第一页只回
      20 条时同样被宣布「读完」。现改为：清单为空即 `unknown`（note `empty_changefiles`），
      Gitee 以 `total_count` 为权威口径、只在它缺失时退化用短页启发式
      （`TestMison39EmptyChangeFilesFailClosed`、`TestGiteeMergeRequestChangeFiles`）。
    - **关键路径目录没覆盖信任根的实现面**（P2-B）：`gate.trust_config` 的授权判定
      实际落在 `internal/service/config.go`、`internal/service/workspace.go`、
      `internal/handler/preview.go`、`internal/handler/resources.go`、
      `internal/handler/routes.go`、`internal/handler/daemonws.go`、
      `internal/service/issue_context.go`，这些路径原先全在目录外——新挂一条 agent
      可写 `agent.harness` / `project.verifier_agent_id` 的路由能被判 `standard` 自合并，
      ADR-019 决策 2 的「异构」就成了实现方自己签发的东西。除点名补齐外，另加一条
      会自我变红的守卫：`internal/` 下凡引用 `VerbGate*` 的非测试文件必须被判 critical
      （`TestCatalogCoversNamedTrustRootFiles`、`TestCatalogCoversTrustRoots`、
      `TestMison39TrustRootFilesClassifyCritical`）。
    - **换绑撤销不覆盖已记录的 `mergeable` 结论**（P3-B）：三处守卫都在，但合并门命中
      `mergeable` 时不核项目现行配置，「旧 Verifier 交结论 → 人换绑 → 同 head 合并成功」
      仍放行。现 `mergeable` 分支同样核现行配置，不一致即 409 `gate_verifier_rebounded`，
      按新 Verifier 重开请求后合并恢复可用（`TestMison39VerifierReboundInvalidates`
      新增子用例）。
    - **唯一约束冲突后的竞态分支不可达**（P3-A）：`CreateGateRequest` 撞
      `gate_request_pending_once` 后在同事务里再查 pending，PostgreSQL 语句报错即进
      aborted，只能拿到 `25P02`——那段「回放既有 pending」是死代码。改为如实返回
      409 并在注释里写明并发窗口由调用方重放（重放会走前面的幂等分支），不再留
      一条永远执行不到的查询。
    - **`POST /runs/{id}/pr` 响应里的 `gate_class` 与库内不一致**（P3-C）：首次登记
      响应直接缺 `gate_class`，head 更新响应给的是旧分级，而 `unknown` 重放分支却回写
      了内存结构。三条路径统一走 `applyGateSnapshot`，实现方从登记响应就能读到自己的
      判定级别（`TestMison39RegisterResponseCarriesGateClass`）。


- **M3 exit 联合验收与 P1b 文档收口**（MISON-37，M3 / SPEC-P1-01 §7）：
  - 全链路联合 e2e（`internal/handler/mison37_m3exit_pg_test.go`，PG17，全部 fake/httptest、
    无真实外部凭据）：飞书群 @机器人消息（假长连接出口形状）→ 未绑定挂起 → 认领闭环 →
    建 issue(source=im)+channel_binding(in) → 真实 daemon WS 走国产 qwen-code harness
    （假 CLI fixture）→ run 注入技能正文断言 → agent 登记 Gitee PR → 服务端 CI 回读核验
    head_sha 进 Review → agent 评审 403 / 人 approve 过合并门（回读 tip + PUT merge）→
    merged 回推原 chat 原话题与私聊卡片。同链钉死：伪造 HTTP 事件 401 入事件脊柱、
    重复消息不重复建 issue、未绑定身份不起 run、VCS 回读失败的产出 Blocked 不进 Review
    （假 done 防线）。
  - 观测补齐（进现有 Prometheus 面）：`superade_run_dispatch_total{harness}`（国产 harness
    运行占比，注册表外名折叠 other）与 `superade_vcs_readback_total{provider,op,outcome}`
    （Gitee 回读失败率），标签全为服务端有限枚举。
  - 桌面 headless 降级链组件级串门（`internal/desktop/mison37_headless_e2e_test.go`）：
    真实 Resolve→编排监管→WebView 检测失败→浏览器降级决策与提示语→系统浏览器拉起命令
    捕获→优雅收尾；GUI 人眼项按 README 桌面小节手工清单验收。
  - 文档收口：README 新增 P1a/P1b 特性矩阵（Gitee、第二 harness、飞书接入回推、桌面开箱、
    Skills 最简标为已交付并给入口）与 CLI claim/skill 补全；`docs/architecture.md` 补
    `internal/vcs`/`internal/desktop`/`cmd/desktop` 目录职责、飞书回推与桌面降级两节信任
    边界、迁移编号表更新；`docs/observability.md` 补两指标目录、Gitee 回读失败告警与
    飞书断线（5.6）/推送失败定位（5.7）runbook。
- **验收门分级：关键依赖清单变更进 critical**（MISON-52，来源 MISON-42 Verifier 评审的
  口径盲区留档）：`CriticalPathCatalog` 新增第六类 `critical_dependency`，模式
  `go.mod`/`go.sum`——依赖清单变更整类判关键路径。此前纯清单 PR 不命中任何模式：
  pgx 5.7.6→5.13.0（带 4 条未修公告、1 条 high，返工出 MISON-53）即以 standard
  合入。Verifier 原口径是「清单中升级了 jwt/pgx/websocket 等关键类别直接依赖 →
  critical」，但分级输入只有变更文件清单、看不见 diff 里改了哪个依赖，收窄需要
  先引入 diff 内容解析这条新信任通道（MISON-45 同源议题），故按「宁误严不漏放」
  取超集。`pr_ref.gate_categories` 无取值 CHECK，加类别不需迁移；
  `TestCatalogIsEnumerable` 的类别枚举与 0017 注释同步，用例先红后绿。

### Changed

- **CI/发版工作流的 action 钉到不可变 commit SHA**（MISON-52，来源 MISON-42 Verifier
  评审留档 F-4）：`.github/workflows/` 内全部 `uses:` 由浮动 tag 改为 40 位 commit SHA
  并保留版本名行尾注释——`actions/checkout` `3d3c42e5…`（v7.0.1）、`actions/setup-go`
  `d8cbb804…`（v7.1.0）、`actions/setup-node` `49933ea5…`（v4.4.0，仅钉不升 major）、
  `softprops/action-gh-release` `4b16ca36…`（v3.1.1）。钉的即浮动 tag 当时的解析结果，
  行为零变化；动机是浮动 major tag 会让实际执行的代码在两次评审之间移动（评审 F-3：#9
  的 head 早于 v3.1.1 发布，评审描述与 head 上曾执行的已非同一份代码）。v0.2.0 发版链路
  里 action-gh-release 执行的即 Verifier 核过 `action.yml` 的 v3.1.1，MISON-44
  「记下 `@v3` 当时解析到的版本」就此固定。`dependabot.yml` 已开 `github-actions`
  生态，钉 SHA 后照常提 bump PR。
- **依赖基线收口**（MISON-42，M3.1-D）：清掉自 12-23 挂着的 5 条 dependabot PR，逐条读上游
  changelog 与破坏性变更后合入，依赖线上不再有长期 open 的升级 PR；升级带来的安全修复单列在下面的
  `### Security` 段。
  - `github.com/jackc/pgx/v5` 5.7.6 → 5.13.0。行为变更已核：5.9.0 起要求 Go 1.25+（本仓
    `go 1.27.3`）；5.11.0 把 URI 与 keyword-value 连接串解析重写为对齐 libpq（`+` 不再解成
    空格、百分号编码非法即报错、裸 IPv6 需方括号、重复参数取最后一次等），本仓自带配置与测试
    用例是 `postgres://user[:pw]@host:port/db?sslmode=...` 的简单形态、未踩到这些边界，但
    生产 DSN 由部署方经 `SUPERADE_DATABASE_URL` 提供（`internal/config/config.go:35`），
    外部连接串的边界行为以 pgx 5.11.0 release note 为准；5.11.0 的 `Rows` 新增 `TypeMap`、
    5.12.0 的 `BatchResults` 新增 `Tx` 只影响自定义实现（本仓只消费这两个接口）；`date`
    开始拒绝非法日期、`timestamptz` 文本扫描改回本地时区（影响 JSON 里的时区呈现）。其余
    行为差异见 [pgx CHANGELOG](https://github.com/jackc/pgx/blob/v5.13.0/CHANGELOG.md)。
  - `github.com/golang-jwt/jwt/v5` 5.2.1 → 5.4.0。5.4.0 的三项校验收紧（段内含 CR/LF 判畸形、
    `MapClaims` 的 `exp=0` 视为过期、非法 `aud` 报 `ErrInvalidType`）不触及
    `internal/identity/tokens.go` 的 HS256 + `WithIssuer` + `WithExpirationRequired` 签发与
    校验路径（全仓不使用 `MapClaims`）。
  - CI 与发布工作流：`actions/checkout` v4 → v7、`actions/setup-go` v5 → v7、
    `softprops/action-gh-release` v2 → v3（三者都跑在 Node 24 运行时，hosted runner 下限
    v2.327.1，`ubuntu-latest` 满足）。checkout v6 起 `persist-credentials` 不再写仓库本地
    git config、改存 `$RUNNER_TEMP` 下独立文件，本仓工作流没有需要认证 git 的 step；
    fork PR 检出限制（`pull_request_target` / `workflow_run` 检出 fork 代码需显式
    `allow-unsafe-pr-checkout`）不是这跳 v4 → v7 引入的行为差异：checkout v4.4.0
    （2026-07-20，与 v5.1.0 / v6.1.0 同批）已 backport 该变更，升级前 `@v4` 就解析到
    v4.4.0、main 本就跑在这条限制下；本仓触发器（push + pull_request）也用不到这条路径。
    发版链路里 `softprops/action-gh-release@v3` 的首次真实执行发生在下一个 `v*` tag push
    （MISON-44 v0.2.0），失败按 revert 回 v2 重打 tag 处理。
- **`github.com/jackc/pgx/v5` 5.13.0 → 5.14.1**（MISON-53 跟进，安全升级见下面的 `### Security` 段）：
  只动 `go.mod` / `go.sum`，传递依赖 `github.com/jackc/puddle/v2` 随之 2.2.3 → 2.2.4（pgx 5.14.0 要求）。
  需要部署方注意的一条行为变更：5.14.0 起 `sslmode=verify-ca` 且没有配服务端根证书
  （`sslrootcert` / `PGSSLROOTCERT` / `~/.postgresql/root.crt` / `TLSConfig.RootCAs`）时也校验主机名，
  与 `verify-full` 一致——原先靠「不校验主机名」连上的库会开始报主机名不符，这是修复
  GHSA-w722-7wvf-5whx 的预期结果，配上根证书即可保留原 `verify-ca` 语义；已配根证书的
  `verify-ca` 不变。本仓自带的配置与测试全部是 `sslmode=disable`（12 处），生产 DSN 由部署方经
  `SUPERADE_DATABASE_URL` 提供（`internal/config/config.go:35`），所以这条只影响部署方的 TLS 选项。
  其余变更核过、不触及本仓用法：PostgreSQL 14 起不再支持（上游测 15–19，本仓 CI 与文档是 17）；
  `pgxpool.NewWithConfig` 对 `HealthCheckPeriod <= 0` 改为返回错误（此前是后台健康检查 panic 崩进程），
  本仓 11 处建池都先 `pgxpool.ParseConfig`、其默认仍是 1 分钟；`CopyFrom` 拒绝超过
  1,073,741,822 字节的字段（本仓不用 `CopyFrom`）；`LoadTypes` 的类型名解析改为按 SQL 类型名
  （大写与保留字需双引号、不在 search path 的需带 schema、匹配不到即报错，本仓无调用）；
  两条 simple 协议 sanitizer 修复只在「simple 协议 **且** 带参数」同时成立时才被触达——注意无参数
  时 pgx 也走 simple 协议（`conn.go:551-553`「Always use simple protocol when there are no
  arguments」），但 `execSimpleProtocol` 仅在 `len(arguments) > 0` 时才调
  `sanitizeForSimpleQuery`（`conn.go:616-618`），零参数 SQL 原样直发、不进被修复的那段。本仓不设
  执行模式：带参数的 sqlc 查询走默认 `QueryExecModeCacheStatement`（扩展协议）；无参数的查询
  （如 `internal/store/migrate.go:62` 整文件执行迁移 DDL，`migrate.go:22` 的注释即此意）虽走
  simple 协议，但不带参数、不进入该 sanitizer。故两条公告在本仓自带路径下不可达。与 `sslmode`
  对称的另一面：部署方可在 DSN 里带 `default_query_exec_mode=simple_protocol`（从连接串读取，
  `conn.go:219`）让带参数查询落到该 sanitizer——本仓无处设它（全仓零命中），那种形态在 5.14.1
  之前是可达的、升级后被修。
  其余行为差异见 [pgx CHANGELOG](https://github.com/jackc/pgx/blob/v5.14.1/CHANGELOG.md)。

### Fixed

- **回放 attempt 归属与评审等待不再跨时钟源比较**（MISON-49，M3.1 跟进）：
  `TestReplayReworkAttemptTwoFailureLocate` / `TestMison19M2ExitJointE2E` 的间歇（本机
  稳定）红不是负载，而是同一条比较链混了三个时钟：事件脊柱 ts 用 app 侧 `time.Now()`、
  `run_event.created_at` 与 `review_decision.decided_at` 用库侧 `DEFAULT now()`、
  `run.review_requested_at` 用服务注入时钟。app 与库不同机（容器/VM 部署，本地实测
  Docker VM 钟超前宿主约 170ms）时偏差一翻转：打回决策落进下一轮
  （`a1.FailureReasonCode=review_rejected`）、新一轮转录落回上一轮（`a0=4 a1=0`）、
  评审等待算出负时长被"只取可信段"静默丢样（lead/wait 3/2）。修法是写侧定号：
  - 迁移 0022（expand-only）：`run_event` 与 `review_decision` 各加 `attempt` 列，
    写入事务在已持 run 行的调用方就地盖当时轮次（daemon 上报、usage、pr.created、
    live_note、取消/打断等服务注入路径全覆盖）；`CreateReviewDecision` 的
    `decided_at` 改显式取 `s.now()`，与 `review_requested_at` 同钟源。
  - `RunReplay` 的转录、评审决策与返工上下文节点归属改读定号列，时间边界推断只留给
    审计脊柱与上下文问答节点；存量行按 0 归属（发版前无真实多轮历史，行为可见不冒充）。
  - 回归（对旧实现任何机器必红）：`TestReplayAttemptAttributionUnderClockSkew` 用
    UPDATE 注入 ±2h 库钟偏移，复现并钉死两种历史签名；
    `TestMetricsReviewWaitSampleClockConsistent` 把服务时钟拨到库钟 +2h 走批准，
    钉住 decided_at 的写侧钟源与等待样本不丢。

- **验收门分级的五条 P3 跟进收口**（MISON-50，MISON-39 / PR #33 三轮评审登记，随 `66fe525`
  合入后单独落点）：
  - Gitee 分级清单末页加固（`internal/vcs/gitee_webhook.go`）：`total_count` 比托管侧单页
    实际条数还小是自相矛盾响应，原判定 `read >= total_count` 会在首页即宣布清单完整、
    越过边界之后的页漏进不了分级。修后 total_count 越界仍要求落到短页（或空页确认）才判
    完整，一路满页触顶照旧 `Complete=false` fail closed。回归
    `TestGiteeTotalUnderreportKeepsPaging` 用假服务钉死谎报形状与恰为整倍数的确认页。
  - 关键路径目录不再误伤前端代码树（`internal/domain/acceptance.go`）：裸关键词模式把
    `web/app/dashboard/gateway/page.tsx`（命中 `/gate`）、`web/lib/useCallback.ts`（命中
    `callback`）、`web/components/changelog.tsx`（命中 `changelog`）、
    `web/pages/auth/login.tsx`（命中 `/auth/`）等纯前端 PR 整批抬成 critical、白占 Verifier
    额度。新增按仓库根前缀的 `web/`、`desktop/` 豁免（`frontendExcludedPrefixes`）：豁免只
    作用于这两棵前端树自身，混合 PR 里的服务端关键文件照旧命中，`internal/` 下同名路径
    照旧「宁误严」。逐类补「前端同名路径不得命中」反向用例。
  - 前端树豁免按类别有界（与 MISON-52 的接缝，delta 送审期登记的三条随二次 rebase 收口）：
    豁免只作用于关键词类别，关键依赖清单（go.mod/go.sum）在任何树下都算 critical——
    desktop/ 是 Go 原生客户端树，将来落一个 `desktop/go.mod` 不能被树前缀静默漏放
    （今天无此类文件，先把口径钉死）。`docs/architecture.md` 的类别列举同步补第六类；
    #48 的「npm 清单」用例改用根路径，使其 nil 成因钉在「无模式命中」而非漂成「命中
    web/ 豁免」。
  - 合并门 mergeable 分支不再吞内部错（`internal/service/acceptance.go`）：`verr != nil ||
    cur != r.VerifierAgentID` 一把吞，把 get_issue / get_project 的非 ErrNoRows 故障并入
    「换绑撤销」报 409 `gate_verifier_rebounded`，将本该 500 重试的库故障带偏成排障方向。
    修后与 pending 分支同口径：内部错冒泡，「查到且不一致 / 未配置」才落 409。回归
    `TestMison50MergeableBranchErrorSemantics`（DROP TABLE 注入真实内部错 → 500 get_project；
    清空 Verifier → 409 语义不变）。
  - 前端删除已废弃的 `followup_queued` outcome 死键（`web/components/comment-editor.tsx`，
    MISON-46 评审 P3）：MISON-46 已把 steer 降级 outcome 改为与 wake 分支同词汇的 `queued`，
    且 0003 的 `trigger_outcome_outcome_chk` 历史上就没允许 `followup_queued` 落库，该键
    永不命中，留着会让后来者以为存在第六种 outcome。
  - `TestCatalogCoversTrustRoots` 的已知边界按现状接受并在注释登记：别名导入绕不过（符号
    字面量仍在文件文本里），能绕的是刻意间接化（已覆盖文件里取别名常量、未覆盖文件用裸
    变量调用）；守卫防「顺手漏登记」而非蓄意规避，防蓄意靠点名信任根文件 + MISON-45 只读
    受信源 + 人终审，调用点扫描式升级按需再议。

- **工作副本租约与失败路径两处收口**（MISON-54，MISON-40 第二轮独立评审的 P3 跟进）：
  - 占用中续租改为单调（`gc.decideAndAct` 取 `now+TTL` 与既有 `lease_until` 的较大者，
    更短就不写、只记 `keep_active` 并在 reason 说明）。修前：run 非终态退出时
    `retainWorkcopy` 已把租约推到「此刻 + 保留窗口」，但它置位 `finished`/摘出占用表之前
    若恰有一轮 `gcPass` 快照到该 run，active 分支会把刚承诺的保留窗口覆写回
    `now+3×gc-interval`（默认 24h → 90m），长 run 的 blocked 现场可能在人答复续跑前被收掉；
    撞车窗口毫秒级、巡检默认 30m 一次，概率极低，故按 P3 随 #34 合入后单独落点。
  - `prepareWorkdir` 在 `MkdirAll`/隔离权限设置/首次写归属清单自身失败（磁盘满、权限）时
    补一次 `gc.RemoveCreatedUnit`：这种目录还没有清单，GC 只能按 `kept_unmarked` 永久留着；
    归属证据判据不变（空目录或带本 run 清单才删，非空无主目录拒绝并留日志），git 动作之后的
    失败仍按 MISON-40 F4 留「有清单的半成品」交 GC 回收。
  - 回归：`gc_test.go` 钉住「`RetainLease(24h)` 后紧接一轮 active 续租不被改短、既有租约更短
    时照常延长」；`workcopy_test.go` 钉住首次写清单失败后平铺与隔离两种布局都不留空目录
    （写清单失败无自然触发点，经包级写入口注入）。


- **ci_mode=ci 的 daemon run.done 无法进 Review**（MISON-37 联合验收发现）：`RunDone`
  此前在调用方未自称核验来源时缺省盖 `claimed_verified_by=daemon`，而核验器在 ci 模式把
  自报 daemon 结论一律拒绝（`daemon_self_attested`），导致真实 daemon 上报的完成永远在
  到达 VCS CI 回读之前就被挡成 Blocked——生产主链路（SPEC-P1-03 §3 Working→Review）走不通。
  WS run.done 的缺省改为不声称任何核验来源：ci 以 VCS 回读判定、none 仍按隔离执行降级
  （verdict 记 daemon）；HTTP transitions 里显式自称 `verified_by=daemon` 仍按自报拒绝
  （假 done 防线不变）。回归由联合 e2e 的 review 路径与 `mison37` 用例钉死。

- **飞书回推：通知多渠道启用 + channel_binding 出站**（MISON-36，M3 / SPEC-P1-01 §4 P1b
  Must「飞书接入最小版（channel_binding 回推）」+ SPEC-P1-02 §15 P1b「user_notify_pref
  增强」+ ADR-013 §1「IM 即工作入口」闭环半边）：
  - 出站发送面（`internal/integration/feishu` 同包扩展，复用 M3-E 的集成凭证模型）：
    im/v1/messages 发文本与基础消息卡片（中文文案、无按钮——卡片交互式审批不做，
    approve/merge 仍在 Web/CLI），im/v1/messages/{id}/reply 回原话题；
    tenant_access_token 运行期内存态缓存（到期前 5 分钟提前刷新、鉴权类业务码自动作废，
    secret 经 secret_ref 信封打开，不落盘、不进日志、不进 URL）。
  - 回推触发集：对存在 `channel_binding(direction='in')` 绑定的 issue，在 run 进入待评审、
    评审打回（含 reason）、run 阻塞（inquire 等待确认时附问题摘要，证据缺失按原因码人话化）、
    合并完成与 issue 状态变更五个节点回原 chat/thread；同 issue 短时间多事件按合并窗口
    （默认 15s）并成一条防刷屏。落点选在 MISON-17 既有通知挂点（`notifyRunTx` /
    `SetIssueStatus` 事务内入队）：事件行与业务写同事务提交（不存在"状态变了却没人知道"），
    外呼由 server 进程内投递循环在事务外执行（不回压主流程）。
  - 投递留痕与有界重试：迁移 `0016_feishu_outbound` 新增 `feishu_outbound` 出站队列
    （pending/inflight/sent/failed/suppressed 状态 + attempts + 退避位；30s 起指数退避、
    封顶 2h、5 次上限后 failed 留 last_error；down 可执行）。多副本安全：认领走
    FOR UPDATE SKIP LOCKED，崩溃遗留 inflight 由宽限回收。机器人自发消息在入站即终态丢弃
    （M3-E 防自激），回推不会在群里滚出第二个 issue。
  - 通知多渠道启用：投递判定按 `user_notify_pref` 支持 inapp+feishu 双渠道——飞书私聊
    提醒默认关、逐类显式 opt-in，仅对有 `external_identity` 映射（union_id/open_id 按键
    前缀判型）的成员投递，无映射静默回落站内；预算预警/超限同走该判定。
    `SetNotifyPref` 守卫从"只接 inapp"改为按渠道接通状态真实判定：feishu 可写，
    email 本期保持诚实报错（`channel_not_available`）——最小 SMTP 不做：自托管部署
    没有现成可信发信域，裸 SMTP 凭据与可达性都无法代用户把关，宁缺毋滥；接入计划
    归 P2「notification 多渠道」（SPEC-P1-02 §15）。
  - Web/API：通知设置页新增「飞书私聊提醒」开关组（渠道接通与本人映射可用性可见，
    `GET /api/v1/notifications/channels`）；新增集成页（飞书配置/连通性自检/
    「发送测试消息」按钮，`POST /api/v1/integrations/feishu/test-message`，
    仅 workspace admin，未激活/未绑定显式报错）。新路由挂 `register_feishu_out.go`。
  - 观测：`superade_feishu_outbound_total{target,result}`（回推成功率）、
    `superade_feishu_outbound_queue{state}`（队列水位）入 Prometheus。
  - 测试：假开放平台契约测试（发送/回复封套、token 缓存与作废、错误不回显凭据）；
    PG17 集成——触发矩阵（哪些节点发/不发）、合并窗口并条、失败退避至上限落 failed、
    未绑定 issue 不受影响、pref 生效矩阵（feishu 开/关 × 有/无映射）、回推载荷不含
    密钥/token 断言、test-message 端点 HTTP 语义。真实凭据不进 CI。
  - 边界：不做企微/钉钉（枚举留位，P2）；不做卡片交互审批；不做 email SMTP。

- **飞书入站：出站长连接事件 → 身份映射 → 建 issue**（MISON-35，M3 / SPEC-P1-04 §一
  「飞书事件走出站长连接，内网部署只需出站」+ SPEC-P1-01 §4 P1b Must「飞书接入最小版」入站半边）：
  新增 `internal/integration/feishu` 协议组件——飞书事件订阅长连接客户端（自研 WS protobuf
  帧封套：分片重组、先入库后 ACK（系统故障回 500 触发平台重投，去重行与建单同事务，
  重启/DB 抖动不吞事件）、应用级 ping/pong 心跳与静默断线检测、指数退避重连；
  帧格式与官方 MIT 开源 Go SDK 生成代码及两个第三方客户端交叉核对，许可证审查结论记录在 PR，
  未引入 SDK 以避免 gogo/protobuf 与其全量事件模型进依赖树）与连通性自检 REST 面
  （tenant_access_token / bot 信息 / endpoint 申请）。集成配置端点
  `PUT/GET /api/v1/integrations/feishu`（app_id + app_secret 经 SecretBox 信封落
  secret scope=integration，只存 secret_ref；GET 全程脱敏绝不明文回显；轮换原地覆盖密文并
  清验证态）与 `POST /api/v1/integrations/feishu/verify`（三步真实自检，成功后回写
  bot_open_id 并置 active）；鉴权 `integration.manage`（仅 workspace owner/admin 的真人，
  agent token 403）。入站：长连接事件规范化后进现有三要件管道（`external_event_dedup` 按
  event_id 去重、事件类型 allowlist 缺省仅 `im.message.receive_v1`、身份映射 union_id 优先
  回落 open_id，未绑定进 `pending_claim` 认领队列），与 HTTP 回调端点共享同一条管道与去重库，
  不为飞书旁路；机器人自发消息按 machine 处理（不建单、不进认领队列，防回推自激）。
  群消息→issue 最小映射：config 定义 chat_id→project 绑定，已绑定群内 @机器人 的文本消息建
  issue（source='im'、originator_user_id=映射用户、标题取首行、正文取全文），同事务落
  `channel_binding(direction='in', thread_id=message_id)`；迁移 `0015_feishu_inbound` 为其补
  部分唯一索引（不同 event_id 重推同消息的幂等终防线，同消息重放绝不重复建单；down 可执行）。
  观测：连接态 gauge、重连计数与 `inbound_callbacks{provider="feishu"}` 分判定入账；
  全部拒绝/丢弃/挂起路径写事件脊柱。测试：假飞书 WS 服务端契约测试（连接/ACK/分片/卡片/
  断线重连/凭据失败不泄密）、PG17 集成 e2e（配置脱敏、轮换清态、认领后建单、双路幂等重放、
  伪造签名/未知类型/未绑定三拒绝路径入脊柱断言、跨模式共享去重、链自洽）；真实凭据不进 CI。
  边界：回推/卡片/审批按钮归 M3-F；企微/钉钉仅枚举留位（P2）；多副本部署时各副本独立建连、
  飞书按连接负载均衡投递，重复事件由去重与唯一索引兜底；HTTP 回调端点按 provider 全局定位
  集成，仅支持配置了单一 feishu 工作区的形态（≥2 个工作区时报 provider_ambiguous 明确拒绝），
  长连接路径按集成独立、不受此限。


- **MyGo 桌面开箱（内置 daemon / WebView 检测降级）**（MISON-34，M3 / SPEC-P1-01 §4 P1b Must、
  ADR-001 / ADR-015 端形态）：新增 `cmd/desktop`（`superade-desktop run|doctor|version`）与
  `internal/desktop` 核心包。桌面以子进程拉起并监管本机 server 与 embedded daemon：内核级
  单实例锁（强杀后随进程消亡自动释放）、`/healthz` 有界健康探测、崩溃有界重启（10 分钟窗口
  5 次、指数退避封顶 30s、超限停下指向日志）、Ctrl-C/SIGTERM 优雅停机、日志与运行状态归集
  `~/.superade/desktop`（数据目录 0700、密钥/状态/token 文件 0600；首启自动生成 server 三把
  密钥）。数据默认全本地：`SUPERADE_HTTP_ADDR` 通配监听收敛为 127.0.0.1 并显式提示，呼应
  「代码不出本机」。前端承载 = 系统 WebView 原生窗口（MyGo，`github.com/egoist/mygo` v0.11.1，
  MIT 许可、纯 Go 无 cgo——ADR-001 指定框架，依赖经 build tag `superade_mygo` 隔离，默认构建
  不含）；WebView 检测不可用自动降级系统默认浏览器打开 `--ui-url` 并打印明确指引，两条 UI 路
  都不通时报错给手动访问指引、不留白屏挂死；`--frontend auto|webview|browser` 显式指定不可用
  即报错不静默换路，决策函数注入 stub 全矩阵单测。`superade-desktop doctor --output json` 逐项
  自检二进制/端口健康/进程态/数据库/WebView 可用性/前端决策。Makefile 新增 `desktop` 目标
  （darwin 必做；MyGo 无 cgo，linux/windows 交叉编译门同过），CI 新增 `desktop` job（单测 +
  带 tag 编译/vet + 四平台交叉编译门，不跑 GUI）。测试覆盖崩溃重启上限、单实例互斥、优雅退出、
  残留进程组回收、token/URL/数据目录解析与降级决策矩阵；GUI 手工验收清单写入 README 桌面小节。
  **构建口径变化**：MyGo 依赖要求 Go >= 1.27.3，主模块 `go` 行相应从 1.26.0 上调（CI 经
  `go-version-file` 自动跟随）。边界：自动更新、签名公证与安装包分发后置；无新迁移。


- **外部身份待认领队列（claim API / Web / CLI）**（MISON-32，M3 / SPEC-P1-03 §0(c)）：
  把「未绑定外部身份来件挂起」做成可操作闭环。迁移 `0013_claim_record` 为 `pending_claim`
  expand 补 `claimed_by`/`claimed_at`（附可执行 down 与队列索引），sqlc 生成物随交。新增
  `GET /api/v1/pending-claims`（provider/status 过滤；每行带同一外部身份的来件计数与首末
  来件时间摘要；payload 原文属外部不可信内容，任何出口不回显）、
  `POST /api/v1/pending-claims/{id}/claim`（写 `external_identity`——同键幂等 upsert 不重复
  行、已绑定他人显式 409 拒绝不覆盖、目标非本空间成员 422；置 bound + 绑定人/时间，事件脊柱
  同事务留痕 actor=user 含理由；绑定后同身份来件按三要件正常放行）与
  `POST /api/v1/pending-claims/{id}/dismiss`（置 dropped；忽略不放行，后续来件仍挂起）。
  权限：代认领与忽略仅 workspace 管理员，普通成员只能认领给自己，agent token 一律 403
  （新增 Gate 动作 `claim.read/bind/dismiss`，user-only）。Web 新增「认领队列」页
  （`/claims`，非管理员只见与自己相关的可认领项）；CLI 新增 `superade claim list|bind|dismiss`
  （`--me`/`--user`，`--output json`）。新路由集中在 `internal/handler/register_claims.go`，
  入站三要件管道零改动。
- **Skills 最简可用（数字员工带技能上岗）**（MISON-33，M3-D，SPEC-P1-02 §10「P1 Should 最简可先只
  `skill`+`agent_skill_binding`」）：`skill` 表 expand 增 `description`/`content`/`visibility`/
  `created_by*`/时间戳/软删（迁移 `0014_skill_content`，附可执行 down）。新增 REST：
  `GET/POST /api/v1/skills`、`GET/PATCH/DELETE /api/v1/skills/{id}`（名字空间内唯一，重名 409；
  可见性沿用 agent 同规则——private 仅创建者/空间管理员可见可编辑，越权按不存在；PATCH 部分更新且
  revision 单调 +1；DELETE 软删、收紧到 owner/admin）；`GET/PUT /api/v1/agents/{id}/skills` 整组替换
  绑定（同事务原子：混入不存在/已软删 id 显式 400、旧绑定原样保留；非管理员不得绑定他人 private），
  绑定动作写事件脊柱（`skill.create/update/delete`、`agent.skills_update`）。run 注入按 ADR-018 §1
  最小上下文：`RunPrompt` 现读绑定拼装技能段（名字序稳定），单条 2000 / 总量 6000 rune 双预算，超限
  截断或整条省略并留 `skills_truncated` 显式标记 + WARN 日志 + run.start 载荷回传引用
  （`LaunchSpec` 增 `SkillsRef` 最小结构）；绑定变更只影响下一次 run 组装，在跑 run 的提示词不受影响。
  CLI 增 `superade skill list|get|create|bind`（`--content-file` 收多行正文，`--skills ""` 全解绑）；
  Web 增 /skills 技能库页与数字员工页技能绑定视图（中文文案）。完整 Skills 生态（Marketplace/版本
  分发/跨空间共享/依赖图）属 P2，不在本次。

- **Gitee 代码托管适配**（MISON-30，M3 / SPEC-P1-01 §4 P1b Must、§7 M3 exit，SPEC-P1-04 §一
  「首批托管 P1b=Gitee」）：新增 `internal/vcs/gitee.go` Gitee 公开 v5 适配器（开 PR、读 PR
  状态与 `head_sha`、以提交检查 check-runs 回读该 SHA 的 CI 结论、合并门），经 `internal/vcs`
  的 `Router` 按 `repo.host_kind` 分派，GitLab 行为不变、未支持 kind 显式拒绝不静默降级；
  token 从 `repo.auth_secret_id` 信封解密后经 `Authorization: Bearer` 头取用，不落盘、不进
  URL 与错误文本。`internal/vcs/gitee_webhook.go` 补入站验签原语（Gitee 原生签名模式：
  毫秒时间戳头 + `X-Gitee-Token` = base64(HMAC-SHA256(`ts\nsecret`))，兼容密码模式与
  urlEncode 变体）与自动配 hook（`encryption_type=1` 只订阅 push/merge_request）。repo 注册链路
  打通：`POST /repos/{id}/verify` 对 `host_kind=gitee` 走真仓库校验、`repo_webhook` 按原生
  协议落 `sign_algo=gitee-sign`、配了回调基址时自动建签名模式 hook；入站三要件（验签 / ±300s
  时间窗 / 事件 allowlist / 外部身份映射 / 去重）按 `sign_algo` 分派、与 GitLab 共用同一条
  `processInbound` 管道。证据核验 `ci_mode=ci|none` 语义与 GitLab 完全一致（none 降级复用现状、
  无新增 gate）。无新迁移（`repo.vcs_kind` 的 CHECK 自 0001 已含 `gitee`）。契约测试全部走
  httptest 假 v5 端点（开 PR、状态回读、CI 回读、伪造 / 时间窗外重放被拒四条路径钉死），
  e2e 以 GitLab 骨架同构改写为 Gitee 版（建 PR → `pr_ref` 回读 → 证据核验进 Review → 人合并）。

- **第二 harness：Qwen Code 适配 + registry 选型**（MISON-31，M3-B，SPEC-P1-01 §4 P1b Must、
  SPEC-P1-04 §一、ADR-018 §6）：新增 `internal/harness` 的 Qwen Code（国产，阿里开源）无头适配器
  （`qwen --output-format stream-json`，提示词走 stdin；resume/usage/证据映射按其公开事件形态钉死），
  与 Claude Code 并列为一等公民 harness。daemon 侧改为 registry 装配：`--harness auto`（新默认）
  按优先级探测选型并把全部可用 harness 及版本上报 hello，`run.prepare` 点名后从表内取适配器，
  点名不可用显式失败不静默换；服务端点名改为按 hello 顺序确定性取首个（原 map 随机序）。
  能力协商按 ADR-018 §6 降级矩阵：Qwen Code 无头模式无运行中注入通道，`steer_in_flight=false`，
  steer 降级为后续 run（可观测，与 claude-code 同口径）。`superade doctor` 增第四查，枚举本机
  全部一等公民 harness 的探测结果（版本/能力/未装原因；纯连远程 server 的机器未装不计入失败）。
  可执行路径一律 `--claude-bin`/`--qwen-bin` 或 `SUPERADE_CLAUDE_BIN`/`SUPERADE_QWEN_BIN` 注入。
  契约测试用自写假 CLI fixture 离线跑（事件流/usage/evidence 映射 + 失败分类），live 测试
  默认 skip。无新表无迁移；agent 级 harness 指向（SPEC `agent.kind`）待后续迁移落地。
- **示例项目 + DoR 模板 + M2 exit 联合验收与 §6 指标**（MISON-19，M5-F，SPEC-P1-01 §4 Should、
  §6 度量、§7 M2 exit）：
  DoR 模板服务端化——`GET /api/v1/templates/dor` 提供 3 套结构化验收清单模板
  （功能开发 / 缺陷修复 / 数据任务，模板为服务层代码常量，无表无迁移），Web 建需求表单改读
  服务端模板（替换 MISON-12 前端硬编码；「无（自己写）」保留为本地空选项，模板拉取失败不
  阻断建单）。示例项目一键创建——`POST /api/v1/projects/sample` 或 CLI `superade sample`：
  建示例项目 + 3 条带 DoR 验收与协作意图示例（assign/inquire/ready_to_merge/notify）的需求，
  ci_mode 取 none 演示无流水线降级口径；workspace 内项目名与 slug 均有唯一约束，重复点击
  退避为编号名 + `sample-<id>` slug 再建新样例，全程复用 CreateProject/CreateIssue 的
  发号、状态校验与审计链。
  `GET /api/v1/metrics/summary` 落地 SPEC §6 可采五项指标（window=7d|30d|90d、project_id
  可选过滤）：lead time（issue.created→approve.decided_at，count/avg/p50）、一次通过率与
  返工率（已交付 run 是否含 reject 决策，互补占比 + 打回总数；不用裸 attempt>1，避免把
  failed 重试误计成评审返工）、评审等待（review_requested_at→approve，只取可复原的末段）、
  每项目成本（MISON-23 终态核验权威值，与看板小计同口径；未知价只计数不按 0 入账）。
  全部走 workspace 强制过滤 + MISON-29 私有项目可见性谓词——指标不是 RBAC 后门，非成员
  经指标看不到私有项目的样本、时长与金额；按私有项目直接过滤返回空结果而非 404，不泄露
  存在性。取数 SQL 新增 `db/queries/metrics.sql`（无 migration，全部只读聚合）。
- **run 回放时间线 + 中文全文搜索最简**（MISON-27，M5-J，SPEC-P1-01 §4 Must#11 收尾 + §4 Should）：
  回放端点 `GET /api/v1/runs/{id}/replay` 把 daemon/server 两条 seq 流按流内序归并成单一时间线
  （同 seq 重放靠 `(run_id,seq,src)` 分区天然去重、迟到的旧 seq 回到流内位置而非插尾），并入事件
  脊柱、评审决策与 issue_context 的问答/返工条目打关键标记（steer/claim/迁移/打回/租约丢失/
  围栏拒写/证据核验/评审决策/inquire-答复）；逐段 usage 与累计成本、逐 attempt 汇总对比，
  `failure` 给出上一轮失败 reason_code 与可跳转锚点。transcript 端点契约不变（增量补 `src` 字段）。
  修复多 attempt 转录流塌陷：`claim.accepted` 新增 `daemon_seq_seed`，新认领方从服务端已入库的
  最大 daemon seq 之后续号——此前打回返工后第二轮事件从 1 重发，会与第一轮撞主键被去重逻辑
  静默吞掉（旧 daemon 忽略新字段则行为同从前）。被围栏拒绝的占用态数据面写入补记脊柱痕迹
  （`run.fenced_reject`），回放可见而此前无痕。
  搜索取 `pg_trgm`（二选一取舍：`to_tsvector('simple')` 把连续 CJK 当单一 lexeme，中文子串
  完全不命中；trigram 随 PG 自带、对中英文子串都成立；代价是索引偏大与短模式退化，注释写明），
  迁移 `0011_replay_search`（up/down 成对、全 DDL 幂等可重入）给 `issue`（标题+正文+验收）与
  `comment` 加 STORED 生成列 `search_text` + GIN trigram 索引，并为回放补
  `(workspace_id, run_id, seq)` 部分索引；`GET /issues?q=`、`GET /issues/{id}/comments?q=`
  命中按相关度排序、以 (number/created_at, id) 收尾保分页稳定，LIKE 元字符服务端转义、
  超长词按 rune 截断；私有项目可见性收紧与 q 叠加（搜索不是 RBAC 后门）。
  Web：`runs/[id]` 改造成回放视图（attempt 切换对比、标记着色、累计成本、失败点跳转），
  需求列表与 issue 详情评论加搜索框。
- **交付看板三视图分组与阻塞归因**（MISON-26，M5-I，SPEC-P1-01 §4-11）：`GET /api/v1/dashboard/progress`
  在既有三桶之上补 `buckets` 扩展段——`active` / `awaiting_review` / `blocked` 各带 `total`、
  `cost_microusd`、`unknown_cost_runs` 与 `by_agent` / `by_member` 两个维度分组，
  `sum(by_agent[].runs) == sum(by_member[].runs) == total`（未归因是显式类目，id 空串）。
  按成员口径为"谁该动"：真人指派人优先（待评审列即评审人），退到真创建人，
  两侧都指不到真实用户才落未归因；与 `GET /usage?group=owner` 的"谁花的钱"（发起人优先）
  是两套有意区分的口径。
  阻塞归因（`by_reason`）：`blocked` 桶逐行给出 `evidence_unverified` /
  `inquire_awaiting_human` / `human_override_pending` / `unknown` 四类，`codes` 明细回指
  行内原始 `last_error_code`；`active` 桶只归因等待行（`deferred` 带 `defer_reason` 明细、
  `orphaned` 固定 `lease_reclaimed`），正常在跑与待评审行不归因。推不出原因的行一律进
  `unknown`，绝不并进已知类目。每条待处理行带 `action_owner`：内容类指到 issue 真人，
  容量类（无槽/能力不符、租约过期回收）归 workspace 管理员。
  成本小计吃 MISON-23 的终态核验值：仅 `run_cost_check.final = true` 的核验可覆盖上报值，
  运行中的预览核验不改标记也不改金额；`unknown_cost` 行只进 `unknown_cost_runs` 计数、
  不折进金额。行级同步新增 `block_reason`、`action_owner`、`verified_cost_microusd`、
  `cost_check_status` 四个可选字段。
  行为补一条：`blocked` 迁移边现在把 reason 写进行内 `last_error_code`（此前只有
  `failed` 边写），inquire 协作阻塞因此能在 run 行自证原因，与 `trigger_outcome`、
  `issue_context` 用同一个 reason；`COALESCE` 语义保证空 reason 的后续迁移不擦掉既有码。
  迁移 `0010_dashboard_indexes`（up/down 成对）：只加一个与查询谓词逐字一致的部分索引
  `idx_run_dashboard_states`，让三视图读走有序扫描 + LIMIT 早停，不改任何表语义与取值。
  可见性与兼容：分组与归因全部沿用 MISON-29 的私有项目谓词（非成员连分组计数都看不到
  私有行），一律 workspace 强制过滤；既有 `active` / `awaiting_review` / `blocked` /
  `total_runs` 字段名、取值与桶归属一字未动，旧客户端只读旧字段即可（golden 测试逐字节
  钉住）。Web 看板新增维度切换（列表 / 按数字员工 / 按成员）与阻塞原因分布摘要。
- **软性预算告警与按人成本归因**（MISON-18，M5-C，SPEC-P1-03 §1 budget/usage、SPEC-P1-01 §6）：
  预算是治理信号不是门禁——超限只写台账与通知，run 照常排队、上报、走状态机，
  全链路没有任何读路径把预算当拦截条件。
  迁移 `0007_budget`（up/down 成对）：`budget`（workspace/project 级 × monthly/total 期，
  `limit_microusd` + `warn_pct` 默认 80，作用域与唯一性用部分唯一索引收口）与
  `budget_alert` 台账（`(budget_id, period_start, level)` 唯一 = 同一期同一阈值恰好告警一次，
  用量重放与继续增长都不二次打扰；删预算随 FK 级联清台账）；`run(workspace_id, created_at)`
  索引支撑按期消耗聚合。
  API：`GET /api/v1/budget` 回显每条预算当期消耗、未知价标记与状态（normal|warn|over，
  已发告警不回收）；`PUT` 为 upsert（同作用域不重复建行）；写侧仅 workspace owner/admin
  的真人（Gate 新增 `budget.manage`，agent token 403），全部入事件脊柱
  （`budget.update`/`budget.delete`）。读取面沿用 MISON-29 谓词：私有项目的预算行
  对非成员不可见。
  告警触发点在 daemon 用量上报事务内：每次 `run_usage` 累加后评估启用预算
  （空间级吃全量、项目级只吃本项目 issue 的消耗），越过 warn(默认 80%)/over(100%)
  阈值给 workspace owner/admin 发站内通知（复用 MISON-17 投递规矩：kind 静音只挡通知
  不挡台账；新 kind `budget_warn`/`budget_over` 可单独静音），ref 快照带金额与定性文案。
  成本口径钉死：未知价用量保持 `unknown_cost` 标记，不折算、不进 spent。
  归因补第三维：`GET /api/v1/usage?group=owner` 按人聚合——issue 创建人优先（agent 建单
  时该列存 agent id，join 不上真人表则退化到真人指派人），再无归"未归因"桶；
  与其余维度同样按项目可见性收窄。
  可观测：新增 `superade_budget_alerts_total{level}` 计数（台账首次占位成功才入账）。
  Web 端：成本页顶部预算面板——每条预算一个进度条（当期已用/上限 + 百分比）、
  正常/预警/超限三态标记、停用与未知价注记；归因维度加"按人"；收件箱补两类预算
  通知的标签与静音开关。

- **模型供应商与价目 CRUD（BYO）+ run 成本核验对账**（MISON-23，P1a Must#4）：接线 0001 建好但
  零引用的 `model_provider` / `model_price`。`GET|POST|PUT|DELETE /api/v1/model-providers`
  与 `GET|POST /api/v1/model-prices`（另有 `GET /model-prices/{id}`、
  `GET /model-prices/effective?model&at`）：写面仅 workspace owner/admin 的用户身份
  （新 verb `model_config.manage`，agent token 一律 403），读面成员可用，跨空间按不存在处理。
  `base_url` 走 https-only + 域名 allowlist（内置 DeepSeek/Qwen 等主流 BYO 端点，部署方可用
  `SUPERADE_MODEL_PROVIDER_HOSTS` 逗号分隔覆盖），IP 字面量的 loopback/私有/链路本地段
  （含 169.254.169.254 元数据地址）在任何配置下直接拒绝，拒绝都带 `reason_code`。
  API key 只写入 `secret`（`scope='model'`，信封加密，轮换原地覆盖同一行），任何读接口、
  审计事件与服务端日志出口都不出现明文（负向测试 grep 响应/事件链/日志三处）。
  改价语义：只增不改不删——`POST /model-prices` 服务端分配 `version = max+1`，价目无
  PUT/DELETE 出口（405），取价按 run 完成时刻生效（`effective_from` 边界跨界断言）。
  核验内核 `run_cost_check`（migration `0009_model_cost`，up/down 成对）：
  `run.usage` 落库同事务写预览核验、`TransitionRun` 落到完成态时补终态核验（单点覆盖
  done/failed/override/取消 ack 全部路径），管理员可经 `POST /api/v1/runs/{id}/cost-check`
  重核，成员经 `GET /api/v1/runs/{id}/cost-check` 观察。重算口径
  `Σ floor(tok × price / 1_000_000)`（价目单位 = 微美元/每 1M token，含 `price_cache_read`）：
  一致 → `cost_verified`；不符 → `cost_mismatch` + 偏差量；缺价/有缓存用量但无缓存单价 →
  `unknown_cost` 并显式钉住 `run_usage.unknown_cost`（不按 0 计入）。终态核验锁定
  `final + 用量指纹`，改价后历史 run 的核验结果与取价锚点不变；返工产生新用量后再完成才重锚。
  `run_usage` 补 `cache_read_tok`/`provider_id` 两列（此前 cache_read 上报了却从未落库）；
  `run.usage` 协议新增可选 `cost_microusd`/`provider_id` 字段供 daemon 上报折算值对账，
  旧 daemon 不上报时服务端重算值即权威成本。聚合展示由 MISON-18 消费本表列组。
- **通知与收件箱**（MISON-17，SPEC-P1-01 §4-11 Should、ADR-017 简报透明化）：
  事件驱动站内通知接线 0001 建好但零引用的 `notification`/`user_notify_pref` 表——
  run 进待评审（`review`）、评审打回（`rejected`）、运行阻塞（`blocked`，含证据门拒绝与
  inquire 协作路径）、合并完成（`merged`）四类事件与业务写同事务投递，失败随迁移一起
  回滚，不存在"状态变了却没人被通知"的静默中间态。受众=issue 发起人+项目人成员
  （agent 成员不收、真人 actor 不给自己发、发起人兼成员只收一份）；投递前按
  `user_notify_pref(channel=inapp, kind)` 判静音，`'*'` 通配整渠道，静音只影响后续投递。
  收件箱 API：`GET /api/v1/notifications?unread=`（含 `unread_count`）、
  `GET /notifications/summary`（角标轻量轮询）、`POST /notifications/{id}/read`、
  `POST /notifications/read-all`（均幂等）、`GET|PUT /notifications/prefs`（未接通渠道
  与未知 kind 显式 400）。行查询按 `(workspace_id, user_id)` 双限定：跨人/跨空间一律
  404/空箱，不泄露他人是否收到过；agent token 全部 403（Gate `inbox.read|write` 只放
  user，服务层再兜一道）。通知携带投递时冻结的 ref 快照（issue id/number/标题、run id、
  原因截断 200 字符），Web 端列表与跳转不回查业务表。
  Web 端：侧栏「通知」项带未读角标（30s 轮询 + 路由切换刷新），`/notifications`
  收件箱页支持只看未读/单条已读/全部已读/跳转对应需求与运行回放，并给出按类型与
  通配的静音开关。
- 迁移 `0012_notification_inbox`（up/down 成对）：`notification` 补 `ref JSONB` 与
  `(workspace_id, user_id, read, created_at DESC)` 收件箱索引；`user_notify_pref` 补
  `kind` 列并把主键收紧为 `(workspace_id, user_id, channel, kind)`（历史行回填 `'*'`
  保持整渠道开关语义）。编号避开 MISON-5 分工表预留的 0007/0009/0010/0011，存量无数据迁移。
- **issue_context 结构化状态与 run 注入摘要**（MISON-22，P1a Must#13 回填）：
  `GET|PATCH /api/v1/issues/{id}/context` 首次接线 0001 建好但零引用的 `issue_context` 表。
  `state` 是版本化 schema（`v=1`）加字段 allowlist——已确认决策 / 验收标准判定 / 被打回原因与要求 /
  已产出（PR 与 head_sha）/ 被否决方案 / 待确认项（带 `answer_source` 记答复是续跑给的、
  评论收录的还是人自己写的），未知字段与整段自由文本一律 400。每个可写文本字段都封顶
  （含 `at`/`asked_at`/`answered_at`），用户输入造成的超限一律 400，不落 500。
  `override`/`merge`/`review`/`evidence` 这些来源标签只有服务端流程写得进，成员 PATCH 用自己的话
  记决策时必须是 `manual`（存量的原样回写不受限）。
  PATCH 必带 `expected_revision`（乐观并发，冲突 `409 revision_conflict` 并回当前 revision）
  与 `reason`；`revision` 单调递增，等价重放不涨版本、不留痕（空节与未传按同一份内容归一）。
  写入方只有 user 与服务端流程：评审打回、证据核验失败（`missing_evidence`/`evidence_unverified`）、
  inquire 抛出与答复（答复只认 user actor 的那次续跑，agent 自推 `blocked -> queued` 不算人答过；
  同时挂着多条待确认项时不猜答复对象）、
  人工 override、PR 登记与合入，全部与事件脊柱同事务（新增审计 verb
  `issue_context.update`，payload 含整份 state，历史可由链重放）。
  注入侧：`run.prepare`/`run.start` 组装 harness prompt 时带上上下文摘要，
  打回返工的新 attempt 与 inquire 续跑因此继承上一轮原因、要求与 head_sha；
  摘要上限 3000 字符，超限显式打 `context_truncated` 标记并随 `run.start` 回传 daemon
  记日志，绝不静默截断。私有项目可见性沿用 MISON-14 的 `guardIssue`，非成员按不存在处理。
- 迁移 `0008_issue_context`（up/down 成对）：给 `issue_context` 补 `updated_by_type`/`updated_by`，
  钉住 `revision >= 1`、`state` 必须是 JSON 对象、`workspace_id` 外键，并加 `(workspace_id, issue_id)`
  索引。编号按 MISON-5 分工表预留（0007 归 MISON-18 预算），存量无数据迁移。

- **私有项目 RBAC 完整**（MISON-14）：`GET|POST|DELETE /projects/{id}/members`
  （成员增删列，仅 workspace owner/admin 可写；建项目者自动入表为 owner 成员）、
  `GET|POST|DELETE /projects/{id}/repos`（仓库绑定/解绑，幂等）。
  `visibility=private` 收紧：非 project_member 对项目及其 issue/run/评论一律按
  不存在处理（同形 404，不泄露存在性）；workspace owner/admin 为治理例外。
  run 涉及仓库与 `project_repo`/`agent_reach_policy` 交汇：项目声明绑定后，
  登记 PR 与 run.prepare 要求仓库命中绑定且执行 agent 有 reach 授权，否则 403。
  成员/仓库每次实际写入同事务进审计链（`project_member.*`、`project_repo.*`），
  幂等重放不重复留痕。
- **私有项目 RBAC 收尾**（MISON-29）：Web 新增项目详情页（`/projects/{id}`），
  workspace owner/admin 可在页面内管理成员（增删、改角色）与绑定仓库，
  非成员读私有项目按不存在展示；看板与成本聚合（`GET /dashboard/progress`、
  `GET /usage?group=issue|agent|project`）按调用者成员关系收窄，私有项目的
  run 计数、issue 标题与项目名不再经聚合泄露给非成员（owner/admin 治理例外、
  未挂项目数据不受影响）。PR 直读口径钉死：`GET /prs/{id}`、
  `GET /prs/{id}/diff`、`GET /runs/{id}/prs` 沿 run→issue→project 链对非成员
  统一同形 404，执行 agent 本人豁免。新增 `PATCH /projects/{id}/members/
  {memberType}/{memberId}` 角色变更别名（仅改已有成员，复用 upsert+审计单点）。
- 可观测地基（`internal/observability`，SPEC-P1-01 §4 / ADR-015，M5-E）：
  Prometheus `/metrics`（匿名可拉、不走 JWT，自托管暴露边界见文档）——HTTP 请求
  计数/时延直方图（按 ServeMux 路由模板+方法+状态，未命中折叠 `not_found`）、
  run 状态迁移计数（仅在真实落库处入账）、trigger_outcome 计数、入站回调
  accept/reject/duplicate/dropped/limited 计数、租约回收计数、审计链单条 append
  耗时直方图（`audit.Appender.OnAppend` 挂点）。结构化日志：
  `SUPERADE_LOG_FORMAT=json` 可选（非法值显式告警退回 text），`X-Request-ID`
  入站无则生成/合法则复用、响应回带、出站（VCS 调用）透传，错误日志经 slog 带
  source（file:line）；标准库 `log.Printf` 桥接进同一出口。日志脱敏在 handler
  层收口（敏感键整值替换 + 消息清扫 Bearer/key=value/DSN 密码段/裸 JWT），
  password/token/refresh 泄漏由负向测试钉死。`docs/observability.md`：指标目录、
  建议告警阈值（review 积压、blocked 率、回调拒绝率等）与值班 runbook。
- CLI 最小集补齐（`cmd/cli`，SPEC-P1-03 §10）：`superade issue create|list|show`、
  `run list|show|log`（转录回放）、`review list|approve|reject --reason`、`daemon start`
  （封装 daemon 客户端，参数与 `cmd/daemon` 对齐）、`doctor`（server 可达 / 凭据有效 /
  runtime 在线三查）。统一机器可读契约：`--output json`（默认）成功 `{"ok","data"}`、
  失败 `{"error":{"code","message","recover"}}` 且非 0 退出（1 运行时、2 用法）；多行文本
  走文件参数；token 只从登录态文件或环境变量读取，不上命令行；只走公开 `/api/v1`，
  评审 user-only 等服务端强制约束如实透出 403。`scripts/first-run.sh` 增加对应冒烟。

- **Web 最小闭环 UI**（`web/`，Next.js + TypeScript + React）：登录/首启引导、项目、
  需求（结构化验收 + DoR 模板 + ci_mode）、派 run 与发布前路由预览（谁会跑/reason_code/
  冲突预告）、评论与 trigger_outcome 回显、PR diff、人审（批准并合并/打回返工）、
  三视图看板与成本归因（issue|agent|project）、数字员工与 runtime 状态。
- 服务端配套 API：`POST /issues/{id}/comments/trigger-preview`、`GET /mention-candidates`、
  `GET /dashboard/progress`、`GET /usage`、`GET /prs/{id}/diff`、
  `POST /repos/{id}/verify`（HMAC 密钥落库 + 托管侧自动配 hook）、
  `GET|POST /agents`、`GET /runtimes`。
- 入站回调三要件 + 端点白名单默认拒绝：`/integrations/{provider}/events` 与
  `/repos/{id}/webhook` 强制 HMAC 验签（±300s 时间窗、event_id 去重）、事件类型
  allowlist、外部身份映射（未绑定进 pending_claim，绑定前不起 run）；其余入站路径
  一律 403。拒绝与接受均写事件脊柱。
- daemon OS 级最小隔离（`internal/daemon/isolation`）：每 run 0700 独立工作目录
  （workspace 分区、symlink 逸出拒绝）、环境变量白名单洗除、进程内 CONNECT 出网
  allowlist 代理（默认拒绝）、root 下按 uid 降权（非 root 如实跳过并上报生效机制）。

### Security

- **关键路径证据与分级的受信源收口（MISON-45，M3.1-G）**：修掉 ADR-019 验收门的一条
  整段绕过链（MISON-39 复核时自查发现）。此前 `POST /runs/{id}/pr` 在 issue 无项目或项目
  零 repo 绑定时，会按 agent 自带 URL 自动建一条 `repo` 行——host 不受白名单约束、不带
  `auth_secret_id`、从未 `verify` 过，而 CI 证据回读（`verified_by=ci`）与分级清单
  （`gate_class`）都无条件把该行指向的 host 当可信源。实现 agent 拿自己的 token 即可在
  自有主机按 GitLab API 形状自报「MR tip + pipeline=success + 只碰非关键文件的变更清单」，
  凑出「CI 绿 + standard + 自合并」的完整假记录，不经 Verifier、不留降级痕、不建返工单，
  真实仓库从头到尾没被碰过。与 MISON-35 入站验签、ADR-014「不信任内部网络」同一条原则：
  **受信任的是管理员的配置动作，不是记录存在本身**。
  - 新列 `repo.evidence_trusted`（迁移 0020，expand-only，列默认 TRUE——既有数据与管理员
    预置行行为不变）；`CreateRepo` 查询把该标记改为**必传**（不给 sqlc 留 fail-open 缺省，
    将来新增调用点漏传不会建出受信行），`resolvePRRepo` 自建的行由服务层显式传 FALSE。
  - 未受信 repo 三处 fail closed：证据回读拒给 `verified_by=ci`（`repo_untrusted`，run 落
    blocked 留痕）；分级不再向该 host 取变更清单、直接 `unknown`（critical 口径）；agent
    自合并在合并门复核受信标记（409 `repo_untrusted`，旁路写 standard 也拦）。人终审
    （直接合并 / human_override）不受影响——人是最高判定。
  - 转正路径三件缺一不可：`POST /repos/{id}/verify` token 校验通过、该行**已绑定托管凭据**
    （`auth_secret_id` 非空；代码里没有任何写它的入口，只能由部署/管理员配置，所以 agent
    自建行必须管理员先配凭据——否则对匿名可达的假 host 一次 Ping 成功就等于签发了证据源）、
    调用者过 `gate.trust_config`（workspace owner/admin 的真人）。agent 或普通成员调 verify
    只配置 webhook、不授信任，响应里 `evidence_trusted=false` 并留 `trust_note` 说明缺哪一半。
    管理员转正后同 head 幂等重放即重算分级（复用 MISON-39 的 unknown 重放重算），无须重推提交。
    未授信时响应给出 `trust_blocker`（`token_unverified` / `actor_not_admin_user` /
    `no_credentials`）与对应 `trust_note`，按缺的那一半如实说明，不提示调用者做不到的动作；
    转正动作与 blocker 一并写进 `repo.verify` 审计载荷。
    verify 动词的 agent 可达收口另见 MISON-48，本条不依赖它成立。
  - 部署口径与**已知残留**：默认 TRUE 是兼容选择，代价是漏洞窗口期（MISON-39 至本单）由
    agent 自建的存量行升级后仍受信，本轮无法追溯区分来源。收紧办法见
    `docs/architecture.md`（按 workspace 分批把 `evidence_trusted` 落 false、优先复查
    `auth_secret_id IS NULL` 的行，再逐库 verify）；是否把「无凭据即不受信」写进迁移本身，
    作为决策项单独登记。
  - host 白名单与「零绑定项目禁派关键路径活」（issue 里的补充口径 2/3）不在本次：白名单要落
    在 agent 不可写的配置面上才有意义，随 MISON-48 的治理写面收口一起做；本轮的受信标记已
    独立堵死假记录链，不依赖那两条。
- **run 归属与租约 fencing 在服务层收口：REST 侧不再能接管他人 run**（MISON-47，M3.1-I；评审返修补齐 `POST /runs/{id}/pr` 登记门与 runtime 判定同源）：
  此前 HTTP 侧的 `POST /api/v1/runs/{id}/claim`、`/lease/renew`、`/transitions`、`/cancel`、`/pr`
  只有项目可见性门（`guardRun`），同 workspace 的任何 agent 都能认领、续租、推进或取消
  别人名下的 run——包括用他人 run 的合法 epoch 把租约无限续住（过期回收永不触发），以及
  为他人 run 提交伪造证据（验收门的输入可被第三方改写）。现在：
  - agent 主体在认领/续租/状态迁移/取消/打断/PR 登记上统一过 `requireAgentOwnsRun`（与 WS
    数据面同一判定，`internal/service/claim.go` `lease.go` `run.go` `runcontrol.go`
    `pr.go`），越权一律 403 `not_your_run`；拒绝无痕（不改 run、不改租约、不下发控制帧、
    不落 pr_ref/issue_context、不写审计）。
    MISON-41 评审 N8 登记的"queued/deferred/blocked 跨 agent 取消仍放行"一并收口，
    取代该单"非占用态可见即可取消"的旧口径；人类 actor 的控制面语义不变。
  - 租约围栏按持有者身份核（`internal/service/lease.go` 的 `fence`）：epoch 之外新增
    runtime 回执一致性——占用态写入声称的 runtime 与租约持有者不符即 `fenced`，
    epoch 单独泄漏不再等于取得写入权；`RenewLease` 不再接受调用方自带的新 runtime 改绑，
    缺省按租约当前持有者回执 CAS，并补上此前缺失的 `guardRun`。runtime 判定的比对口径统一
    （MISON-48 核准确措辞）：有租约行时以租约行持有者为准，缺租约行退回 run 行——daemon
    数据面各回传路径（事件、控制帧下发等）传的本就是 run 行值，不是独立的第三个来源；
    user/system 运维改绑会把租约行一并刷新，两行不再漂移。
  - run 列表/详情视图对非归属 agent 不再外发 `lease_epoch` / `lease_expires_at`
    （`internal/handler/views.go`），堵掉泄漏源头；归属 agent 与人类 actor 照旧可见。
  - agent 的状态迁移不能把 run 重绑到别的 runtime（403 `runtime_mismatch`），
    WS 数据面回传的行内值不受影响。
  - 回归：`internal/service/mison47_pg_test.go` + `internal/handler/mison47_runownership_pg_test.go`
    覆盖 claim/renew/transitions/cancel 四条入口的 403 与"库内无痕"，含"第三方 agent
    为他人 run 造证据"负向用例与视图不外泄 epoch；MISON-41 的占用态归属用例与
    WS/daemon 全链路用例行为不变。
- **第二路评审者的输入隔离**（MISON-46，M3.1-H；ADR-019 的信任根从「谁是 Verifier」补到
  「Verifier 读什么」，SPEC-P1-03 §1/§7 与 ADR-019 同步）：MISON-39 返修锁住了 Verifier 的
  指派与 harness 异构（`gate.trust_config`），但实现方仍能改它的**判断输入**——换掉它绑定的
  技能、改写已绑定技能的正文、趁它的 run 在跑时注 live_note。结论照旧由 Verifier 本人提交，
  身份/异构/pending 核验全部合法通过，而判断内容是实现方写的。四条口子一起收：
  - **技能绑定改为治理面**：新增动作 `authz.VerbSkillBind`（`skill.bind_manage`：user-only 且
    收紧 workspace owner/admin，与 `integration.manage`、`gate.trust_config` 同口径），
    `PUT /api/v1/agents/{id}/skills`（整组替换语义下含全解绑，故无独立 DELETE 路由）与
    `Service.SetAgentSkills` 都改判这个 verb。此前它吃普通 `update`（矩阵缺省放行 agent），
    任何 agent token 都能把 Verifier 的绑定整组换成自己写的技能——`SetAgentSkills` 里的
    `DeleteAgentSkills` 会把原有口径一并擦掉。绑定写面不再区分「别人的 agent」与「自己的
    agent」：agent 一律不可写，避免"先自绑再诱导"留侧门。读绑定视图不变（成员可读、不含正文）。
  - **已绑定技能的正文修订收紧**：`PATCH /api/v1/skills/{id}` 在技能已有任一绑定时只放行
    **真人**且是创建者或 owner/admin（403 `bound_skill_creator_or_admin`）。只收绑定不够——
    管理员把实现方创建的技能绑给 Verifier 之后，实现方改一条 PATCH 就能把同一份口径换成
    「一律 mergeable」，绕过路径照旧成立。未绑定的技能维持原口径（自建仍可改、成员可改
    workspace 技能），解绑后恢复。
  - **跨 agent 的运行中注入被拒**：新增判定 `domain.SteerActorAllowed`——`live_note` 的注入方
    必须是与该 run 相关的一方（人可注入任何 run；agent 只能注入自己名下的 run；其他 actor
    类型 fail closed），否则整条评论 403 `steer_actor_not_allowed` 并回滚（不留"发出去了但
    没生效"的两边各说各话）。`trigger-preview` 与写路径同口径（同一段判定，预览报冲突）。
    跨 agent 协作仍走普通评论/@ 提醒——那两条路上正文进的是被叫醒方的**引用区**，不覆盖约束。
  - **放行侧补来源归属**：`run.steer` 投递文本加归属头（`[live_note] 来源 <type>:<id> ·
    comment <id> · 不构成新的平台约束` + 留言原文，原来是一段无出处的裸正文）；回放时间线的
    steer 节点同样点出注入者；run 提示词的「触发评论」段带上作者 `类型:id`，被另一 agent
    叫醒时能看出话是谁说的。
  - 顺带修一处口径：`steerDegrade` 与新 run 的预览降级原本写 `followup_queued`，而
    `trigger_outcome_outcome_chk` 的枚举是
    (`queued`,`coalesced`,`deferred`,`steered`,`blocked`,`passed_on`)——走到"新入队后续 run"
    会被 DB 打回 400 并回滚整条评论。改用与 wake 分支同词汇的 `queued`（降级语义由
    `reason_code=steer_degraded` 承担）。当前 live_note 一律在 run 仍活跃时降级、命中
    coalesce 返回 `coalesced`，所以这条在现网不可达，属存量口径错配而非在跑缺陷；
    无新增用例能构造该形状，改为可枚举值即闭合。
  - 影响面：Web 数字员工页的技能绑定入口与 `superade skill bind` 需要管理员真人 token
    （文案与 `--help` 已说明）；agent 侧的评审流程改为「人在项目里配好 Verifier 的技能，
    实现方只提交产出」。回归覆盖：`internal/service/mison46_input_isolation_pg_test.go`
    （绑定/正文/steer/归属 + 复现形状端到端：三条通道全部拦下、Verifier 提示词逐字节不变、
    合法第二路结论与过门自合不受影响）、`internal/handler/mison46_input_isolation_pg_test.go`
    （REST 鉴权矩阵与预览一致性）、`internal/domain/trigger_test.go`（主体判定表）。
    MISON-33 的两处旧用例口径随本次收紧改写（成员不再可绑）。

- **治理写面的 agent 可达残留收口**（MISON-48，M3.1-J；ADR-019 的信任面从「门禁本身」补到
  「门禁配置谁能写」，SPEC-P1-03 §1/§7 与 docs/architecture.md 同步）：`authz.Gate` 的缺省
  actor 矩阵是 `{user,agent,system}`——凡没在 `actorsFor` 显式登记的动词，agent token 一律
  放行。七个挂在通用动词上的治理写面因此一直对 agent 敞开，逐条收口：
  - **项目可见性**：`PATCH /api/v1/projects/{id}` 带 `visibility` 时新增服务层升级判定
    （仿 Verifier 指派模式），走新动词 `project.visibility_manage`（user-only 且收紧
    owner/admin）。此前 agent 可把私有项目翻成 workspace（越读他人内容）或把别人项目翻成
    private（拒人于外，含 Verifier 待复核的产出可见性）。普通改名/改描述仍走 `update`，
    agent 行为不变。
  - **repo verify**：`POST /api/v1/repos/{id}/verify` 从 `update` 移到
    `integration.manage`（user-only + owner/admin，与 `gate.trust_config` 同口径）。此前
    agent 可对自己无凭据的 repo 行触发 verify——该路径铸 HMAC secret、写 `repo_webhook`
    行并拿真仓库凭据外呼，等于用平台身份探针外部仓库、伪造 webhook 信任锚。
  - **跨项目挪单**：`PATCH /api/v1/issues/{id}` 改 `project_id` 需要 `gate.trust_config`
    级授权（user-only + owner/admin）。Verifier 按 issue 当前所属项目解析
    （`projectVerifierFor`），实现方把单挪进「项目无 Verifier」或「自配 Verifier」的项目，
    等于在线换掉自己的第二路评审者。同项目改正文/状态不受影响。
  - **issue.source**：`POST /api/v1/issues` 请求体不再收 `source`（严格解码下带该字段直接
    400），来源一律由服务端按入口落（REST 建单 = manual，IM/webhook/autopilot 由各自
    服务流内部传参）。此前 agent 建单可自填 `source=webhook` 伪造「外部系统触发」留痕。
  - **workspace 写侧**：`PATCH /api/v1/workspaces/{id}`（display_name/settings）从
    `update` 移到新动词 `workspace.config_manage`（user-only；roles 放开到 member，
    actor 矩阵收紧到仅 user）。display_name 改写是 agent 伪装人类界面的社工手段。
  - **run 控制面**：`POST /api/v1/runs` 从 `create` 移到新动词 `run.dispatch`
    （user-only）。探针实证 agent-1 可无评论直接替 agent-2 建 queued run，绕开
    MISON-45/46 的 steer 归属门（那条门管的是「评论触发」，这条路连评论都不需要）；
    service 层 `EnqueueRun` 同步改判，评论触发路径不受影响（那是另一套 gate）。
    `SteerActorAllowed` 的 inquire/pass_on 侧也补齐：block 他人 run 复用同一归属判定
    （403 `block_actor_not_allowed`），pass_on 对非 user actor 不再取消非自家 run；
    trigger-preview 同步这两条口径。
  - **待确认项归属**：`issue_context` 的 ContextQuestion 新增 `asked_by_type`/`asked_by_id`
    （状态 JSON 内扩展，无 DDL），写入方为记录问题的 actor；注入渲染行改为
    `[open] <type>:<id> · <text>`，旧行无归属字段时显示「来源未知」。runner 此前无法区分
    「人提的问题」与「另一个 agent 提的问题」，待确认项可被实现方自问自答式引导。
  - 登记（不单开）：`review_decision.reviewer_type` 受信标记若要防 agent 冒名需要 DDL，
    留待后续；`CriticalPathCatalog` 按路径子串匹配、`migrate.go`/`crypto` 不在清单内属
    已知边界；本单顺带把 MISON-47 条目「runtime 判定全链路同源（比对一律以租约行持有者
    为准）」的措辞核准确——daemon 回传路径读的是 run 行值，比对口径为「有租约行比租约行、
    无租约行退回 run 行」，行为不变。
  - 回归：`internal/service/mison48_pg_test.go`（可见性/挪单/派单/inquire/pass_on/归属
    渲染 + 库内无痕）与 `internal/handler/mison48_governance_pg_test.go`（路由 403 与
    真人路径不变）逐条钉负向用例；`mison45_trust_pg_test.go` 的 verify 断言随 verb 迁移
    改写（agent/member 403 且无外呼、无 `repo_webhook` 行，owner 照常）；
    `TestCatalogCoversTrustRoots` 登记三个新动词，`acceptance.go` 清单补
    `service/issue.go`、`handler/domain.go`、`handler/issue.go` 三个信任根文件。

- **pgx v5 5.7.6 → 5.13.0**（MISON-42 / dependabot #6）：本次升级覆盖对 5.7.6 生效的 5 条公告。
  - GHSA-xgrm-4fwx-7qm8 / CVE-2026-33815（critical，CVSS 9.8，`< 5.9.0`）：内存安全缺陷。
  - GHSA-9jj7-4m8r-rfcm / CVE-2026-33816（critical，CVSS 9.8，`< 5.9.0`）：内存安全缺陷。
  - GHSA-j88v-2chj-qfwx / CVE-2026-41889（low/medium，`< 5.9.2`）：dollar-quoted 字面量导致的
    占位符混淆 SQL 注入（需非默认 simple 协议 + 攻击可控的占位符值）。
  - GHSA-j38q-h3ph-jjpq（high，`>= 5.0.0, < 5.12.0`）：simple 协议 batch 里队列查询以 `--`
    注释结尾时的 SQL 注入。
  - GHSA-w9rp-vfrh-q8vv（low，`<= 5.12.0`）：畸形 DataRow（值少于 RowDescription 声明）让
    `Rows.Values` 越界 panic。
  - 说明：GHSA-95fj-3fxw-g62g（`require_auth` / `channel_binding` 绕过，high）区间是
    `>= 5.9.0, < 5.12.0`，5.7.6 从未受影响，只是升级跨过的版本区间里顺带包含这个修复。
  - 后续：这次升级停在 5.13.0，其时 GHSA-w722-7wvf-5whx 等 4 条公告仍未修复（要 5.14.0 / 5.14.1
    才修），已由 MISON-53 升到 5.14.1 覆盖，见下一条。
  - 出处：GHSA-j38q-h3ph-jjpq、GHSA-95fj-3fxw-g62g、GHSA-w9rp-vfrh-q8vv 是 pgx 的仓库级公告
    （`https://github.com/jackc/pgx/security/advisories/<id>`），GitHub 全局公告库查不到，
    别按 404 判成编号不存在。
- **pgx v5 5.13.0 → 5.14.1**（MISON-53 跟进，含 5.14.0 与 5.14.1 两个上游版本）：本次升级覆盖
  5.13.0 仍处在受影响区间的 4 条公告。
  - GHSA-w722-7wvf-5whx（high，`< 5.14.0`）：`sslmode=verify-ca` 且未配根证书文件时只按系统根证书
    校验链、不校验主机名，链路上的攻击者可用任意公信 CA 签发的证书冒充数据库并取到口令。
    5.14.0 起这种配置下 `verify-ca` 也校验主机名（与 `verify-full` 一致），**行为变更**：主机名与
    服务端证书不符的连接会开始失败；要保留原 `verify-ca` 行为需显式配置服务端根证书
    （`sslrootcert` / `PGSSLROOTCERT` / `~/.postgresql/root.crt` / `TLSConfig.RootCAs`）。
    已配根证书的 `verify-ca` 行为不变。
  - GHSA-xj8m-whmx-jxhc（medium，`< 5.14.0`）：simple 协议下未加引号的标识符没有被当作单个 token——
    以 `$$` / `$tag$` 结尾（如 `column$$`）被当成 dollar-quote 起点，以 `e` 紧邻引号结尾
    （如 `name'a'` 里的类型名）被当成 `E''` 起点，sanitizer 的 dollar-quote 跟踪随之错位，后面的
    占位符被替换，攻击可控的字符串参数可闭合字面量执行任意 SQL。
  - GHSA-6h54-xp68-7vc5（medium，`< 5.14.0`）：`CopyFrom` 写字段长度时按 int32 截断且不检查范围，
    编码为 2^32+n 字节的字段以长度 n 送出，PostgreSQL 把剩余字节读成额外的行；约 4 GiB 的构造值
    配合已知列名即可向目标表注入行。5.14.0 起超过 1,073,741,822 字节（PostgreSQL 上限）的字段直接报错。
  - GHSA-m6r9-8553-h4xj（medium，`< 5.14.1`）：simple 协议下 `E''` 转义字面量跨续行被读成新的标准
    字符串，其中的 `\'` 对 sanitizer 结束了字符串、对 PostgreSQL 没有，后续 `$1` 因此被替换成参数值。
    5.14.1 起 sanitizer 按 PostgreSQL 的方式续读该字符串，并对紧跟在 `E''` 字符串与换行之后的
    字符串 / `[]byte` / `time.Time` 参数直接报错。
  - 行为变更与部署影响（含 `verify-ca` 从 5.14.0 起也校验主机名这一条）见上面 `### Changed` 的
    「`github.com/jackc/pgx/v5` 5.13.0 → 5.14.1」条目，本段只列本次升级覆盖的公告。
  - 出处：这 4 条同样是 pgx 的仓库级公告（见上一条的出处说明），区间与修复版本按
    `https://github.com/jackc/pgx/security-advisories/<id>` 实查，逐条行为取自
    `CHANGELOG.md` 的 5.14.0 / 5.14.1 段（`?ref=v5.14.1`）。
- **golang-jwt/v5 5.2.1 → 5.4.0**（MISON-42 / dependabot #8）：GHSA-mh63-6h87-95cp
  （high，CVSS 7.5，`>= 5.0.0-rc.1, < 5.2.2`，5.2.2 修复）：header 解析阶段内存放大 DoS。
  升级前 main 停在 5.2.1，即在该公告的受影响区间内。

## [0.1.0] - 2026-12-24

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
- `superade version` / `superade version -json`：构建版本、提交、构建时间与平台可机器读取。
- `make dist`：darwin/linux × amd64/arm64 四平台交叉编译产物与 `sha256` 校验和。
- 发布的 GitHub Actions 工作流（`v*` tag 触发，产出草稿 Release）。
- 贡献、安全披露、架构说明与 PR/issue 模板等公开仓库配套文档。

### Changed

- README 重写：首屏给出定位、真实命令输出与项目结构，快速开始可完整复制。
- CI 的 Go 版本改读 `go.mod`，不再在工作流里手写版本号。

[Unreleased]: https://github.com/MisonL/superade/compare/v0.1.0...HEAD
[0.1.0]: https://github.com/MisonL/superade/releases/tag/v0.1.0
