"use client";

// MISON-17 收件箱：事件驱动站内通知的列表、已读与按类型静音。
// 每行直读服务端投递时冻结的 ref 快照（issue/run/reason），不再回查业务表——
// 点标题跳需求，点 run 跳回放。静音开关写 user_notify_pref（kind 粒度 + '*' 通配），
// 只影响后续投递，历史行不动。

import Link from "next/link";
import { useCallback, useEffect, useState } from "react";
import Shell from "../../components/shell";
import { get, post, put } from "../../lib/api";
import type { NotificationItem, NotifyKind, NotifyPref } from "../../lib/types";

const KIND_LABEL: Record<NotifyKind, { text: string; tone: string }> = {
  review: { text: "待评审", tone: "warn" },
  rejected: { text: "已打回", tone: "bad" },
  blocked: { text: "已阻塞", tone: "bad" },
  merged: { text: "已合并", tone: "ok" },
  budget_warn: { text: "预算预警", tone: "warn" },
  budget_over: { text: "预算超限", tone: "bad" },
};
const KIND_LABEL_FALLBACK = { text: "通知", tone: "info" };

const MUTE_KINDS: { kind: string; label: string }[] = [
  { kind: "*", label: "全部静音（通配）" },
  { kind: "review", label: "待评审" },
  { kind: "rejected", label: "评审打回" },
  { kind: "blocked", label: "运行阻塞" },
  { kind: "merged", label: "合并完成" },
  { kind: "budget_warn", label: "预算预警" },
  { kind: "budget_over", label: "预算超限" },
];

function fmtTime(iso?: string): string {
  if (!iso) return "";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
}

export default function InboxPage() {
  const [rows, setRows] = useState<NotificationItem[]>([]);
  const [unread, setUnread] = useState(0);
  const [onlyUnread, setOnlyUnread] = useState(false);
  const [prefs, setPrefs] = useState<NotifyPref[]>([]);
  const [err, setErr] = useState("");
  const [note, setNote] = useState("");

  const load = useCallback(() => {
    get<{ items: NotificationItem[]; unread_count: number }>("/notifications" + (onlyUnread ? "?unread=true" : ""))
      .then((r) => {
        setRows(r.items || []);
        setUnread(r.unread_count || 0);
      })
      .catch((e) => setErr(String(e?.message || e)));
  }, [onlyUnread]);

  useEffect(() => {
    load();
  }, [load]);
  useEffect(() => {
    get<{ prefs: NotifyPref[] }>("/notifications/prefs")
      .then((r) => setPrefs(r.prefs || []))
      .catch(() => setPrefs([]));
  }, []);

  function enabledFor(kind: string): boolean {
    const exact = prefs.find((p) => p.kind === kind && p.channel === "inapp");
    if (exact) return exact.enabled;
    if (kind !== "*") {
      const wildcard = prefs.find((p) => p.kind === "*" && p.channel === "inapp");
      if (wildcard) return wildcard.enabled;
    }
    return true;
  }

  async function markRead(n: NotificationItem) {
    try {
      await post(`/notifications/${n.id}/read`);
      setNote("");
      load();
    } catch (e) {
      setErr(String((e as Error)?.message || e));
    }
  }

  async function readAll() {
    try {
      const r = await post<{ updated: number }>("/notifications/read-all");
      setNote(`已全部标记为已读（${r.updated} 条）`);
      setErr("");
      load();
    } catch (e) {
      setErr(String((e as Error)?.message || e));
    }
  }

  async function setMuted(kind: string, enabled: boolean) {
    try {
      const row = await put<NotifyPref>("/notifications/prefs", { kind, enabled });
      setPrefs((ps) => [...ps.filter((p) => !(p.kind === row.kind && p.channel === row.channel)), row]);
      setErr("");
    } catch (e) {
      setErr(String((e as Error)?.message || e));
    }
  }

  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>通知</h1>
        <span className="muted">未读 {unread}</span>
        <span className="spacer" />
        <label style={{ display: "flex", alignItems: "center", gap: 6 }}>
          <input type="checkbox" checked={onlyUnread} onChange={(e) => setOnlyUnread(e.target.checked)} />
          只看未读
        </label>
        <button onClick={readAll} disabled={unread === 0}>
          全部已读
        </button>
      </div>
      {err && <div className="error-box">{err}</div>}
      {note && <div className="notice">{note}</div>}

      <section className="card">
        <table>
          <thead>
            <tr>
              <th>事件</th>
              <th>需求</th>
              <th>详情</th>
              <th>时间</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows.map((n) => {
              const lab = KIND_LABEL[n.kind] || KIND_LABEL_FALLBACK;
              return (
                <tr key={n.id}>
                  <td>
                    {!n.read && <span className="inbox-unread-dot" title="未读" />}
                    <span className={`badge ${lab.tone}`}>{lab.text}</span>
                  </td>
                  <td>
                    {n.ref?.issue_id ? (
                      <Link href={`/issues/${n.ref.issue_id}`}>
                        #{n.ref.issue_number} {n.ref.issue_title}
                      </Link>
                    ) : (
                      <span className="muted">-</span>
                    )}
                  </td>
                  <td className="inbox-reason">
                    {n.ref?.run_id && (
                      <>
                        <Link href={`/runs/${n.ref.run_id}`}>运行回放</Link>
                        {" "}
                      </>
                    )}
                    {n.ref?.reason || ""}
                  </td>
                  <td className="muted">{fmtTime(n.created_at)}</td>
                  <td>
                    {!n.read && (
                      <button onClick={() => markRead(n)} className="btn">
                        标已读
                      </button>
                    )}
                  </td>
                </tr>
              );
            })}
            {rows.length === 0 && (
              <tr>
                <td colSpan={5} className="muted">
                  {onlyUnread ? "没有未读通知。" : "还没有收到站内通知：run 进评审、被打回、阻塞或合并完成时会投到这里。"}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </section>

      <section className="card">
        <h2>静音设置</h2>
        <p className="muted">按类型关闭站内通知；只影响之后的投递，历史仍在收件箱。</p>
        {MUTE_KINDS.map((k) => (
          <div className="pref-row" key={k.kind}>
            <span>{k.label}</span>
            <span className="spacer" />
            <label style={{ display: "flex", alignItems: "center", gap: 6 }}>
              <input
                type="checkbox"
                checked={enabledFor(k.kind)}
                onChange={(e) => setMuted(k.kind, e.target.checked)}
              />
              接收
            </label>
          </div>
        ))}
      </section>
    </Shell>
  );
}
