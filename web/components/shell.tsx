"use client";

// 登录后的统一外壳：侧栏导航 + 空间切换 + 退出。守卫在 useMe 里：未登录跳 /login。

import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { useEffect, useState } from "react";
import { get, getWorkspace, isLoggedIn, saveBundle, setWorkspace } from "../lib/api";
import type { Me, Workspace } from "../lib/types";

// useUnread 侧栏未读角标（MISON-17）：轻量 summary 轮询（30s）+ 路由切换即刷新。
// 失败静默归零不打扰正文——角标是旁路信息，收件箱页里的数据才是权威。
function useUnread(active: boolean): number {
  const pathname = usePathname();
  const [n, setN] = useState(0);
  useEffect(() => {
    if (!active) return;
    let stop = false;
    const load = () =>
      get<{ unread_count: number }>("/notifications/summary")
        .then((r) => !stop && setN(r.unread_count || 0))
        .catch(() => {});
    load();
    const t = setInterval(load, 30000);
    return () => {
      stop = true;
      clearInterval(t);
    };
  }, [active, pathname]);
  return n;
}

export function useMe(): { me: Me | null; loading: boolean } {
  const router = useRouter();
  const [me, setMe] = useState<Me | null>(null);
  const [loading, setLoading] = useState(true);
  useEffect(() => {
    if (!isLoggedIn()) {
      router.replace("/login");
      return;
    }
    get<Me>("/auth/me")
      .then((m) => {
        setMe(m);
        if (!getWorkspace() && m.memberships?.length) setWorkspace(m.memberships[0].workspace_id);
      })
      .catch(() => router.replace("/login"))
      .finally(() => setLoading(false));
  }, [router]);
  return { me, loading };
}

export default function Shell({ children }: { children: React.ReactNode }) {
  const { me, loading } = useMe();
  const pathname = usePathname();
  const router = useRouter();
  const [workspaces, setWorkspaces] = useState<Workspace[]>([]);

  useEffect(() => {
    if (!me) return;
    get<{ workspaces: Workspace[] }>("/workspaces")
      .then((r) => setWorkspaces(r.workspaces || []))
      .catch(() => setWorkspaces([]));
  }, [me]);
  const unread = useUnread(!!me && !loading);

  if (loading || !me) {
    return <main className="main"><p className="muted">载入中…</p></main>;
  }
  const nav: { href: string; label: string; badge?: number }[] = [
    { href: "/dashboard", label: "看板" },
    { href: "/issues", label: "需求" },
    { href: "/projects", label: "项目" },
    { href: "/team", label: "数字员工" },
    { href: "/skills", label: "技能库" },
    { href: "/costs", label: "成本" },
    { href: "/notifications", label: "通知", badge: unread },
    { href: "/claims", label: "认领队列" },
    { href: "/integrations", label: "集成" },
  ];
  return (
    <div className="shell">
      <aside className="side">
        <div className="brand">SuperADE</div>
        {nav.map((n) => (
          <Link key={n.href} href={n.href} className={"nav" + (pathname.startsWith(n.href) ? " on" : "")}>
            {n.label}
            {!!n.badge && <span className="nav-badge">{n.badge > 99 ? "99+" : n.badge}</span>}
          </Link>
        ))}
        <div className="foot">
          <label htmlFor="ws">当前空间</label>
          <select
            id="ws"
            value={getWorkspace()}
            onChange={(e) => {
              setWorkspace(e.target.value);
              router.refresh();
            }}
          >
            {(me.memberships || []).map((m) => (
              <option key={m.workspace_id} value={m.workspace_id}>
                {workspaces.find((w) => w.id === m.workspace_id)?.slug || m.workspace_id}（{m.role}）
              </option>
            ))}
          </select>
          <p>{me.user.name || me.user.email}</p>
          <button
            onClick={async () => {
              saveBundle(null);
              router.replace("/login");
            }}
          >
            退出登录
          </button>
        </div>
      </aside>
      <main className="main">{children}</main>
    </div>
  );
}
