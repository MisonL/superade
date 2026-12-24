"use client";

import Link from "next/link";
import { useCallback, useEffect, useState } from "react";
import Shell from "../../components/shell";
import { get, post } from "../../lib/api";
import type { Project } from "../../lib/types";

export default function ProjectsPage() {
  const [rows, setRows] = useState<Project[]>([]);
  const [name, setName] = useState("");
  const [slug, setSlug] = useState("");
  const [vis, setVis] = useState("private");
  const [err, setErr] = useState("");
  const [ok, setOk] = useState("");

  const load = useCallback(() => {
    get<{ items: Project[] }>("/projects").then((r) => setRows(r.items || [])).catch((e) => setErr(String(e?.message || e)));
  }, []);
  useEffect(load, [load]);

  async function create(e: React.FormEvent) {
    e.preventDefault();
    setErr("");
    setOk("");
    try {
      await post("/projects", { name, slug: slug || undefined, visibility: vis });
      setOk(`已创建项目 ${name}`);
      setName("");
      setSlug("");
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  return (
    <Shell>
      <h1>项目</h1>
      <form onSubmit={create} className="card">
        <div className="row">
          <div>
            <label>名称</label>
            <input value={name} onChange={(e) => setName(e.target.value)} required />
          </div>
          <div>
            <label>slug（可空，自动生成）</label>
            <input value={slug} onChange={(e) => setSlug(e.target.value)} />
          </div>
          <div>
            <label>可见性</label>
            <select value={vis} onChange={(e) => setVis(e.target.value)}>
              <option value="private">私有</option>
              <option value="workspace">空间可见</option>
            </select>
          </div>
        </div>
        <div style={{ marginTop: 12 }}>
          <button className="primary">新建项目</button>
        </div>
        {ok && <div className="notice">{ok}</div>}
        {err && <div className="error-box">{err}</div>}
      </form>
      <section className="card">
        <table>
          <thead>
            <tr>
              <th>项目</th>
              <th>slug</th>
              <th>可见性</th>
              <th>创建时间</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((p) => (
              <tr key={p.id}>
                <td>
                  <Link href={`/projects/${p.id}`}>{p.name}</Link>{" "}
                  <Link href={`/issues?project=${p.id}`} className="muted small">需求</Link>
                </td>
                <td className="muted">{p.slug}</td>
                <td>{p.visibility}</td>
                <td className="muted">{p.created_at ? new Date(p.created_at).toLocaleDateString() : "-"}</td>
              </tr>
            ))}
            {rows.length === 0 && (
              <tr>
                <td colSpan={4} className="muted">还没有项目，先建一个。</td>
              </tr>
            )}
          </tbody>
        </table>
      </section>
    </Shell>
  );
}
