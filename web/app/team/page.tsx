"use client";

// 数字员工页：agent 列表（runtime 在线态）+ 新建 agent + runtime 注册表。

import Link from "next/link";
import { useEffect, useState } from "react";
import Shell from "../../components/shell";
import { get, post, put } from "../../lib/api";
import type { AgentInfo, AgentSkillItem, Runtime, Skill } from "../../lib/types";

export default function TeamPage() {
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [runtimes, setRuntimes] = useState<Runtime[]>([]);
  const [name, setName] = useState("");
  const [model, setModel] = useState("");
  const [err, setErr] = useState("");
  // MISON-33：agent 技能绑定视图（整组替换）。
  const [bindAgent, setBindAgent] = useState("");
  const [allSkills, setAllSkills] = useState<Skill[]>([]);
  const [bound, setBound] = useState<Record<string, boolean>>({});
  const [bindErr, setBindErr] = useState("");
  const [bindSaving, setBindSaving] = useState(false);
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
  async function openBinding(agentId: string) {
    setBindAgent(agentId);
    setBindErr("");
    try {
      const [sk, cur] = await Promise.all([
        get<{ items: Skill[] }>("/skills"),
        get<{ items: AgentSkillItem[] }>(`/agents/${encodeURIComponent(agentId)}/skills`),
      ]);
      setAllSkills(sk.items || []);
      const map: Record<string, boolean> = {};
      for (const it of cur.items || []) map[it.id] = true;
      setBound(map);
    } catch (e2) {
      setBindErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }
  async function saveBinding() {
    if (!bindAgent) return;
    setBindSaving(true);
    setBindErr("");
    const ids = Object.keys(bound).filter((k) => bound[k]);
    try {
      await put(`/agents/${encodeURIComponent(bindAgent)}/skills`, { skill_ids: ids });
      setBindAgent("");
    } catch (e2) {
      setBindErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBindSaving(false);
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
                  <button style={{ marginLeft: 12 }} onClick={() => openBinding(a.id)}>技能</button>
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
      {bindAgent && (
        <section className="card">
          <h2 style={{ fontSize: 17 }}>技能绑定</h2>
          {allSkills.length === 0 && <p className="muted">还没有技能，先到<Link href="/skills">技能库</Link>新建。</p>}
          {allSkills.map((sk) => (
            <label key={sk.id} style={{ display: "block", marginTop: 6 }}>
              <input
                type="checkbox" checked={!!bound[sk.id]}
                onChange={(e) => setBound({ ...bound, [sk.id]: e.target.checked })}
              />
              {" "}{sk.name}
              <span className="muted small">（{sk.visibility === "workspace" ? "空间可见" : "私有"} · r{sk.revision}）</span>
            </label>
          ))}
          <div style={{ marginTop: 12 }}>
            <button className="primary" disabled={bindSaving} onClick={saveBinding}>保存绑定</button>
            <button style={{ marginLeft: 8 }} onClick={() => setBindAgent("")}>取消</button>
          </div>
          <p className="muted small">整组替换：保存即以上勾集合为该 agent 的最新绑定；变更从下一次 run 生效。绑定决定员工读到什么，只有空间 owner/admin 的真人可改（被数字员工调用的 agent token 与成员一律 403）。</p>
          {bindErr && <div className="error-box">{bindErr}</div>}
        </section>
      )}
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
