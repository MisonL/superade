"use client";

// 登录后的统一外壳：侧栏导航 + 空间切换 + 退出。守卫在 useMe 里：未登录跳 /login。

import Link from "next/link";
import { usePathname, useRouter } from "next/navigation";
import { useEffect, useState } from "react";
import { get, getWorkspace, isLoggedIn, saveBundle, setWorkspace } from "../lib/api";
import type { Me, Workspace } from "../lib/types";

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

  if (loading || !me) {
    return <main className="main"><p className="muted">载入中…</p></main>;
  }
  const nav = [
    { href: "/dashboard", label: "看板" },
    { href: "/issues", label: "需求" },
    { href: "/projects", label: "项目" },
    { href: "/team", label: "数字员工" },
    { href: "/costs", label: "成本" },
  ];
  return (
    <div className="shell">
      <aside className="side">
        <div className="brand">SuperADE</div>
        {nav.map((n) => (
          <Link key={n.href} href={n.href} className={"nav" + (pathname.startsWith(n.href) ? " on" : "")}>
            {n.label}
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
