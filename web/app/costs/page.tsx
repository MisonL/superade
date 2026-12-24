"use client";

// 成本页：按人 / issue / 数字员工 / 项目四种归因（SPEC-P1-01 §6 度量口径），
// 外加 MISON-18 的软性预算面板：每条预算一个进度条 + 状态标记（warn/over）。
// 预算是治理信号不是门禁——页面上也这么说，别让人以为超了会拦 run。

import { useEffect, useState } from "react";
import Shell from "../../components/shell";
import { fmtCost, fmtTokens, get } from "../../lib/api";
import type { BudgetView, UsageRow } from "../../lib/types";

const GROUPS: { value: string; label: string }[] = [
  { value: "owner", label: "按人" },
  { value: "agent", label: "按数字员工" },
  { value: "issue", label: "按需求" },
  { value: "project", label: "按项目" },
];

const BUDGET_STATE: Record<BudgetView["state"], { text: string; tone: string; color: string }> = {
  normal: { text: "正常", tone: "ok", color: "var(--ok)" },
  warn: { text: "预警", tone: "warn", color: "var(--warn)" },
  over: { text: "超限", tone: "bad", color: "var(--bad)" },
};

function budgetLabel(b: BudgetView): string {
  const scope = b.scope === "workspace" ? "空间预算" : `项目「${b.project_name || b.project_id}」`;
  const period = b.period === "monthly" ? "本自然月" : "累计";
  return `${scope} · ${period}`;
}

export default function CostsPage() {
  const [group, setGroup] = useState("agent");
  const [window, setWindow] = useState("30d");
  const [rows, setRows] = useState<UsageRow[]>([]);
  const [budgets, setBudgets] = useState<BudgetView[]>([]);
  const [err, setErr] = useState("");
  useEffect(() => {
    setErr("");
    get<{ items: UsageRow[] }>(`/usage?group=${group}&window=${window}`)
      .then((r) => setRows(r.items || []))
      .catch((e) => setErr(e instanceof Error ? e.message : String(e)));
  }, [group, window]);
  // 预算列表与归因表独立加载：预算接口失败（如无权限的部署）不影响成本表。
  useEffect(() => {
    get<{ items: BudgetView[] }>("/budget")
      .then((r) => setBudgets(r.items || []))
      .catch(() => setBudgets([]));
  }, []);
  const total = rows.reduce((a, r) => a + r.cost_microusd, 0);
  return (
    <Shell>
      <h1>成本</h1>
      {budgets.length > 0 && (
        <section className="card">
          <h2 style={{ marginTop: 0 }}>预算（软性告警，超限不拦截运行）</h2>
          {budgets.map((b) => {
            const st = BUDGET_STATE[b.state] || BUDGET_STATE.normal;
            const pct = b.limit_microusd > 0
              ? Math.min(100, Math.round((b.spent_microusd / b.limit_microusd) * 100))
              : 0;
            return (
              <div key={b.id} style={{ marginBottom: 12 }}>
                <div style={{ display: "flex", alignItems: "center", gap: 8, marginBottom: 4 }}>
                  <b>{budgetLabel(b)}</b>
                  {!b.enabled && <span className="badge">已停用</span>}
                  <span className={`badge ${st.tone}`}>{st.text}</span>
                  <span className="spacer" />
                  <span className="num muted">
                    {fmtCost(b.spent_microusd)} / {fmtCost(b.limit_microusd)}（{pct}%）
                  </span>
                </div>
                <div
                  style={{
                    height: 8, borderRadius: "var(--radius-sm)", background: "var(--bg-sunken)",
                    border: "1px solid var(--line)", overflow: "hidden",
                  }}
                  role="progressbar" aria-valuenow={pct} aria-valuemin={0} aria-valuemax={100}
                  aria-label={`${budgetLabel(b)} 已用 ${pct}%`}
                >
                  <div style={{ width: `${pct}%`, height: "100%", background: st.color }} />
                </div>
                {b.has_unknown_cost && (
                  <div className="muted small">含价目未覆盖的用量（unknown_cost），未折算计入。</div>
                )}
              </div>
            );
          })}
        </section>
      )}
      <div className="toolbar">
        <select value={group} onChange={(e) => setGroup(e.target.value)} style={{ width: 160 }}>
          {GROUPS.map((g) => (
            <option key={g.value} value={g.value}>{g.label}</option>
          ))}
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
            {rows.map((r, i) => (
              <tr key={r.id || `unattributed-${i}`}>
                <td>{r.name || (group === "owner" ? "（未归因）" : r.id)}</td>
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
