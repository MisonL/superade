# SuperADE 可观测运行手册（M5-E）

> 适用范围：`cmd/server`（API server）。daemon / CLI 复用同一日志约定，但指标只在
> server 进程导出。依据：SPEC-P1-01 §4、ADR-015（可观测与成本）、AGENTS §16。
>
> 一句话：关键路径有日志、健康状态有指标、出问题有告警和这份 runbook。

## 1. `/metrics` 端点

- 路径：`GET /metrics`（Prometheus 文本格式，OpenMetrics 兼容）。
- **不要求 JWT**：Prometheus 抓取器没有会话，指标挂在鉴权路由之外（装配点在
  `cmd/server/main.go` 的 `newRouter`，先于 `mountAPI`；即使未配置数据库的
  health-only 形态也照常导出）。
- **自托管部署边界（必须读）**：指标暴露租户无关的运行时信息（QPS、状态迁移数、
  回调判定），但它是匿名可访问的。自托管时至少满足其一：
  1. 监听地址限制：把 server 端口绑在内网/回环，`/metrics` 只允许监控网段访问；
  2. 反向代理加 basic auth / IP allowlist，仅对 `/metrics` 生效；
  3. 防火墙按源 IP 放行采集器。
  指标本身不含 PII 与凭据（标签全部是服务端枚举，见下表）；风险在“被探测到流量
  规模”，不在内容。
- 抓取配置示例：

  ```yaml
  scrape_configs:
    - job_name: superade
      static_configs:
        - targets: ["ade.internal:8080"]
  ```

## 2. 指标目录

命名前缀统一 `superade_`；全部标签是服务端有限枚举，外部输入（URL、正文、头）
绝不进标签。空计数向量在没有首个观测前不会出现在抓取文本里，属正常现象。

| 指标 | 类型 | 标签 | 打点位置 | 用途 |
| --- | --- | --- | --- | --- |
| `superade_http_requests_total` | Counter | `route`（ServeMux 路由模板，未命中折叠为 `not_found`）、`method`、`status` | `observability.Metrics.Middleware` | QPS、5xx 比例、回调拒绝率分母 |
| `superade_http_request_duration_seconds` | Histogram | `route`、`method` | 同上 | API 时延 p50/p95/p99 |
| `superade_run_transitions_total` | Counter | `from`、`to`（run 状态枚举） | `service.applyRunTransition` / `claim` / `markBlocked` / 租约回收 | 编排骨架：吞吐、打回率、review 积压代理 |
| `superade_trigger_outcomes_total` | Counter | `outcome`（wake/steer/block/notify/...） | `service.recordOutcome` | 叫醒语义是否按预期分发 |
| `superade_inbound_callbacks_total` | Counter | `provider`（feishu/gitlab/...，repo webhook 记 `repo`）、`verdict`（`accept`/`reject`/`duplicate`/`dropped`/`pending_claim`/`limited`/`error`） | `handler.replyInbound`、限流与默认拒绝路径、`service.IngestFeishuEvent`（长连接入站，MISON-35） | 回调拒绝率、重放风暴、误配告警 |
| `superade_integration_ws_connected` | Gauge | `provider`、`integration_id` | `integration/feishu.Client.serve` 连接建立/断开 | 出站长连接存活（飞书事件是否还在进来的第一信号） |
| `superade_integration_ws_reconnects_total` | Counter | `provider`、`reason`（`endpoint_fail`/`dial_fail`/`read_error`/`heartbeat_timeout`/`closed`） | `integration/feishu.Client.Run` 重连前 | 重连风暴、凭据失效告警 |
| `superade_feishu_outbound_total` | Counter | `target`（`chat`=群回推/`user`=私聊提醒）、`result`（`sent`/`error`/`suppressed`） | `service.FeishuSender.sendBatch/deferBatch`（MISON-36） | 回推成功率 = `sent/(sent+error)`；出站坏掉的第一信号 |
| `superade_feishu_outbound_queue` | Gauge | `state`（`pending`/`inflight`/`failed`） | 投递循环每轮取数 | 队列积压（pending 持续涨=误配或飞书故障）；failed 涨=出站长期坏 |
| `superade_leases_reclaimed_total` | Counter | `to`（queued/orphaned/cancelled） | `service.RecoverExpiredLeases` | daemon 掉线/卡死的最早信号 |
| `superade_audit_append_duration_seconds` | Histogram | —（单值） | `audit.Appender.OnAppend` → main 装配 | 链头行锁竞争、事件脊柱写慢 |
| `go_*` / `process_*` | 标准集 | — | client_golang collectors | goroutine 泄漏、内存、FD |

状态迁移只在**真实落库成功**处计数（`TransitionRunState` 返回行才算），非法迁移
被 409 拒绝不会污染计数。

飞书出站（MISON-36）的结算只在 `feishu_outbound` 行状态真实写成处计数：一次失败退避
给该行的本轮尝试计一次 `error`（5 次尝试全败共 5 个 `error`，最终行落 `failed`），
`sent` 只在成功发出时计；合并并条的一批行分别计一次。成功率 =
`sum(sent) / (sum(sent) + sum(error))`，按事件行口径统计。

## 3. 结构化日志

### 格式

- `SUPERADE_LOG_FORMAT=json`：一行一条 JSON（time/level/source/msg/attributes）；
  未设置或 `text` 时用 slog 文本格式。非法取值不会静默：启动时打印 warning 并退回
  `text`。
- 输出走 stderr，容器编排按 stderr 收日志即可。

### request_id 贯穿

- 入站带 `X-Request-ID` 且合法（`[A-Za-z0-9_.:-]`、≤64 字符）则复用，否则服务端
  生成（ULID 风格，`internal/ids`）。
- 每个响应都回带 `X-Request-ID`；请求上下文内的日志行（slog 路径）自动携带
  `request_id` 属性，排障时用 `request_id=<id>` 串联一次请求的全部日志。
- 出站 HTTP（GitLab/VCS 客户端）透传同一 `X-Request-ID`（`observability.ApplyRequestID`），
  跨服务日志可按同一 ID 拼接。
- 已知边界：经标准库 `log.Printf` 桥接的旧调用点没有 request_id（无 ctx），
  但仍是同一格式与同一脱敏层。新代码一律用 `observability.Logger(ctx)`。

### source

`slog` 路径（含所有 5xx 出口）自动带 `source`（file:line/function）；错误日志
必须能定位出处。桥接路径 source 只能指向桥接点——这是不做大面积
`log.Printf` 改写换取的代价，写在上面的迁移边界里。

### 脱敏策略

防线在 slog handler 层（JSON/Text、新旧出口一次生效），不是调用点自觉：

- 属性键命中敏感词（password/passwd/pwd/passphrase/token/secret/credential/
  authorization/apikey/accesskey/privatekey/refresh/cookie/signature/otp/mfa
  等，含下划线连字符变体）→ 整值替换为 `[REDACTED]`；结构化组按成员键判定，
  不连坐整组。
- 消息文本与字符串值再按模式清扫：`Bearer/Basic <凭据>`、`password=...`
  类键值对、`scheme://user:pass@` 连接串密码段、裸 JWT（`eyJ...` 三段）。
- 负向测试锁死：`internal/observability/redact_test.go` 断言
  password/token/refresh 等明文值在任何出口都不出现（不是只查占位符存在）。
- 已知边界：深层自定义结构体（非 map/slice）不反射清扫——这类值先转成受控
  map/字符串再入日志。外部输入与凭据默认不进日志的原则不变。

## 4. 建议告警阈值

PromQL 为起步值，按自己流量校准；`<ws>` 等按需加过滤。

| 名称 | 表达式（15m 窗口为例） | 起步阈值 | 含义 |
| --- | --- | --- | --- |
| review 积压（代理指标） | `increase(superade_run_transitions_total{to="review"}[6h]) - increase(superade_run_transitions_total{from="review"}[6h])` | 持续 > 20 条净增 | 人审消化不动，M2 交付卡在评审段 |
| blocked 率 | `sum(increase(superade_run_transitions_total{to="blocked"}[1h])) / sum(increase(superade_run_transitions_total[1h]))` | > 0.3 | agent 大面积等人回答/等凭据 |
| 回调拒绝率 | `sum(increase(superade_inbound_callbacks_total{verdict="reject"}[15m])) / sum(increase(superade_inbound_callbacks_total[15m]))` | > 0.2 且样本 ≥ 20 | 托管/IM 侧密钥轮换没跟上或被探测 |
| 回调重放风暴 | `sum(increase(superade_inbound_callbacks_total{verdict="duplicate"}[15m]))` | > 50 | 对方重试风暴或有人在重放 |
| 限流打满 | `sum(increase(superade_inbound_callbacks_total{verdict="limited"}[15m]))` | > 0 持续 | 容量不足或被刷，回调开始丢 |
| 飞书回推失败率 | `sum(increase(superade_feishu_outbound_total{result="error"}[30m])) / sum(increase(superade_feishu_outbound_total[30m]))` | > 0.3 且样本 ≥ 10 | 出站坏掉：token/凭据失效、开放平台故障或应用被停用 |
| 飞书出站积压 | `superade_feishu_outbound_queue{state="pending"}` | 持续 > 50 | 误配（集成非 active）或投递循环没跑；failed 同步增长则看 last_error |
| 租约回收尖峰 | `sum(increase(superade_leases_reclaimed_total[10m]))` | > 5 | daemon 掉线/卡死集中出现 |
| 审计链写慢 | `histogram_quantile(0.95, rate(superade_audit_append_duration_seconds_bucket[15m]))` | > 0.5s | 链头行锁竞争，事件脊柱成为吞吐瓶颈 |
| 5xx 比例 | `sum(rate(superade_http_requests_total{status=~"5.."}[5m])) / sum(rate(superade_http_requests_total[5m]))` | > 0.01 | 服务面异常总闸 |
| API 时延 p95 | `histogram_quantile(0.95, rate(superade_http_request_duration_seconds_bucket[5m]))` | > 2s | 慢请求（diff/verify 是大头，按路由下钻） |
| goroutine 泄漏 | `go_goroutines` | 单调上涨 24h | WS/后台 goroutine 未回收 |

## 5. 值班 runbook

**第一步永远是**：`curl -s localhost:8080/metrics | grep ^superade` 看量；
日志按 `request_id` 串联；确认版本（启动行 `superade-server <version>`）。

### 5.1 症状：run 排队不动 / daemon 说领不到活

1. `increase(superade_run_transitions_total{from="queued"}[15m])` 是否为 0
   → 没有迁移，看 5.2。
2. 有迁移但都 `to="blocked"` → 查 blocked 率告警窗口内的 issue 评论与
   `trigger_outcomes_total{outcome="block"}`，多为等人回答。
3. daemon 侧：`superade_leases_reclaimed_total` 尖峰 = runtime 掉线被回收，
   查 daemon 机与网络；`superade_inbound_callbacks_total{verdict="limited"}`
   非零 = 被限流。
4. 日志：`grep "lease_expired\|fenced" server.log`，配 request_id 下钻。

### 5.2 症状：入站回调大量 401/reject

1. 分 provider 看拒绝占比（标签 `verdict="reject"`）。
2. `signature_invalid` 多 = 密钥轮换没同步；`timestamp_stale` 多 = 时钟漂移或
   重放（检查 NTP；持续重放按攻击处理，收紧网络 allowlist）。
3. `duplicate` 突增 = 上游重试风暴，看其退避配置。
4. 默认拒绝日志（`inbound default-deny`）说明有人在打白名单外路径——原始路径
   只进日志不进指标标签，日志里 grep 得到全貌。

### 5.3 症状：审计链写慢 / 事件脊柱断号疑虑

1. `superade_audit_append_duration_seconds` p95 突增 → 链头行锁竞争，通常伴随
   高并发写；确认业务写是否异常放大（`run_transitions_total` 速率）。
2. 断链疑虑走 `internal/audit` 的 Verify（链校验），不要手工 UPDATE 事件表；
   链是按 workspace 串行的，任何写路径都持 `FOR UPDATE` 锁。

### 5.4 症状：日志爆炸 / 疑似敏感信息入日志

1. 先用 `grep -c '"level"'` 估量；临时降噪只能调采集侧过滤器，服务端没有
   level 开关（P1 范围外，别改代码降噪）。
2. 疑似泄露：`grep -iE 'bearer |password=|eyJ[A-Za-z0-9_-]{8,}'` 当前日志文件；
   脱敏层命中会显示 `[REDACTED]`。若真有明文，按安全线处理：先止损（收敛访问）、
   再定位打点代码提修复，不在日志文本里贴原文。

### 5.5 指标自身异常

- `/metrics` 拉不到：确认没被反代把路径吃掉；health-only 形态也应有输出。
- 某指标缺行：计数向量没有首个观测前不出现，属预期；打一发请求验证链路。
- 双实例部署：每进程各自导出，聚合与去重在 Prometheus 侧完成（`job`/`instance`
  标签区分）。

## 6. 接入指引（给开发者）

- 新路由：什么都不用做，中间件自动计数（按注册的路由模板打标签）。
- 新指标：加到 `internal/observability/metrics.go` 的 `Metrics` 结构 +
  本目录表格；**标签只允许服务端有限枚举**，需要新基数维度先评审。
- 新日志点：用 `observability.Logger(ctx).Info/Warn/ErrorContext`；
  绝不把凭据、令牌、用户输入原文放进属性值（脱敏是兜底，不是许可）。
- 测试口径：指标断言走 `Registry().Gather()` 或 `/metrics` 文本；
  脱敏变更必须保持负向测试红/绿可证（见 `redact_test.go` 的注入样例）。
