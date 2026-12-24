"use client";

// 数字员工页：agent 列表（runtime 在线态）+ 新建 agent + runtime 注册表。

import Link from "next/link";
import { useEffect, useState } from "react";
import Shell from "../../components/shell";
import { get, post } from "../../lib/api";
import type { AgentInfo, Runtime } from "../../lib/types";

export default function TeamPage() {
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [runtimes, setRuntimes] = useState<Runtime[]>([]);
  const [name, setName] = useState("");
  const [model, setModel] = useState("");
  const [err, setErr] = useState("");
  const load = () => {
    get<{ items: AgentInfo[] }>("/agents").then((r) => setAgents(r.items || [])).catch(() => {});
    get<{ items: Runtime[] }>("/runtimes").then((r) => setRuntimes(r.items || [])).catch(() => {});
  };
  useEffect(load, []);
  async function create(e: React.FormEvent) {
    e.preventDefault();
    setErr("");
    try {
      await post("/agents", { name, model: model || undefined });
      setName("");
      setModel("");
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }
  return (
    <Shell>
      <h1>数字员工</h1>
      <form onSubmit={create} className="card">
        <div className="row">
          <div>
            <label>名字</label>
            <input value={name} onChange={(e) => setName(e.target.value)} required />
          </div>
          <div>
            <label>模型（可空，BYO）</label>
            <input value={model} onChange={(e) => setModel(e.target.value)} placeholder="如 deepseek-coder" />
          </div>
        </div>
        <div style={{ marginTop: 12 }}><button className="primary">新建 agent</button></div>
        {err && <div className="error-box">{err}</div>}
      </form>
      <section className="card">
        <h2 style={{ fontSize: 17 }}>agents</h2>
        <table>
          <thead><tr><th>名字</th><th>runtime</th><th>状态</th></tr></thead>
          <tbody>
            {agents.map((a) => (
              <tr key={a.id}>
                <td>{a.name}</td>
                <td className="muted">{a.runtime_id || "未绑定"}</td>
                <td>
                  <span className={"badge " + (a.runtime_online ? "ok" : "warn")}>
                    {a.runtime_online ? "在线" : "离线/未绑定"}
                  </span>
                </td>
              </tr>
            ))}
            {agents.length === 0 && <tr><td colSpan={3} className="muted">还没有数字员工。</td></tr>}
          </tbody>
        </table>
        <p className="muted small">
          没有在线 runtime？在装有 Claude Code 的机器上启动 daemon（见 <Link href="https://github.com/MisonL/superade" target="_blank">README</Link>），agent 会自动绑定它所在的 runtime。
        </p>
      </section>
      <section className="card">
        <h2 style={{ fontSize: 17 }}>runtimes</h2>
        <table>
          <thead><tr><th>名字</th><th>os/arch</th><th>状态</th><th>心跳</th></tr></thead>
          <tbody>
            {runtimes.map((r) => (
              <tr key={r.id}>
                <td>{r.name}</td>
                <td className="muted">{r.os || "-"}/{r.arch || "-"}</td>
                <td><span className={"badge " + (r.status === "online" ? "ok" : "")}>{r.status}</span></td>
                <td className="muted small">{r.last_heartbeat ? new Date(r.last_heartbeat).toLocaleString() : "-"}</td>
              </tr>
            ))}
            {runtimes.length === 0 && <tr><td colSpan={4} className="muted">暂无 daemon 注册。</td></tr>}
          </tbody>
        </table>
      </section>
    </Shell>
  );
}
