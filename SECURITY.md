# 安全策略

## 支持范围

`main` 分支与最新发布的版本接收安全修复；更早的 0.x 版本只修 Critical/High。

## 报告漏洞

请**不要**在公开 issue 里贴利用代码、凭据或受影响实例的地址。在 GitHub 本仓库的 Security 页
「Report a vulnerability」私密提交，内容包括：

- 受影响的版本/提交与组件（server / daemon / CLI）；
- 复现步骤或最小 PoC；
- 影响评估（读到/写到什么、是否需要已有账号）与建议的修复方向。

收到后会在 72 小时内确认，修复发布后在 CHANGELOG 的 `Security` 节致谢（如你同意）。

## 威胁模型（当前范围）

- **身份与授权**：JWT 会话 + 每请求回源成员关系；`authz.RBAC` 集中判定，`done/merge/review`
  仅 human；agent token 绑定 workspace 且禁止终态动作。
- **审计链**：每次写与审计事件同事务进入 HMAC 链，`chain_head` 串行化；篡改单条事件可被
  `VerifyWorkspace` 检出。链密钥只从 keystore (`chain`) 注入，缺失时 server 拒绝启动。
- **租约 fencing**：占用态写入必须带当前 `lease_epoch`，旧代次一律 409，避免断线重连双写。
- **数据面**：数据库查询参数化（sqlc/pgx）；`chain_key`/`jwt`/`data` 密钥不落日志。
- **不在范围内**：物理机被攻破后的内存取证、Git 托管平台自身的安全性。
