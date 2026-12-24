"use client";

// MISON-32 认领队列：未绑定外部身份的挂起来件在这里绑定成员或忽略。
// 管理员看全量并可代他人认领；普通成员只见「待认领 + 与自己相关」的记录，
// 且只能认领给自己——权限以服务端为准，前端只隐藏不可用的入口。
// 来件 payload 原文接口不回传，页面也不展示（外部不可信内容只透出身份键）。

import { Fragment, useCallback, useEffect, useState } from "react";
import Shell, { useMe } from "../../components/shell";
import { get, post } from "../../lib/api";
import type { PendingClaimItem, WorkspaceMember } from "../../lib/types";

const STATUS_LABEL: Record<string, { text: string; tone: string }> = {
  pending: { text: "待认领", tone: "warn" },
  bound: { text: "已绑定", tone: "ok" },
  dropped: { text: "已忽略", tone: "info" },
};
const STATUS_FALLBACK = { text: "未知状态", tone: "info" };
const PROVIDERS = ["feishu", "wecom", "dingtalk", "gitlab", "gitee", "slack"];

function fmtTime(iso?: string): string {
  if (!iso) return "-";
  const d = new Date(iso);
  return Number.isNaN(d.getTime()) ? iso : d.toLocaleString();
}

// 展开的行内操作面板：一次只开一个，绑定选目标成员 + 理由，忽略只填理由。
interface Panel {
  claimId: string;
  mode: "bind" | "dismiss";
}

export default function ClaimsPage() {
  const { me } = useMe();
  const [rows, setRows] = useState<PendingClaimItem[]>([]);
  const [members, setMembers] = useState<WorkspaceMember[]>([]);
  const [status, setStatus] = useState("pending");
  const [provider, setProvider] = useState("");
  const [panel, setPanel] = useState<Panel | null>(null);
  const [target, setTarget] = useState("");
  const [reason, setReason] = useState("");
  const [err, setErr] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);

  const isAdmin = me?.role === "owner" || me?.role === "admin";

  const load = useCallback(() => {
    const q = new URLSearchParams();
    if (status) q.set("status", status);
    if (provider) q.set("provider", provider);
    get<{ items: PendingClaimItem[] }>("/pending-claims?" + q.toString())
      .then((r) => setRows(r.items || []))
      .catch((e) => setErr(String((e as Error)?.message || e)));
  }, [status, provider]);

  useEffect(() => {
    load();
  }, [load]);
  // 成员表既给管理员选人，也给所有人把 claimed_by 渲染成名字。
  useEffect(() => {
    if (!me?.workspace) return;
    get<{ members: WorkspaceMember[] }>(`/workspaces/${me.workspace}/members`)
      .then((r) => setMembers(r.members || []))
      .catch(() => setMembers([]));
  }, [me?.workspace]);

  function memberName(userId?: string): string {
    if (!userId) return "-";
    const m = members.find((x) => x.user_id === userId);
    return m ? m.name || m.email : userId;
  }

  function openBind(claimId: string) {
    setErr("");
    setNote("");
    setReason("");
    setTarget("");
    setPanel({ claimId, mode: "bind" });
  }

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    if (!panel || busy) return;
    setBusy(true);
    setErr("");
    setNote("");
    try {
      if (panel.mode === "bind") {
        if (!target) {
          setErr("请选择要绑定到的成员");
          return;
        }
        const r = await post<{ bound_user_id: string; claim: PendingClaimItem }>(
          `/pending-claims/${panel.claimId}/claim`,
          { user_id: target, reason: reason || undefined },
        );
        setNote(`已把外部身份绑定给 ${memberName(r.bound_user_id)}；该身份的后续来件将正常放行。`);
      } else {
        await post(`/pending-claims/${panel.claimId}/dismiss`, { reason: reason || undefined });
        setNote("已忽略该来件；同一外部身份后续来件仍会挂起，不会放行。");
      }
      setPanel(null);
      load();
    } catch (e2) {
      setErr(String((e2 as Error)?.message || e2));
    } finally {
      setBusy(false);
    }
  }

  async function quickSelfBind(row: PendingClaimItem) {
    // 非管理员只有「认领给自己」一条路；一步提交，不开面板（理由服务端有兜底文案）。
    if (busy || !me) return;
    setBusy(true);
    setErr("");
    setNote("");
    try {
      await post(`/pending-claims/${row.id}/claim`, { user_id: me.user.id });
      setNote("已认领给自己；该外部身份的后续来件将正常放行。");
      load();
    } catch (e2) {
      setErr(String((e2 as Error)?.message || e2));
    } finally {
      setBusy(false);
    }
  }

  const cols = 8;
  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>认领队列</h1>
        <span className="muted">未绑定外部身份的来件会挂起在这里，绑定前不会建需求、不起任务</span>
        <span className="spacer" />
        <label htmlFor="f-provider">来源</label>
        <select id="f-provider" value={provider} onChange={(e) => setProvider(e.target.value)}>
          <option value="">全部</option>
          {PROVIDERS.map((p) => (
            <option key={p} value={p}>
              {p}
            </option>
          ))}
        </select>
        <label htmlFor="f-status">状态</label>
        <select id="f-status" value={status} onChange={(e) => setStatus(e.target.value)}>
          <option value="pending">待认领</option>
          <option value="bound">已绑定</option>
          <option value="dropped">已忽略</option>
          <option value="">全部</option>
        </select>
      </div>
      {err && <div className="error-box">{err}</div>}
      {note && <div className="notice">{note}</div>}
      {!isAdmin && (
        <p className="muted">
          你不是空间管理员：列表只包含待认领的来件和与你相关的记录，认领时只能绑定给自己。
        </p>
      )}

      <section className="card">
        <table>
          <thead>
            <tr>
              <th>来源</th>
              <th>外部身份</th>
              <th>来件</th>
              <th>最近来件</th>
              <th>状态</th>
              <th>认领留痕</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {rows.map((row) => {
              const lab = STATUS_LABEL[row.status] || STATUS_FALLBACK;
              return (
                <Fragment key={row.id}>
                  <tr>
                    <td>{row.provider}</td>
                    <td>{row.external_user_id}</td>
                    <td className="muted small">
                      {row.inbound_count ?? 0} 件 · 首 {fmtTime(row.first_seen_at)}
                    </td>
                    <td className="muted">{fmtTime(row.last_seen_at || row.created_at)}</td>
                    <td>
                      <span className={`badge ${lab.tone}`}>{lab.text}</span>
                    </td>
                    <td className="muted small">
                      {row.claimed_by ? `${memberName(row.claimed_by)} · ${fmtTime(row.claimed_at)}` : "-"}
                    </td>
                    <td>
                      {row.status === "pending" && isAdmin && (
                        <button className="btn" onClick={() => openBind(row.id)}>
                          认领给…
                        </button>
                      )}
                      {row.status === "pending" && isAdmin && (
                        <button
                          className="btn"
                          onClick={() => {
                            setErr("");
                            setNote("");
                            setReason("");
                            setPanel({ claimId: row.id, mode: "dismiss" });
                          }}
                        >
                          忽略
                        </button>
                      )}
                      {row.status === "pending" && !isAdmin && (
                        <button className="btn" onClick={() => quickSelfBind(row)}>
                          认领给自己
                        </button>
                      )}
                    </td>
                  </tr>
                  {panel?.claimId === row.id && (
                    <tr key={row.id + "-panel"}>
                      <td colSpan={cols}>
                        <form onSubmit={submit} className="grid">
                          {panel.mode === "bind" && (
                            <div>
                              <label>绑定给成员</label>
                              <select value={target} onChange={(e) => setTarget(e.target.value)} required>
                                <option value="">请选择…</option>
                                {members.map((m) => (
                                  <option key={m.user_id} value={m.user_id}>
                                    {m.name || m.email}（{m.role}）
                                  </option>
                                ))}
                              </select>
                            </div>
                          )}
                          {panel.mode === "dismiss" && (
                            <div className="muted">
                              忽略表示不处理这条挂起来件；它不会放行该身份，后续来件仍会进入队列。
                            </div>
                          )}
                          <div>
                            <label>理由（进事件脊柱，可空）</label>
                            <input
                              value={reason}
                              onChange={(e) => setReason(e.target.value)}
                              placeholder="如：与本人确认后绑定其飞书账号"
                            />
                          </div>
                          <div style={{ display: "flex", gap: 8 }}>
                            <button className="primary" type="submit" disabled={busy}>
                              {panel.mode === "bind" ? "确认绑定" : "确认忽略"}
                            </button>
                            <button type="button" onClick={() => setPanel(null)}>
                              取消
                            </button>
                          </div>
                        </form>
                      </td>
                    </tr>
                  )}
                </Fragment>
              );
            })}
            {rows.length === 0 && (
              <tr>
                <td colSpan={cols} className="muted">
                  {status === "pending"
                    ? "没有待认领的来件：外部身份都已在册，或还没有人来件。"
                    : "这个过滤条件下没有记录。"}
                </td>
              </tr>
            )}
          </tbody>
        </table>
      </section>
    </Shell>
  );
}
