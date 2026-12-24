"use client";

// 登录页 = 首启双态：还没有账号时走 bootstrap（建 owner + 首空间），
// 否则走 login；带 ?invite=<token> 时走邀请接受（SPEC-P1-01 §3 新人引导最小版）。

import { useRouter, useSearchParams } from "next/navigation";
import { Suspense, useEffect, useState } from "react";
import { post, saveBundle, setWorkspace } from "../../lib/api";
import type { Bundle, Workspace } from "../../lib/types";

type Mode = "login" | "bootstrap" | "invite";

interface AuthResp {
  user: { id: string };
  bundle: Bundle;
  workspace?: Workspace;
}

function Inner() {
  const router = useRouter();
  const params = useSearchParams();
  const invite = params.get("invite") || "";
  const [mode, setMode] = useState<Mode>(invite ? "invite" : "login");
  const [email, setEmail] = useState("");
  const [name, setName] = useState("");
  const [pw, setPw] = useState("");
  const [slug, setSlug] = useState("personal");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");

  useEffect(() => {
    if (invite) setMode("invite");
  }, [invite]);

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setErr("");
    try {
      let r: AuthResp;
      if (mode === "bootstrap") {
        r = await post<AuthResp>("/auth/bootstrap", {
          email, name: name || email.split("@")[0], password: pw,
          workspace_slug: slug, workspace_name: slug,
        });
      } else if (mode === "invite") {
        r = await post<AuthResp>(`/invitations/${invite}/accept`, { email, name, password: pw });
      } else {
        r = await post<AuthResp>("/auth/login", { email, password: pw });
      }
      saveBundle(r.bundle);
      const ws = r.workspace?.id;
      if (ws) setWorkspace(ws);
      router.replace("/dashboard");
    } catch (e2) {
      const msg = e2 instanceof Error ? e2.message : String(e2);
      if (mode === "login" && /invalid credentials|unauthenticated/i.test(msg)) {
        setErr("账号或密码不对。首次使用？切到「初始化」建 owner。");
      } else {
        setErr(msg);
      }
    } finally {
      setBusy(false);
    }
  }

  return (
    <main className="main" style={{ maxWidth: 480, paddingTop: 70 }}>
      <h1>SuperADE</h1>
      <p className="muted">AI 数字员工研发协作环境。需求即 issue，产出带证据，合并由人定。</p>
      <div className="toolbar">
        {invite === "" && (
          <>
            <button className={mode === "login" ? "primary" : ""} onClick={() => setMode("login")}>登录</button>
            <button className={mode === "bootstrap" ? "primary" : ""} onClick={() => setMode("bootstrap")}>初始化</button>
          </>
        )}
        {invite !== "" && <span className="badge accent">接受邀请</span>}
      </div>
      <form onSubmit={submit} className="card">
        {mode === "bootstrap" && (
          <>
            <label>工作空间 slug</label>
            <input value={slug} onChange={(e) => setSlug(e.target.value)} required minLength={3} />
          </>
        )}
        <label>邮箱</label>
        <input type="email" value={email} onChange={(e) => setEmail(e.target.value)} required />
        {mode !== "login" && (
          <>
            <label>姓名</label>
            <input value={name} onChange={(e) => setName(e.target.value)} />
          </>
        )}
        <label>密码（至少 12 位）</label>
        <input type="password" value={pw} onChange={(e) => setPw(e.target.value)} required minLength={12} />
        <div style={{ marginTop: 16 }}>
          <button className="primary" disabled={busy}>
            {busy ? "处理中…" : mode === "bootstrap" ? "创建 owner 并进入" : mode === "invite" ? "接受邀请" : "登录"}
          </button>
        </div>
        {err && <div className="error-box">{err}</div>}
      </form>
    </main>
  );
}

export default function LoginPage() {
  return (
    <Suspense fallback={<main className="main"><p className="muted">载入中…</p></main>}>
      <Inner />
    </Suspense>
  );
}
