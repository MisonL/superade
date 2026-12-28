"use client";

// 技能库（MISON-33）：数字员工技能的管理页——列表、新建、编辑正文、删除。
// 口径与后端 register_skills.go 对齐：名字空间内唯一；private 仅创建者/空间管理员
// 可见可编辑；删除为软删（绑定不再注入下一次 run）。

import { useEffect, useState } from "react";
import Shell from "../../components/shell";
import { del, get, patch, post } from "../../lib/api";
import type { Skill } from "../../lib/types";

const emptyForm = { name: "", description: "", content: "", visibility: "workspace" };

export default function SkillsPage() {
  const [items, setItems] = useState<Skill[]>([]);
  const [form, setForm] = useState({ ...emptyForm });
  const [editing, setEditing] = useState<Skill | null>(null);
  const [draft, setDraft] = useState({ description: "", content: "", visibility: "workspace" });
  const [err, setErr] = useState("");
  const [pendingDelete, setPendingDelete] = useState("");

  const load = () => {
    get<{ items: Skill[] }>("/skills").then((r) => setItems(r.items || [])).catch(() => {});
  };
  useEffect(load, []);

  async function create(e: React.FormEvent) {
    e.preventDefault();
    setErr("");
    try {
      await post("/skills", {
        name: form.name, description: form.description || undefined,
        content: form.content || undefined, visibility: form.visibility,
      });
      setForm({ ...emptyForm });
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  async function openEdit(s: Skill) {
    setErr("");
    try {
      const full = await get<Skill>(`/skills/${encodeURIComponent(s.id)}`);
      setEditing(full);
      setDraft({
        description: full.description || "", content: full.content || "",
        visibility: full.visibility,
      });
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  async function saveEdit() {
    if (!editing) return;
    setErr("");
    try {
      await patch(`/skills/${encodeURIComponent(editing.id)}`, {
        description: draft.description, content: draft.content, visibility: draft.visibility,
      });
      setEditing(null);
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  async function remove(s: Skill) {
    // 两步确认，避免误点直接删。
    if (pendingDelete !== s.id) { setPendingDelete(s.id); return; }
    setPendingDelete("");
    setErr("");
    try {
      await del(`/skills/${encodeURIComponent(s.id)}`);
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  return (
    <Shell>
      <h1>技能库</h1>
      <p className="muted small">
        技能是数字员工的知识条目：绑定到 agent 后，正文会随下一次 run 注入其提示上下文（超预算自动截断并留痕）。
        绑定决定员工读到什么，属治理面——只有空间 owner/admin 的真人能改绑定；技能一旦绑定，正文也只由创建者或管理员真人修订。
      </p>
      <form onSubmit={create} className="card">
        <h2 style={{ fontSize: 17 }}>新建技能</h2>
        <div className="row">
          <div>
            <label>名字</label>
            <input value={form.name} onChange={(e) => setForm({ ...form, name: e.target.value })} required />
          </div>
          <div>
            <label>可见性</label>
            <select value={form.visibility} onChange={(e) => setForm({ ...form, visibility: e.target.value })}>
              <option value="workspace">空间可见</option>
              <option value="private">仅创建者/管理员</option>
            </select>
          </div>
        </div>
        <div style={{ marginTop: 8 }}>
          <label>一句话说明</label>
          <input value={form.description} onChange={(e) => setForm({ ...form, description: e.target.value })} />
        </div>
        <div style={{ marginTop: 8 }}>
          <label>正文</label>
          <textarea
            rows={6} style={{ width: "100%" }} value={form.content}
            onChange={(e) => setForm({ ...form, content: e.target.value })}
            placeholder="给数字员工的领域知识/操作要点，支持多行"
          />
        </div>
        <div style={{ marginTop: 12 }}><button className="primary">保存技能</button></div>
        {err && <div className="error-box">{err}</div>}
      </form>

      {editing && (
        <section className="card">
          <h2 style={{ fontSize: 17 }}>编辑「{editing.name}」（revision {editing.revision}）</h2>
          <div>
            <label>可见性</label>
            <select value={draft.visibility} onChange={(e) => setDraft({ ...draft, visibility: e.target.value })}>
              <option value="workspace">空间可见</option>
              <option value="private">仅创建者/管理员</option>
            </select>
          </div>
          <div style={{ marginTop: 8 }}>
            <label>一句话说明</label>
            <input value={draft.description} onChange={(e) => setDraft({ ...draft, description: e.target.value })} />
          </div>
          <div style={{ marginTop: 8 }}>
            <label>正文</label>
            <textarea
              rows={10} style={{ width: "100%" }} value={draft.content}
              onChange={(e) => setDraft({ ...draft, content: e.target.value })}
            />
          </div>
          <div className="row" style={{ marginTop: 12 }}>
            <button className="primary" onClick={saveEdit}>保存修改</button>
            <button onClick={() => setEditing(null)}>取消</button>
          </div>
        </section>
      )}

      <section className="card">
        <h2 style={{ fontSize: 17 }}>技能列表</h2>
        <table>
          <thead>
            <tr><th>名字</th><th>说明</th><th>可见性</th><th>revision</th><th>更新时间</th><th>操作</th></tr>
          </thead>
          <tbody>
            {items.map((s) => (
              <tr key={s.id}>
                <td>{s.name}</td>
                <td className="muted">{s.description || "-"}</td>
                <td>
                  <span className={"badge " + (s.visibility === "workspace" ? "ok" : "warn")}>
                    {s.visibility === "workspace" ? "空间可见" : "私有"}
                  </span>
                </td>
                <td className="muted">{s.revision}</td>
                <td className="muted small">{s.updated_at ? new Date(s.updated_at).toLocaleString() : "-"}</td>
                <td>
                  {s.can_edit && <button onClick={() => openEdit(s)}>编辑</button>}
                  {s.can_edit && (
                    <button
                      style={{ marginLeft: 8 }}
                      onClick={() => remove(s)}
                    >
                      {pendingDelete === s.id ? "确认删除" : "删除"}
                    </button>
                  )}
                </td>
              </tr>
            ))}
            {items.length === 0 && <tr><td colSpan={6} className="muted">还没有技能。</td></tr>}
          </tbody>
        </table>
        <p className="muted small">
          绑定技能：数字员工页选择 agent 后整组替换；绑定变更只影响下一次 run，不打断在跑的 run。
        </p>
      </section>
    </Shell>
  );
}
