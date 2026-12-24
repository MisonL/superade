"use client";

// 三视图看板最小集（SPEC-P1-01 §4-11）：在跑 / 待评审 / 阻塞 + 每列成本汇总。
// MISON-26（M5-I）：维度切换（列表 / 按数字员工 / 按成员）与各桶成本小计；
// 阻塞桶带 reason 归因（证据未核 / 等人答复 / override 待续跑 / 容量挂起 /
// 租约回收 / 原因待查）与待动作责任人。

import Link from "next/link";
import { useCallback, useEffect, useState } from "react";
import Shell from "../../components/shell";
import { fmtCost, fmtTokens, get } from "../../lib/api";
import type {
  BucketGroup, DashboardView, GroupStat, ReasonStat, RunBrief, UsageRow,
} from "../../lib/types";

function sumCost(rows: RunBrief[]): number {
  return rows.reduce((acc, r) => acc + (r.cost_microusd || 0), 0);
}

const REASON_LABEL: Record<string, { text: string; tone: string }> = {
  evidence_unverified: { text: "证据未核", tone: "bad" },
  inquire_awaiting_human: { text: "等人答复", tone: "warn" },
  human_override_pending: { text: "Override 待续跑", tone: "warn" },
  deferred: { text: "容量挂起", tone: "info" },
  lease_reclaimed: { text: "租约回收", tone: "info" },
  unknown: { text: "原因待查", tone: "bad" },
};

function reasonLabel(code: string): { text: string; tone: string } {
  return REASON_LABEL[code] || { text: code, tone: "info" };
}

function ownerLabel(r: RunBrief): string {
  const o = r.action_owner;
  if (!o) return "";
  if (o.type === "user") return `待 ${o.name || o.id} 动作`;
  return `待${o.name || "管理员"}处理`;
}

function RunRow({ r }: { r: RunBrief }) {
  return (
    <div style={{ borderBottom: "1px solid var(--line)", padding: "10px 2px" }}>
      <div className="toolbar" style={{ margin: 0 }}>
        <Link href={`/runs/${r.run_id}`} className="badge accent">
          {r.state}
        </Link>
        {r.block_reason && (
          <span className={`badge ${reasonLabel(r.block_reason).tone}`}>
            {reasonLabel(r.block_reason).text}
            {r.block_reason_code && r.block_reason_code !== r.block_reason
              ? ` · ${r.block_reason_code}` : ""}
          </span>
        )}
        <Link href={`/issues/${r.issue_id}`}>
          #{r.issue_number} {r.issue_title}
        </Link>
        <span className="spacer" />
        <span className="muted small">{r.agent_name || r.agent_id}</span>
      </div>
      <div className="muted small">
        成本 {fmtCost(r.verified_cost_microusd ?? r.cost_microusd)} · in {fmtTokens(r.in_tok)} / out {fmtTokens(r.out_tok)}
        {r.unknown_cost ? " · 成本未折算" : ""}
        {r.attempt > 0 ? ` · 第 ${r.attempt + 1} 次尝试` : ""}
        {r.defer_reason && !r.block_reason ? ` · ${r.defer_reason}` : ""}
        {r.last_error_code && !r.block_reason ? ` · ${r.last_error_code}` : ""}
        {ownerLabel(r) ? ` · ${ownerLabel(r)}` : ""}
      </div>
    </div>
  );
}

// GroupTable 是按人 / 按 agent 的分组视图：计数 + 成本小计 + unknown 标记。
function GroupTable({ title, stats }: { title: string; stats: GroupStat[] }) {
  return (
    <table>
      <thead>
        <tr>
          <th>{title}</th>
          <th className="num">run</th>
          <th className="num">成本</th>
        </tr>
      </thead>
      <tbody>
        {stats.map((g, i) => (
          <tr key={g.id || `unattributed-${i}`}>
            <td>{g.name || g.id || "（未归因）"}</td>
            <td className="num">{g.runs}</td>
            <td className="num">
              {fmtCost(g.cost_microusd)}
              {g.unknown_cost_runs > 0 ? ` · ${g.unknown_cost_runs} 未折算` : ""}
            </td>
          </tr>
        ))}
        {stats.length === 0 && <tr><td colSpan={3} className="muted">暂无。</td></tr>}
      </tbody>
    </table>
  );
}

// ReasonChips 汇总阻塞归因：类目计数 + 原始码明细 + 该类目下的责任人集合。
function ReasonChips({ reasons }: { reasons: ReasonStat[] }) {
  return (
    <div style={{ marginBottom: 8 }}>
      {reasons.map((rs) => {
        const lab = reasonLabel(rs.reason);
        const who = (rs.owners || [])
          .map((o) => (o.type === "user" ? o.name || o.id : "管理员"))
          .join("、");
        const codes = (rs.codes || []).map((c) => `${c.code}×${c.runs}`).join(" ");
        return (
          <div key={rs.reason} className="muted small" style={{ marginTop: 2 }}>
            <span className={`badge ${lab.tone}`}>{lab.text}</span> {rs.runs} 条
            {rs.unknown_cost_runs > 0 ? ` · ${rs.unknown_cost_runs} 条成本未折算` : ""}
            {codes ? ` · ${codes}` : ""}
            {who ? ` · 待${who}动作` : ""}
          </div>
        );
      })}
    </div>
  );
}

function Column({
  title, rows, group, tone, dim,
}: {
  title: string; rows: RunBrief[]; group?: BucketGroup; tone: string; dim: string;
}) {
  const cost = group ? group.cost_microusd : sumCost(rows);
  const unknown = group ? group.unknown_cost_runs : rows.filter((r) => r.unknown_cost).length;
  return (
    <section className="card">
      <div className="toolbar">
        <h2 style={{ margin: 0, fontSize: 17 }}>{title}</h2>
        <span className={`badge ${tone}`}>{rows.length}</span>
        <span className="spacer" />
        <span className="muted small">
          {fmtCost(cost)}
          {unknown > 0 ? ` · ${unknown} 未折算` : ""}
        </span>
      </div>
      {dim === "list" && group?.by_reason && group.by_reason.length > 0 && (
        <ReasonChips reasons={group.by_reason} />
      )}
      {rows.length === 0 && dim === "list" && <p className="muted">暂无</p>}
      {dim === "list" && rows.map((r) => <RunRow key={r.run_id} r={r} />)}
      {dim === "agent" && group && <GroupTable title="数字员工" stats={group.by_agent} />}
      {dim === "member" && group && <GroupTable title="成员" stats={group.by_member} />}
    </section>
  );
}

export default function DashboardPage() {
  const [data, setData] = useState<DashboardView | null>(null);
  const [usage, setUsage] = useState<UsageRow[]>([]);
  const [err, setErr] = useState("");
  const [dim, setDim] = useState("list");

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
          <div className="toolbar">
            <span className="muted small">
              更新于 {new Date(data.generated_at).toLocaleString()}，共 {data.total_runs} 个未完结/待评审 run。每 15 秒自动刷新。
            </span>
            <span className="spacer" />
            <select
              value={dim} onChange={(e) => setDim(e.target.value)} style={{ width: 150 }}
              aria-label="看板维度"
            >
              <option value="list">列表视图</option>
              <option value="agent">按数字员工</option>
              <option value="member">按成员</option>
            </select>
          </div>
          <div className="grid3">
            <Column title="在跑" rows={data.active} group={data.buckets?.active} tone="info" dim={dim} />
            <Column title="待评审" rows={data.awaiting_review} group={data.buckets?.awaiting_review} tone="warn" dim={dim} />
            <Column title="阻塞" rows={data.blocked} group={data.buckets?.blocked} tone="bad" dim={dim} />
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
