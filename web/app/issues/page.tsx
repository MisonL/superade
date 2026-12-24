"use client";

import Link from "next/link";
import { useSearchParams } from "next/navigation";
import { Suspense, useEffect, useState } from "react";
import Shell from "../../components/shell";
import { get } from "../../lib/api";
import type { Issue } from "../../lib/types";

function statusTone(s: string): string {
  if (s === "review") return "warn";
  if (s === "merged" || s === "done" || s === "closed") return "ok";
  if (s === "blocked") return "bad";
  if (s === "in_progress" || s === "todo") return "info";
  return "";
}

function Inner() {
  const sp = useSearchParams();
  const project = sp.get("project") || "";
  const initialQ = sp.get("q") || "";
  const [rows, setRows] = useState<Issue[]>([]);
  const [err, setErr] = useState("");
  const [q, setQ] = useState(initialQ);
  const [submitted, setSubmitted] = useState(initialQ);
  useEffect(() => {
    const params = new URLSearchParams();
    if (project) params.set("project_id", project);
    if (submitted.trim()) params.set("q", submitted.trim());
    const qs = params.toString();
    get<{ items: Issue[] }>("/issues" + (qs ? `?${qs}` : ""))
      .then((r) => setRows(r.items || []))
      .catch((e) => setErr(String(e?.message || e)));
  }, [project, submitted]);
  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>需求</h1>
        <form
          onSubmit={(e) => { e.preventDefault(); setSubmitted(q); }}
          style={{ display: "flex", gap: 6, marginLeft: "auto" }}
          role="search"
        >
          <input
            aria-label="搜索需求"
            placeholder="搜索标题 / 正文 / 验收"
            value={q}
            onChange={(e) => setQ(e.target.value)}
            style={{ minWidth: 200 }}
          />
          <button className="btn" type="submit">搜索</button>
          {submitted && (
            <button className="btn" type="button" onClick={() => { setQ(""); setSubmitted(""); }}>清除</button>
          )}
        </form>
        <Link className="btn primary" href="/issues/new">
          新建需求
        </Link>
      </div>
      {submitted && !err && (
        <p className="muted small">搜索“{submitted}” · {rows.length} 条命中（中文子串，服务端 trigram 索引）</p>
      )}
      {err && <div className="error-box">{err}</div>}
      <section className="card">
        <table>
          <thead>
            <tr>
              <th>#</th>
              <th>标题</th>
              <th>状态</th>
              <th>优先级</th>
              <th>指派</th>
              <th>ci_mode</th>
            </tr>
          </thead>
          <tbody>
            {rows.map((i) => (
              <tr key={i.id}>
                <td className="muted">{i.number}</td>
                <td>
                  <Link href={`/issues/${i.id}`}>{i.title}</Link>
                </td>
                <td>
                  <span className={`badge ${statusTone(i.status)}`}>{i.status}</span>
                </td>
                <td>{i.priority || "-"}</td>
                <td className="muted">{i.assignee_id || "未指派"}</td>
                <td className="muted">{i.ci_mode}</td>
              </tr>
            ))}
            {rows.length === 0 && (
              <tr>
                <td colSpan={6} className="muted">
                  {submitted
                    ? `没有命中“${submitted}”的需求。`
                    : "还没有需求。建一条带验收标准的需求，是这条闭环的起点。"}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </section>
    </Shell>
  );
}

export default function IssuesPage() {
  return (
    <Suspense fallback={<Shell><p className="muted">载入中…</p></Shell>}>
      <Inner />
    </Suspense>
  );
}
