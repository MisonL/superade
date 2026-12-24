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
  const [rows, setRows] = useState<Issue[]>([]);
  const [err, setErr] = useState("");
  useEffect(() => {
    get<{ items: Issue[] }>("/issues" + (project ? `?project_id=${project}` : ""))
      .then((r) => setRows(r.items || []))
      .catch((e) => setErr(String(e?.message || e)));
  }, [project]);
  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>需求</h1>
        <span className="spacer" />
        <Link className="btn primary" href="/issues/new">
          新建需求
        </Link>
      </div>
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
                  还没有需求。建一条带验收标准的需求，是这条闭环的起点。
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
