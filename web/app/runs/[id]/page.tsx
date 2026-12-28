"use client";

// run 回放（MISON-27）：transcript 列表升级为结构化时间线。
// - 两条 seq 流（daemon/server）归并呈现，关键节点打标（steer/claim/迁移/打回/
//   租约丢失/围栏拒写/证据核验/评审决策/inquire-答复）；
// - 逐段 usage + 累计成本；多 attempt 切换对比；失败点定位并跳转。

import Link from "next/link";
import { useParams } from "next/navigation";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import PRCard from "../../../components/pr-card";
import Shell from "../../../components/shell";
import { get } from "../../../lib/api";
import type { PRRef, ReplayItem, ReplayMarker, ReplayResult, ReviewDecision, Run } from "../../../lib/types";

const markerTone: Partial<Record<ReplayMarker, string>> = {
  steer: "info", usage: "info", claim: "info",
  review_requested: "info", merged: "ok", review_approve: "ok",
  cancel: "warn", blocked: "bad", fail: "bad", rework_queued: "bad",
  review_reject: "bad", lease_lost: "bad", fenced_reject: "bad",
  override: "warn", cost_check: "warn",
  gate_review: "info", gate_downgrade: "warn",
  inquire: "accent", answered: "ok", rework: "bad", pr: "accent",
  cancel_requested: "warn", cancel_ack: "warn",
  interrupt: "warn", interrupt_ack: "warn", truncated: "warn",
  chunk_incomplete: "bad",
};

const srcLabel: Record<ReplayItem["src"], string> = {
  daemon: "转录", server: "注入", audit: "事件脊柱", review: "评审", context: "上下文",
};

function usd(microusd: number | undefined): string {
  if (microusd === undefined) return "-";
  return "$" + (microusd / 1_000_000).toFixed(4);
}

export default function RunReplayPage() {
  const { id } = useParams<{ id: string }>();
  const [run, setRun] = useState<Run | null>(null);
  const [replay, setReplay] = useState<ReplayResult | null>(null);
  const [decisions, setDecisions] = useState<ReviewDecision[]>([]);
  const [prs, setPrs] = useState<PRRef[]>([]);
  const [err, setErr] = useState("");
  // null = 全部 attempt；number = 只看该轮（多 attempt 切换对比）。
  const [attemptFilter, setAttemptFilter] = useState<number | null>(null);
  const [flashIndex, setFlashIndex] = useState<number | null>(null);
  const listRef = useRef<HTMLDivElement | null>(null);

  const load = useCallback(() => {
    get<Run>(`/runs/${id}`).then(setRun).catch((e) => setErr(String(e?.message || e)));
    get<ReplayResult>(`/runs/${id}/replay`).then(setReplay).catch(() => setReplay(null));
    get<{ items: ReviewDecision[] }>(`/runs/${id}/review-decisions`).then((r) => setDecisions(r.items || [])).catch(() => {});
    get<{ items: PRRef[] }>(`/runs/${id}/prs`).then((r) => setPrs(r.items || [])).catch(() => {});
  }, [id]);

  useEffect(load, [load]);

  const items = useMemo(() => {
    if (!replay) return [];
    return attemptFilter === null
      ? replay.timeline
      : replay.timeline.filter((it) => it.attempt === attemptFilter);
  }, [replay, attemptFilter]);

  const jumpToFailure = useCallback(() => {
    if (!replay?.failure) return;
    const f = replay.failure;
    setAttemptFilter(null);
    // 等过滤复位后再滚动；index 是全量 timeline 下标。
    requestAnimationFrame(() => {
      const el = listRef.current?.querySelector(`[data-idx="${f.index}"]`);
      if (el) {
        el.scrollIntoView({ behavior: "smooth", block: "center" });
        setFlashIndex(f.index);
        setTimeout(() => setFlashIndex(null), 2400);
      }
    });
  }, [replay]);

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
          {replay && <>
            <span className="muted">上下文</span>
            <span className="muted small">
              {replay.context_available ? `issue_context rev ${replay.context_revision}（只读并入）` : "无上下文记录"}
            </span>
          </>}
        </div>
      </section>

      {replay?.failure && (
        <section className="card" style={{ borderColor: "var(--bad)" }}>
          <div style={{ display: "flex", alignItems: "center", gap: 10, flexWrap: "wrap" }}>
            <span className="badge bad">失败点</span>
            <code>{replay.failure.reason_code}</code>
            <span className="muted small">
              第 {replay.failure.attempt + 1} 轮 · {replay.failure.src}
              {replay.failure.kind ? ` · ${replay.failure.kind}` : ""}
            </span>
            <span className="spacer" />
            <button className="btn" onClick={jumpToFailure} type="button">跳到失败事件</button>
          </div>
        </section>
      )}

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

      {replay && (
        <section className="card">
          <h2 style={{ fontSize: 17, marginTop: 0 }}>回放时间线（{replay.totals.events} 条转录 · {replay.totals.markers} 个标记）</h2>
          {replay.output_truncated && (
            <p className="muted" style={{ fontSize: 13 }}>
              本轮有超限转录被截断：时间线上带 truncated 标记的节点是分块留痕（保留原文哈希与字节数）。
            </p>
          )}
          {replay.truncated && (
            <p className="badge warn">事件超过上限，时间线只含前段；全量走 transcript 分页端点。</p>
          )}
          {/* attempt 切换对比 */}
          <div style={{ display: "flex", gap: 8, flexWrap: "wrap", margin: "8px 0" }}>
            <button type="button" className={"btn" + (attemptFilter === null ? " primary" : "")} onClick={() => setAttemptFilter(null)}>
              全部（成本 {usd(replay.totals.cost_microusd)}）
            </button>
            {replay.attempts.map((a) => (
              <button
                key={a.attempt}
                type="button"
                className={"btn" + (attemptFilter === a.attempt ? " primary" : "")}
                onClick={() => setAttemptFilter(attemptFilter === a.attempt ? null : a.attempt)}
                title={`事件 ${a.events} · in ${a.usage_in} / out ${a.usage_out} · ${usd(a.cost_microusd)}`}
              >
                第 {a.attempt + 1} 轮
                {a.failure_reason_code ? <span className="badge bad"> {a.failure_reason_code}</span> : null}
              </button>
            ))}
          </div>
          <div ref={listRef}>
            {items.length === 0 && <p className="muted">这一轮还没有转录事件。</p>}
            {items.map((it) => {
              // 跳转锚点用全量下标，过滤视图里保持可寻。
              const fullIdx = replay.timeline.indexOf(it);
              const isFailure = replay.failure && replay.failure.index === fullIdx;
              return (
                <div
                  key={`${it.src}-${it.seq ?? ""}-${it.at}-${fullIdx}`}
                  data-idx={fullIdx}
                  style={{
                    display: "flex", gap: 8, alignItems: "baseline", flexWrap: "wrap",
                    borderBottom: "1px solid var(--line)", padding: "7px 0",
                    background: flashIndex === fullIdx ? "var(--accent-soft)" : undefined,
                    transition: "background 0.6s",
                  }}
                >
                  <span className="muted small" style={{ fontVariantNumeric: "tabular-nums", minWidth: 148 }}>
                    {new Date(it.at).toLocaleString()}
                  </span>
                  <span className="badge" style={{ opacity: 0.85 }}>{srcLabel[it.src]}</span>
                  {it.marker ? (
                    <span className={"badge " + (markerTone[it.marker] || "")} title={it.marker}>{it.marker}</span>
                  ) : (
                    <span className="muted small">{it.kind}</span>
                  )}
                  <span style={{ flex: 1, minWidth: 220 }}>
                    <span className="muted small">
                      {it.src !== "audit" && it.seq ? `#${it.seq} ` : ""}
                      第 {it.attempt + 1} 轮
                      {it.tool ? ` · 工具 ${it.tool.name || "?"}${it.tool.is_error ? "（失败）" : ""}` : ""}
                    </span>
                    {it.text ? <div style={{ whiteSpace: "pre-wrap" }}>{it.text}</div> : null}
                    {it.reason_code ? <code>{it.reason_code}</code> : null}
                  </span>
                  {it.usage && (
                    <span className="muted small" style={{ fontVariantNumeric: "tabular-nums", textAlign: "right", whiteSpace: "nowrap" }}>
                      +{it.usage.input_tokens}in/+{it.usage.output_tokens}out · {usd(it.usage.cost_microusd)}
                      {it.usage.unknown_cost ? "（未知价）" : ""}
                      {it.cumulative_cost_microusd !== undefined && (
                        <> · 累计 {usd(it.cumulative_cost_microusd)}</>
                      )}
                    </span>
                  )}
                  {isFailure && <span className="badge bad">失败锚点</span>}
                </div>
              );
            })}
          </div>
        </section>
      )}
    </Shell>
  );
}
