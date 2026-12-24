"use client";

// 成本页：按 issue / agent / project 三种归因（SPEC-P1-01 §6 度量口径）。

import { useEffect, useState } from "react";
import Shell from "../../components/shell";
import { fmtCost, fmtTokens, get } from "../../lib/api";
import type { UsageRow } from "../../lib/types";

export default function CostsPage() {
  const [group, setGroup] = useState("agent");
  const [window, setWindow] = useState("30d");
  const [rows, setRows] = useState<UsageRow[]>([]);
  const [err, setErr] = useState("");
  useEffect(() => {
    setErr("");
    get<{ items: UsageRow[] }>(`/usage?group=${group}&window=${window}`)
      .then((r) => setRows(r.items || []))
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
  }, [group, window]);
  const total = rows.reduce((a, r) => a + r.cost_microusd, 0);
  return (
    <Shell>
      <h1>成本</h1>
      <div className="toolbar">
        <select value={group} onChange={(e) => setGroup(e.target.value)} style={{ width: 160 }}>
          <option value="agent">按数字员工</option>
          <option value="issue">按需求</option>
          <option value="project">按项目</option>
        </select>
        <select value={window} onChange={(e) => setWindow(e.target.value)} style={{ width: 140 }}>
          <option value="">全量</option>
          <option value="7d">近 7 天</option>
          <option value="30d">近 30 天</option>
          <option value="90d">近 90 天</option>
        </select>
        <span className="spacer" />
        <b>{fmtCost(total)}</b>
      </div>
      {err && <div className="error-box">{err}</div>}
      <section className="card">
        <table>
          <thead>
            <tr><th>名称</th><th className="num">输入</th><th className="num">输出</th><th className="num">成本</th></tr>
          </thead>
          <tbody>
            {rows.map((r) => (
              <tr key={r.id}>
                <td>{r.name}</td>
                <td className="num">{fmtTokens(r.in_tok)}</td>
                <td className="num">{fmtTokens(r.out_tok)}</td>
                <td className="num">{fmtCost(r.cost_microusd)}{r.has_unknown_cost ? " *" : ""}</td>
              </tr>
            ))}
            {rows.length === 0 && <tr><td colSpan={4} className="muted">暂无用量。</td></tr>}
          </tbody>
        </table>
        <p className="muted small">* 含价目未覆盖的模型用量（unknown_cost），成本行仅统计可折算部分。</p>
      </section>
    </Shell>
  );
}
