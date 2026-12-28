"use client";

// issue 详情：验收/DoR 展示、评论 + 可解释路由、runs 列表（派 run）、PR 评审面板。

import Link from "next/link";
import { useParams } from "next/navigation";
import { useCallback, useEffect, useState } from "react";
import CommentEditor from "../../../components/comment-editor";
import PRCard from "../../../components/pr-card";
import Shell from "../../../components/shell";
import { get, post } from "../../../lib/api";
import type { AgentInfo, Comment, Issue, PRRef, Run, TriggerOutcome } from "../../../lib/types";

interface WithPRs extends Run {
  prs?: PRRef[];
}

export default function IssueDetailPage() {
  const { id } = useParams<{ id: string }>();
  const [issue, setIssue] = useState<Issue | null>(null);
  const [comments, setComments] = useState<Comment[]>([]);
  const [runs, setRuns] = useState<WithPRs[]>([]);
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [dispatch, setDispatch] = useState("");
  const [err, setErr] = useState("");
  const [lastOutcomes, setLastOutcomes] = useState<TriggerOutcome[]>([]);
  const [status, setStatus] = useState("");
  // MISON-27：评论搜索（服务端 trigram 子串匹配，命中按相关度排）。
  const [cq, setCq] = useState("");
  const [cqApplied, setCqApplied] = useState("");

  const loadComments = useCallback(() => {
    const qs = cqApplied.trim() ? `?q=${encodeURIComponent(cqApplied.trim())}` : "";
    get<{ items: Comment[] }>(`/issues/${id}/comments${qs}`).then((r) => setComments(r.items || [])).catch(() => {});
  }, [id, cqApplied]);

  const load = useCallback(() => {
    get<Issue>(`/issues/${id}`)
      .then(setIssue)
      .catch((e) => setErr(String(e?.message || e)));
    get<{ items: Run[] }>(`/issues/${id}/runs`).then(async (r) => {
      const withPrs: WithPRs[] = await Promise.all(
        (r.items || []).map(async (run) => {
          try {
            const prs = await get<{ items: PRRef[] }>(`/runs/${run.id}/prs`);
            return { ...run, prs: prs.items || [] };
          } catch {
            return { ...run, prs: [] };
          }
        }),
      );
      setRuns(withPrs);
    }).catch(() => {});
    get<{ items: AgentInfo[] }>("/agents").then((r) => setAgents(r.items || [])).catch(() => {});
  }, [id]);

  // 评论单独随搜索词重载（不牵动 issue/run/agent 全量刷新）。
  useEffect(loadComments, [loadComments]);

  useEffect(load, [load]);

  async function setStatusAndSave(to: string) {
    try {
      await post(`/issues/${id}/status`, { status: to });
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  async function enqueue() {
    if (!dispatch) return;
    setErr("");
    try {
      await post("/runs", { issue_id: id, agent_id: dispatch, reason: "manual dispatch from web" });
      load();
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    }
  }

  if (!issue && !err) return <Shell><p className="muted">载入中…</p></Shell>;

  return (
    <Shell>
      {issue && (
        <>
          <div className="toolbar">
            <h1 style={{ margin: 0 }}>#{issue.number} {issue.title}</h1>
            <span className="spacer" />
            <span className="badge">{issue.status}</span>
            <span className="badge">{issue.ci_mode === "none" ? "无流水线：隔离测试+强制人审" : "CI 为唯一可信源"}</span>
          </div>
          <section className="card">
            <div className="kv">
              <span className="muted">状态流转</span>
              <span>
                <select value={status || issue.status} onChange={(e) => setStatus(e.target.value)}>
                  {["todo", "in_progress", "review", "merged", "blocked", "done", "cancelled"].map((s) => (
                    <option key={s} value={s}>{s}</option>
                  ))}
                </select>
              </span>
              <span className="muted" />
              <span>
                <button className="small" disabled={!status || status === issue.status} onClick={() => setStatusAndSave(status)}>
                  应用状态
                </button>
              </span>
              <span className="muted">描述</span>
              <span style={{ whiteSpace: "pre-wrap" }}>{issue.description || "（无）"}</span>
              <span className="muted">验收标准</span>
              <span style={{ whiteSpace: "pre-wrap" }}>{issue.acceptance || "（未填 —— agent 拿不到验收口径，评审也只能凭感觉）"}</span>
              <span className="muted">review 请求于</span>
              <span>{issue.review_requested_at ? new Date(issue.review_requested_at).toLocaleString() : "-"}</span>
            </div>
          </section>

          <section className="card">
            <div className="toolbar">
              <h2 style={{ margin: 0, fontSize: 17 }}>runs</h2>
              <span className="spacer" />
              <select value={dispatch} onChange={(e) => setDispatch(e.target.value)} style={{ width: 260 }}>
                <option value="">选择 agent 直接派 run…</option>
                {agents.map((a) => (
                  <option key={a.id} value={a.id}>
                    {a.name}{a.runtime_online ? "" : "（runtime 离线，将挂起）"}
                  </option>
                ))}
              </select>
              <button onClick={enqueue} disabled={!dispatch}>派 run</button>
            </div>
            {err && <div className="error-box">{err}</div>}
            {runs.length === 0 && <p className="muted">尚无 run。用下方评论 @ agent（意图 assign），或直接选 agent 派 run。</p>}
            {runs.map((r) => (
              <div key={r.id} style={{ borderTop: "1px solid var(--line)", paddingTop: 10, marginTop: 8 }}>
                <div className="toolbar">
                  <Link href={`/runs/${r.id}`} className="badge accent">{r.state}</Link>
                  <span className="muted small">{r.agent_id} · attempt {r.attempt + 1}</span>
                  <span className="spacer" />
                  {r.head_sha && <span className="muted small">head <code>{r.head_sha.slice(0, 10)}</code></span>}
                  {r.evidence_verified_by && <span className="badge ok">证据 {r.evidence_verified_by}</span>}
                  {r.state === "working" && (
                    <button
                      className="small"
                      onClick={async () => { await post(`/runs/${r.id}/interrupt`, { reason: "interrupted from web" }); load(); }}
                    >
                      打断
                    </button>
                  )}
                  {(r.state === "working" || r.state === "claimed" || r.state === "preparing" || r.state === "interrupted") && (
                    <button
                      className="small danger"
                      onClick={async () => { await post(`/runs/${r.id}/cancel`, { reason: "cancelled from web" }); load(); }}
                    >
                      取消
                    </button>
                  )}
                </div>
                {r.defer_reason && <p className="muted small">defer: {r.defer_reason}</p>}
                {r.prs?.map((p) => <PRCard key={p.id} run={r} pr={p} onChanged={load} />)}
              </div>
            ))}
          </section>

          <CommentEditor issueId={id} onPublished={(o) => { setLastOutcomes(o); load(); }} />
          {lastOutcomes.length > 0 && (
            <div className="notice">
              <b>发布结果（trigger_outcome）</b>
              <ul style={{ margin: "4px 0", paddingLeft: 18 }}>
                {lastOutcomes.map((o) => (
                  <li key={o.id}>
                    {o.target_kind} {o.target_id.slice(0, 12)} → <b>{o.outcome}</b>
                    {o.reason_code ? `（${o.reason_code}）` : ""}
                  </li>
                ))}
              </ul>
            </div>
          )}

          <section className="card">
            <div style={{ display: "flex", alignItems: "center", gap: 8 }}>
              <h2 style={{ fontSize: 17, margin: 0 }}>时间线</h2>
              <form
                role="search"
                style={{ marginLeft: "auto", display: "flex", gap: 6 }}
                onSubmit={(e) => { e.preventDefault(); setCqApplied(cq); }}
              >
                <input
                  aria-label="搜索评论"
                  placeholder="搜索评论正文"
                  value={cq}
                  onChange={(e) => setCq(e.target.value)}
                  style={{ minWidth: 180 }}
                />
                <button className="btn" type="submit">搜索</button>
                {cqApplied && (
                  <button className="btn" type="button" onClick={() => { setCq(""); setCqApplied(""); }}>清除</button>
                )}
              </form>
            </div>
            {cqApplied && (
              <p className="muted small" style={{ marginBottom: 4 }}>搜索“{cqApplied}” · {comments.length} 条命中</p>
            )}
            {comments.length === 0 && (
              <p className="muted">{cqApplied ? "没有命中的评论。" : "还没有评论。"}</p>
            )}
            {comments.map((c) => (
              <div key={c.id} style={{ borderBottom: "1px solid var(--line)", padding: "8px 0" }}>
                <span className={"badge " + (c.author_type === "agent" ? "accent" : "")}>
                  {c.author_type} {c.author_id.slice(0, 10)}
                </span>
                {c.intent && <span className="badge info">{c.intent}</span>}
                {c.created_at && <span className="muted small"> {new Date(c.created_at).toLocaleString()}</span>}
                <p style={{ whiteSpace: "pre-wrap", margin: "6px 0 0" }}>{c.content}</p>
              </div>
            ))}
          </section>
        </>
      )}
      {!issue && err && <div className="error-box">{err}</div>}
    </Shell>
  );
}
