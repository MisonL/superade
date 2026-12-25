"use client";

// MISON-36 集成页（首个版本，M3-E 只交付了配置端点）：飞书应用的接入配置、
// 连通性自检与「发送测试消息」。
// 凭据边界：app_secret 只写不读——表单留空表示沿用既有密钥，接口回显（GET 视图）
// 永不含密钥，只给 secret_configured 状态；测试消息发到「本人」绑定的飞书身份，
// 未绑定会显式报错并指到认领队列。非管理员只读得到状态（写操作服务端 403）。

import { useCallback, useEffect, useState } from "react";
import Shell from "../../components/shell";
import { get, post, put } from "../../lib/api";
import type { FeishuIntegrationView, Project } from "../../lib/types";

const STATUS_LABEL: Record<string, { text: string; tone: string }> = {
  active: { text: "已激活", tone: "ok" },
  unverified: { text: "未验证", tone: "warn" },
  disabled: { text: "已禁用", tone: "info" },
};
const STATUS_FALLBACK = { text: "未配置", tone: "info" };

interface BindingDraft {
  chat_id: string;
  project_id: string;
}

export default function IntegrationsPage() {
  const [view, setView] = useState<FeishuIntegrationView | null>(null);
  const [projects, setProjects] = useState<Project[]>([]);
  const [appId, setAppId] = useState("");
  const [appSecret, setAppSecret] = useState("");
  const [bindings, setBindings] = useState<BindingDraft[]>([]);
  const [eventKinds, setEventKinds] = useState("");
  const [err, setErr] = useState("");
  const [note, setNote] = useState("");
  const [busy, setBusy] = useState(false);
  const [notFound, setNotFound] = useState(false);
  const [forbidden, setForbidden] = useState(false);

  const load = useCallback(() => {
    get<FeishuIntegrationView>("/integrations/feishu")
      .then((v) => {
        setView(v);
        setNotFound(false);
        setForbidden(false);
        setAppId(v.app_id || "");
        setAppSecret("");
        setBindings((v.chat_bindings || []).map((b) => ({ chat_id: b.chat_id, project_id: b.project_id || "" })));
        setEventKinds((v.event_kinds || []).join(","));
      })
      .catch((e) => {
        const err = e as { status?: number };
        if (err?.status === 404) setNotFound(true);
        if (err?.status === 403) setForbidden(true);
        setErr("");
      });
    get<{ items: Project[] }>("/projects")
      .then((r) => setProjects(r.items || []))
      .catch(() => setProjects([]));
  }, []);

  useEffect(load, [load]);

  function projectName(id: string): string {
    const p = projects.find((x) => x.id === id);
    return p ? p.name : id;
  }

  async function save(e: React.FormEvent) {
    e.preventDefault();
    if (busy) return;
    setBusy(true);
    setErr("");
    setNote("");
    try {
      const kinds = eventKinds.split(",").map((s) => s.trim()).filter(Boolean);
      const v = await put<FeishuIntegrationView>("/integrations/feishu", {
        app_id: appId,
        app_secret: appSecret,
        chat_bindings: bindings.filter((b) => b.chat_id.trim()).map((b) => ({
          chat_id: b.chat_id.trim(),
          project_id: b.project_id || undefined,
        })),
        event_kinds: kinds,
      });
      setView(v);
      setAppId(v.app_id);
      setAppSecret("");
      setNotFound(false);
      setNote("已保存。改动密钥后需重新「连通性自检」才会恢复激活。");
    } catch (e2) {
      setErr(String((e2 as Error)?.message || e2));
    } finally {
      setBusy(false);
    }
  }

  async function verify() {
    if (busy) return;
    setBusy(true);
    setErr("");
    setNote("");
    try {
      const r = await post<Record<string, unknown>>("/integrations/feishu/verify");
      setNote(`自检通过：token / 长连接均可用${r.bot_name ? `，机器人「${String(r.bot_name)}」` : ""}。`);
      load();
    } catch (e2) {
      setErr(String((e2 as Error)?.message || e2));
    } finally {
      setBusy(false);
    }
  }

  async function testMessage() {
    if (busy) return;
    setBusy(true);
    setErr("");
    setNote("");
    try {
      await post<{ ok: boolean; message_id: string }>("/integrations/feishu/test-message");
      setNote("测试消息已发到你的飞书（私聊）。没收到？确认在飞书里能找到本应用的机器人。");
    } catch (e2) {
      setErr(String((e2 as Error)?.message || e2));
    } finally {
      setBusy(false);
    }
  }

  const status = view ? STATUS_LABEL[view.status] || STATUS_FALLBACK : STATUS_FALLBACK;

  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>集成</h1>
        <span className="muted">飞书：群内派活、关键节点回推（出站走长连接，内网部署只需出网）</span>
      </div>
      {err && <div className="error-box">{err}</div>}
      {note && <div className="notice">{note}</div>}
      {forbidden && (
        <div className="notice">仅空间管理员可以配置飞书集成；成员侧的「飞书提醒」开关在通知页。</div>
      )}
      {notFound && !view && !forbidden && (
        <div className="notice">尚未配置飞书集成：填写下方表单保存即可。成员侧的「飞书提醒」开关在通知页。</div>
      )}

      <section className="card">
        <h2 style={{ marginTop: 0 }}>飞书应用</h2>
        <p className="muted">
          状态：<span className={`badge ${status.tone}`}>{status.text}</span>
          {view?.verified_at && <> · 上次自检 {new Date(view.verified_at).toLocaleString()}</>}
          {view && <> · 密钥 {view.secret_configured ? "已配置" : "未配置"}</>}
          {view?.bot_name && <> · 机器人 {view.bot_name}</>}
        </p>
        <form onSubmit={save} className="grid">
          <div>
            <label htmlFor="fs-app">App ID</label>
            <input
              id="fs-app"
              value={appId}
              onChange={(e) => setAppId(e.target.value)}
              placeholder="cli_…"
              required
            />
          </div>
          <div>
            <label htmlFor="fs-secret">App Secret{view?.secret_configured ? "（留空沿用现值）" : ""}</label>
            <input
              id="fs-secret"
              type="password"
              value={appSecret}
              onChange={(e) => setAppSecret(e.target.value)}
              placeholder={view?.secret_configured ? "••••••（不修改则留空）" : "应用密钥"}
              autoComplete="new-password"
            />
          </div>
          <div>
            <label htmlFor="fs-kinds">事件类型（逗号分隔，留空 = im.message.receive_v1）</label>
            <input
              id="fs-kinds"
              value={eventKinds}
              onChange={(e) => setEventKinds(e.target.value)}
              placeholder="im.message.receive_v1"
            />
          </div>
          <div>
            <label>群绑定（chat_id → 项目；已绑定群里 @机器人 的文本消息会建需求并回推进群）</label>
            {bindings.map((b, i) => (
              <div key={i} style={{ display: "flex", gap: 8, marginBottom: 6 }}>
                <input
                  style={{ flex: 1 }}
                  value={b.chat_id}
                  onChange={(e) =>
                    setBindings((xs) => xs.map((x, j) => (j === i ? { ...x, chat_id: e.target.value } : x)))
                  }
                  placeholder="oc_…（群 chat_id）"
                />
                <select
                  value={b.project_id}
                  onChange={(e) =>
                    setBindings((xs) => xs.map((x, j) => (j === i ? { ...x, project_id: e.target.value } : x)))
                  }
                >
                  <option value="">默认（不挂项目）</option>
                  {projects.map((p) => (
                    <option key={p.id} value={p.id}>
                      {p.name}
                    </option>
                  ))}
                </select>
                <button type="button" onClick={() => setBindings((xs) => xs.filter((_, j) => j !== i))}>
                  删
                </button>
              </div>
            ))}
            <button type="button" onClick={() => setBindings((xs) => [...xs, { chat_id: "", project_id: "" }])}>
              加一行
            </button>
          </div>
          <div style={{ display: "flex", gap: 8, flexWrap: "wrap" }}>
            <button className="primary" type="submit" disabled={busy}>
              保存配置
            </button>
            <button type="button" onClick={verify} disabled={busy || !view}>
              连通性自检
            </button>
            <button type="button" onClick={testMessage} disabled={busy || view?.status !== "active"}>
              发送测试消息
            </button>
          </div>
        </form>
        {view && view.chat_bindings.length > 0 && (
          <p className="muted small">
            生效绑定：{view.chat_bindings.map((b) => `${b.chat_id} → ${b.project_id ? projectName(b.project_id) : "默认"}`).join("；")}
          </p>
        )}
      </section>
    </Shell>
  );
}
