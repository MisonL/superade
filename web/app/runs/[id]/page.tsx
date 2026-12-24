"use client";

// run 详情：状态机轨迹（transcript 投影）+ 证据 + 评审面板复用。

import Link from "next/link";
import { useParams } from "next/navigation";
import { useEffect, useState } from "react";
import PRCard from "../../../components/pr-card";
import Shell from "../../../components/shell";
import { get } from "../../../lib/api";
import type { PRRef, ReviewDecision, Run, TranscriptEvent } from "../../../lib/types";

export default function RunDetailPage() {
  const { id } = useParams<{ id: string }>();
  const [run, setRun] = useState<Run | null>(null);
  const [events, setEvents] = useState<TranscriptEvent[]>([]);
  const [decisions, setDecisions] = useState<ReviewDecision[]>([]);
  const [prs, setPrs] = useState<PRRef[]>([]);
  const [err, setErr] = useState("");

  useEffect(() => {
    get<Run>(`/runs/${id}`).then(setRun).catch((e) => setErr(String(e?.message || e)));
    get<{ items: TranscriptEvent[] }>(`/runs/${id}/transcript`).then((r) => setEvents(r.items || [])).catch(() => {});
    get<{ items: ReviewDecision[] }>(`/runs/${id}/review-decisions`).then((r) => setDecisions(r.items || [])).catch(() => {});
    get<{ items: PRRef[] }>(`/runs/${id}/prs`).then((r) => setPrs(r.items || [])).catch(() => {});
  }, [id]);

  if (err) return <Shell><div className="error-box">{err}</div></Shell>;
  if (!run) return <Shell><p className="muted">载入中…</p></Shell>;

  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>run {run.id.slice(0, 12)}</h1>
        <span className="badge accent">{run.state}</span>
        <span className="spacer" />
        <Link href={`/issues/${run.issue_id}`}>回到需求</Link>
      </div>
      <section className="card">
        <div className="kv">
          <span className="muted">agent</span><span>{run.agent_id}</span>
          <span className="muted">attempt</span><span>{run.attempt + 1}</span>
          <span className="muted">ci_mode</span><span>{run.ci_mode}</span>
          <span className="muted">head_sha</span><span><code>{run.head_sha || "-"}</code></span>
          <span className="muted">证据核验</span><span>{run.evidence_verified_by || "未核验（进 Review 前必须由 CI/隔离执行核验）"}</span>
          <span className="muted">起止</span>
          <span>
            {run.started_at ? new Date(run.started_at).toLocaleString() : "未开始"} →{" "}
            {run.ended_at ? new Date(run.ended_at).toLocaleString() : "进行中"}
          </span>
          {run.last_error_code && <><span className="muted">最近错误</span><span className="badge bad">{run.last_error_code}</span></>}
          {run.defer_reason && <><span className="muted">挂起原因</span><span>{run.defer_reason}</span></>}
        </div>
      </section>
      {run.state === "review" && prs.length > 0 && (
        prs.map((p) => <PRCard key={p.id} run={run} pr={p} onChanged={() => location.reload()} />)
      )}
      {run.state === "review" && prs.length === 0 && (
        <PRCard run={run} pr={{ id: "", repo_id: "", number: 0 }} onChanged={() => location.reload()} />
      )}
      {decisions.length > 0 && (
        <section className="card">
          <h2 style={{ fontSize: 17 }}>评审决策</h2>
          {decisions.map((d) => (
            <p key={d.id}>
              <span className={"badge " + (d.decision === "approve" ? "ok" : "bad")}>{d.decision}</span>{" "}
              <span className="muted small">{d.reason || "（无理由）"} · {d.decided_at ? new Date(d.decided_at).toLocaleString() : ""}</span>
            </p>
          ))}
        </section>
      )}
      <section className="card">
        <h2 style={{ fontSize: 17 }}>转录回放（{events.length} 事件）</h2>
        <pre style={{ maxHeight: 420, overflow: "auto" }}>
          {events.map((e) => `${String(e.seq).padStart(4, " ")} ${e.type} ${JSON.stringify(e.payload ?? {}).slice(0, 160)}`).join("\n")}
        </pre>
      </section>
    </Shell>
  );
}
