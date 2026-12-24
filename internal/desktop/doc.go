// Package desktop 实现 MyGo 桌面开箱（MISON-34，SPEC-P1-01 §4 P1b Must）：
// 在本机以子进程编排 server 与 embedded daemon（单实例锁、健康探测、
// 崩溃有界重启、优雅停机，日志与状态归集到用户数据目录），并用系统 WebView
// 承载现有 Web UI；WebView 不可用时降级为系统默认浏览器并给出明确 CLI 指引，
// 绝不白屏卡死。数据默认全本地（127.0.0.1 + 用户数据目录），呼应个人档
// 「开箱即用 + 代码不出本机」（ADR-001 / ADR-015）。
//
// WebView 依赖按 build tag 隔离（ADR-001「适配层预留退路」）：默认构建不含
// mygo 依赖（Shell 为未绑定桩实现，auto 决策自动走浏览器降级）；
// `go build -tags superade_mygo` 才挂上系统 WebView 窗口壳。检测与降级决策、
// 进程监管都是纯注入点（Shell / Prober / Sleep / StartProc），可在无 GUI 的
// CI 环境完整单测；GUI 手工验收见 README 桌面小节，不进 CI。
package desktop
