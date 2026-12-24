"use client";

// 评论编辑器 + 可解释路由：发布前实时预览"谁会跑/谁不跑 + reason_code"
// （ADR-011 路由原语 / ADR-017 可解释路由）。预览与发布共用同一服务端推导。

import { useCallback, useEffect, useRef, useState } from "react";
import { get, post } from "../lib/api";
import type { Candidate, PreviewResult, TriggerOutcome } from "../lib/types";

const INTENTS = [
  { value: "", label: "仅留痕（不唤醒）" },
  { value: "assign", label: "assign · 派活起 run" },
  { value: "inquire", label: "inquire · 向人澄清（run 阻塞等待）" },
  { value: "live_note", label: "live_note · 注入运行中的 run" },
  { value: "pass_on", label: "pass_on · 移交所有权" },
  { value: "ready_to_merge", label: "ready_to_merge · 通知人可合并（不起 run）" },
  { value: "notify", label: "notify · 留痕通报（不起 run）" },
];

const OUTCOME_TONE: Record<string, string> = {
  queued: "info",
  coalesced: "warn",
  deferred: "warn",
  steered: "info",
  blocked: "bad",
  passed_on: "accent",
  followup_queued: "info",
};

export default function CommentEditor({
  issueId,
  onPublished,
}: {
  issueId: string;
  onPublished: (outcomes: TriggerOutcome[]) => void;
}) {
  const [body, setBody] = useState("");
  const [intent, setIntent] = useState("assign");
  const [targets, setTargets] = useState<{ id: string; kind: string; name: string }[]>([]);
  const [candidates, setCandidates] = useState<Candidate[]>([]);
  const [picker, setPicker] = useState("");
  const [preview, setPreview] = useState<PreviewResult | null>(null);
  const [previewErr, setPreviewErr] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    get<{ candidates: Candidate[] }>("/mention-candidates")
      .then((r) => setCandidates(r.candidates || []))
      .catch(() => setCandidates([]));
  }, []);

  const mentionPayload = useCallback(() => {
    return targets.map((t) => ({ kind: t.kind, id: t.id }));
  }, [targets]);

  // 防抖预览：内容/意图/目标任一变化都重算（SPEC：预览须与发布结果一致）。
  useEffect(() => {
    if (timer.current) clearTimeout(timer.current);
    if (body.trim() === "") {
      setPreview(null);
      return;
    }
    timer.current = setTimeout(() => {
      post<PreviewResult>(`/issues/${issueId}/comments/trigger-preview`, {
        body,
        mentions: mentionPayload(),
        intent,
      })
        .then((r) => {
          setPreview(r);
          setPreviewErr("");
        })
        .catch((e) => {
          setPreview(null);
          setPreviewErr(e instanceof Error ? e.message : String(e));
        });
    }, 450);
    return () => {
      if (timer.current) clearTimeout(timer.current);
    };
  }, [body, intent, targets, issueId, mentionPayload]);

  function addMention(id: string) {
    const c = candidates.find((x) => x.id === id && x.kind === pickerKind());
    if (!c || targets.some((t) => t.id === c.id && t.kind === c.kind)) return;
    setTargets([...targets, { id: c.id, kind: c.kind, name: c.name }]);
    setBody((b) => (b + (b.endsWith(" ") || b === "" ? "" : " ") + "@" + c.name + " ").trimEnd() + " ");
    setPicker("");
  }
  function pickerKind() {
    const c = candidates.find((x) => x.id === picker);
    return c?.kind || "agent";
  }

  async function publish() {
    setBusy(true);
    setErr("");
    try {
      const r = await post<{ trigger_outcomes?: TriggerOutcome[] }>(
        `/issues/${issueId}/comments`,
        { content: body, intent, mentions: mentionPayload() },
      );
      onPublished(r.trigger_outcomes || []);
      setBody("");
      setTargets([]);
      setPreview(null);
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="card">
      <div className="row" style={{ marginBottom: 8 }}>
        <div style={{ flex: 2 }}>
          <label>评论 / 指令</label>
          <textarea
            rows={3}
            value={body}
            placeholder="给数字员工的话。用 @ 选择要叫醒的人或 agent。"
            onChange={(e) => setBody(e.target.value)}
          />
        </div>
        <div>
          <label>意图</label>
          <select value={intent} onChange={(e) => setIntent(e.target.value)}>
            {INTENTS.map((i) => (
              <option key={i.value} value={i.value}>
                {i.label}
              </option>
            ))}
          </select>
          <label>@ 目标</label>
          <select value={picker} onChange={(e) => addMention(e.target.value)}>
            <option value="">选择要 @ 的对象…</option>
            {candidates.map((c) => (
              <option key={c.kind + c.id} value={c.id}>
                [{c.kind === "agent" ? "数字员工" : "人"}] {c.name}
              </option>
            ))}
          </select>
        </div>
      </div>
      {targets.length > 0 && (
        <div className="toolbar">
          {targets.map((t) => (
            <span key={t.kind + t.id} className="badge accent">
              @{t.name}
              <button
                className="small"
                style={{ border: "none", background: "none", marginLeft: 4 }}
                onClick={() => setTargets(targets.filter((x) => !(x.id === t.id && x.kind === t.kind)))}
                aria-label={"移除 " + t.name}
              >
                ×
              </button>
            </span>
          ))}
        </div>
      )}
      {preview && (
        <div className="notice" aria-live="polite">
          <b>发布前预览（谁会跑）</b>
          {preview.targets.length === 0 && preview.conflicts.length === 0 && (
            <span> —— 不会唤醒任何人，仅留痕。</span>
          )}
          <ul style={{ margin: "6px 0", paddingLeft: 18 }}>
            {preview.targets.map((t, idx) => (
              <li key={idx}>
                <span className={`badge ${OUTCOME_TONE[t.outcome || ""] || ""}`}>
                  {t.outcome || t.action}
                  {t.reason_code ? ` · ${t.reason_code}` : ""}
                </span>{" "}
                {t.kind} {t.id.slice(0, 12)}
                {t.note ? <span className="muted"> —— {t.note}</span> : null}
              </li>
            ))}
            {preview.conflicts.map((c, idx) => (
              <li key={"c" + idx}>
                <span className="badge bad">冲突 · {c.code}</span> <span className="muted">{c.message}</span>
              </li>
            ))}
          </ul>
        </div>
      )}
      {previewErr && <div className="error-box">预览失败：{previewErr}（发布仍会给出最终判定）</div>}
      <div className="toolbar">
        <button className="primary" onClick={publish} disabled={busy || body.trim() === ""}>
          {busy ? "发布中…" : "发布评论"}
        </button>
        <span className="muted small">“保存评论 ≠ 已送达”：唤醒结果以发布后的 trigger_outcome 为准。</span>
      </div>
      {err && <div className="error-box">{err}</div>}
    </div>
  );
}
