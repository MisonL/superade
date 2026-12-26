"use client";

// PR 卡片：看 diff（文件级 patch）+ 人审合并门。
// 语义对齐服务端：approve 若存在未合并 PR 会自动走合并门；reject 必须带原因并返工。
// MISON-39（ADR-019）后合并门分级：人的终审照旧；实现 agent 在证据门 + 关键路径
// 验收门（Verifier 结论/降级留痕）满足后可自合并。卡片展示分级快照供评审参考。

import { useState } from "react";
import { get, post } from "../lib/api";
import type { DiffFile, PRRef, Run } from "../lib/types";

export default function PRCard({
  run,
  pr,
  onChanged,
}: {
  run: Run;
  pr: PRRef;
  onChanged: () => void;
}) {
  const [files, setFiles] = useState<DiffFile[] | null>(null);
  const [loadErr, setLoadErr] = useState("");
  const [actionErr, setActionErr] = useState("");
  const [reason, setReason] = useState("");
  const [busy, setBusy] = useState(false);
  const inReview = run.state === "review";

  async function loadDiff() {
    setLoadErr("");
    try {
      const r = await get<{ files: DiffFile[] }>(`/prs/${pr.id}/diff`);
      setFiles(r.files || []);
    } catch (e) {
      setLoadErr(e instanceof Error ? e.message : String(e));
    }
  }

  async function decide(decision: "approve" | "reject") {
    setBusy(true);
    setActionErr("");
    try {
      await post(`/runs/${run.id}/review`, {
        decision,
        reason,
        expected_head_sha: run.head_sha || undefined,
      });
      setReason("");
      onChanged();
    } catch (e2) {
      setActionErr(e2 instanceof Error ? e2.message : String(e2));
    } finally {
      setBusy(false);
    }
  }

  return (
    <div className="card">
      <div className="toolbar">
        <b>PR #{pr.number}</b>
        <span className={"badge " + (pr.merged ? "ok" : inReview ? "warn" : "info")}>
          {pr.merged ? "已合并" : pr.review_state || pr.url ? "评审中" : "开放"}
        </span>
        {pr.gate_class && (
          <span className={"badge " + (pr.gate_class === "critical" ? "bad" : "info")}
            title={(pr.gate_categories || []).join(", ")}>
            {pr.gate_class === "critical" ? "关键路径" : pr.gate_class === "unknown" ? "分级未知" : "常规"}
          </span>
        )}
        <span className="spacer" />
        {pr.url && (
          <a href={pr.url} target="_blank" rel="noreferrer" className="small">
            在代码托管平台打开
          </a>
        )}
      </div>
      <p className="muted small">
        head_sha <code>{pr.head_sha || "-"}</code>
        {pr.head_sha !== run.head_sha && run.head_sha ? (
          <span className="badge bad"> 与证据 head 不一致</span>
        ) : null}
        {" · 证据核验：" + (run.evidence_verified_by || "未核验")}
      </p>

      {inReview && (
        <div style={{ marginBottom: 12 }}>
          <label>评审意见（打回必填；批准可留空）</label>
          <input
            value={reason}
            onChange={(e) => setReason(e.target.value)}
            placeholder="例如：报表口径按 billing day；补 CSV BOM 后重跑"
          />
          <div className="toolbar" style={{ marginTop: 10 }}>
            <button className="primary" disabled={busy} onClick={() => decide("approve")}>
              批准并合并
            </button>
            <button className="danger" disabled={busy || reason.trim() === ""} onClick={() => decide("reject")}>
              打回返工
            </button>
            <span className="muted small">expected_head_sha 已带上，PR tip 漂移会被服务端拒绝。</span>
          </div>
        </div>
      )}
      {actionErr && <div className="error-box">{actionErr}</div>}

      <div className="toolbar">
        <button onClick={loadDiff} disabled={!!files}>
          {files ? "已加载 diff" : "加载 diff"}
        </button>
        {loadErr && <span className="muted small">{loadErr}</span>}
      </div>
      {files && files.length === 0 && <p className="muted">该 PR 无文件变更。</p>}
      {files?.map((f) => (
        <details key={f.path} open={files.length <= 3} style={{ marginBottom: 8 }}>
          <summary>
            <code>{f.path}</code>{" "}
            {f.new_file && <span className="badge ok">新增</span>}{" "}
            {f.deleted_file && <span className="badge bad">删除</span>}{" "}
            {f.renamed_file && <span className="badge warn">改名</span>}
          </summary>
          <pre className="diff">
            {f.diff.split("\n").map((line, i) => (
              <div
                key={i}
                className={line.startsWith("+") ? "add" : line.startsWith("-") ? "del" : "meta"}
              >
                {line || " "}
              </div>
            ))}
          </pre>
        </details>
      ))}
    </div>
  );
}
