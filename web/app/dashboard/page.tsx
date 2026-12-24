"use client";

// 三视图看板最小集（SPEC-P1-01 §4-11）：在跑 / 待评审 / 阻塞 + 每列成本汇总。

import Link from "next/link";
import { useCallback, useEffect, useState } from "react";
import Shell from "../../components/shell";
import { fmtCost, fmtTokens, get } from "../../lib/api";
import type { DashboardView, RunBrief, UsageRow } from "../../lib/types";

function sumCost(rows: RunBrief[]): number {
  return rows.reduce((acc, r) => acc + (r.cost_microusd || 0), 0);
}

function RunRow({ r }: { r: RunBrief }) {
  return (
    <div style={{ borderBottom: "1px solid var(--line)", padding: "10px 2px" }}>
      <div className="toolbar" style={{ margin: 0 }}>
        <Link href={`/runs/${r.run_id}`} className="badge accent">
          {r.state}
        </Link>
        <Link href={`/issues/${r.issue_id}`}>
          #{r.issue_number} {r.issue_title}
        </Link>
        <span className="spacer" />
        <span className="muted small">{r.agent_name || r.agent_id}</span>
      </div>
      <div className="muted small">
        成本 {fmtCost(r.cost_microusd)} · in {fmtTokens(r.in_tok)} / out {fmtTokens(r.out_tok)}
        {r.unknown_cost ? " · 成本未折算" : ""}
        {r.attempt > 0 ? ` · 第 ${r.attempt + 1} 次尝试` : ""}
        {r.defer_reason ? ` · ${r.defer_reason}` : ""}
        {r.last_error_code ? ` · ${r.last_error_code}` : ""}
      </div>
    </div>
  );
}

function Column({ title, rows, tone }: { title: string; rows: RunBrief[]; tone: string }) {
  return (
    <section className="card">
      <div className="toolbar">
        <h2 style={{ margin: 0, fontSize: 17 }}>{title}</h2>
        <span className={`badge ${tone}`}>{rows.length}</span>
        <span className="spacer" />
        <span className="muted small">{fmtCost(sumCost(rows))}</span>
      </div>
      {rows.length === 0 && <p className="muted">暂无</p>}
      {rows.map((r) => (
        <RunRow key={r.run_id} r={r} />
      ))}
    </section>
  );
}

export default function DashboardPage() {
  const [data, setData] = useState<DashboardView | null>(null);
  const [usage, setUsage] = useState<UsageRow[]>([]);
  const [err, setErr] = useState("");

  const load = useCallback(() => {
    get<DashboardView>("/dashboard/progress")
      .then(setData)
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
    get<{ items: UsageRow[] }>("/usage?group=agent&window=30d")
      .then((r) => setUsage(r.items || []))
      .catch(() => setUsage([]));
  }, []);

  useEffect(() => {
    load();
    const t = setInterval(load, 15000);
    return () => clearInterval(t);
  }, [load]);

  return (
    <Shell>
      <h1>看板</h1>
      {err && <div className="error-box">{err}</div>}
      {!data && !err && <p className="muted">载入中…</p>}
      {data && (
        <>
          <p className="muted small">
            更新于 {new Date(data.generated_at).toLocaleString()}，共 {data.total_runs} 个未完结/待评审 run。每 15 秒自动刷新。
          </p>
          <div className="grid3">
            <Column title="在跑" rows={data.active} tone="info" />
            <Column title="待评审" rows={data.awaiting_review} tone="warn" />
            <Column title="阻塞" rows={data.blocked} tone="bad" />
          </div>
          <section className="card">
            <h2 style={{ fontSize: 17 }}>近 30 天数字员工成本</h2>
            {usage.length === 0 && <p className="muted">暂无用量</p>}
            {usage.length > 0 && (
              <table>
                <thead>
                  <tr>
                    <th>agent</th>
                    <th className="num">输入 tok</th>
                    <th className="num">输出 tok</th>
                    <th className="num">成本</th>
                  </tr>
                </thead>
                <tbody>
                  {usage.map((u) => (
                    <tr key={u.id}>
                      <td>{u.name}</td>
                      <td className="num">{fmtTokens(u.in_tok)}</td>
                      <td className="num">{fmtTokens(u.out_tok)}</td>
                      <td className="num">
                        {fmtCost(u.cost_microusd)}
                        {u.has_unknown_cost ? " *" : ""}
                      </td>
                    </tr>
                  ))}
                </tbody>
              </table>
            )}
            <p className="muted small">* 含按价目无法折算的用量（daemon 上报 unknown_cost）。</p>
          </section>
        </>
      )}
    </Shell>
  );
}
