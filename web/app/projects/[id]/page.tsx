"use client";

// 项目详情（MISON-29）：私有项目 RBAC 的 Web 落点——成员管理与仓库绑定，
// 对接 GET|POST|PATCH|DELETE /projects/{id}/members、GET|POST|DELETE
// /projects/{id}/repos。写操作仅 workspace owner/admin（服务端 Gate 强制，
// 这里同步隐藏按钮）；非成员读私有项目按不存在处理（与后端 404 口径一致）。

import Link from "next/link";
import { useParams } from "next/navigation";
import { useCallback, useEffect, useState } from "react";
import Shell from "../../../components/shell";
import { del, get, patch, post } from "../../../lib/api";
import type { AgentInfo, Project, ProjectMember, ProjectRepo, WorkspaceMember } from "../../../lib/types";

export default function ProjectDetailPage() {
  const { id } = useParams<{ id: string }>();
  const [project, setProject] = useState<Project | null>(null);
  const [members, setMembers] = useState<ProjectMember[]>([]);
  const [repos, setRepos] = useState<ProjectRepo[]>([]);
  const [wsUsers, setWsUsers] = useState<WorkspaceMember[]>([]);
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [role, setRole] = useState("");
  const [notFound, setNotFound] = useState(false);
  const [err, setErr] = useState("");
  const [ok, setOk] = useState("");

  // 加成员表单。
  const [memberType, setMemberType] = useState("user");
  const [memberId, setMemberId] = useState("");
  const [memberRole, setMemberRole] = useState("member");
  // 绑仓库表单（repo 行由 daemon/webhook 侧维护，这里只填已存在的 repo id）。
  const [repoId, setRepoId] = useState("");

  const load = useCallback(() => {
    setNotFound(false);
    get<Project>(`/projects/${id}`)
      .then((p) => {
        setProject(p);
        get<{ items: ProjectMember[] }>(`/projects/${id}/members`).then((r) => setMembers(r.items || [])).catch(() => {});
        get<{ items: ProjectRepo[] }>(`/projects/${id}/repos`).then((r) => setRepos(r.items || [])).catch(() => {});
      })
      .catch((e) => {
        if (e?.status === 404 || e?.code === "not_found") setNotFound(true);
        else setErr(String(e?.message || e));
      });
  }, [id]);

  // 候选清单与身份：空间成员/数字员工按后端校验口径拉取；角色决定写操作可见性。
  useEffect(() => {
    load();
  }, [load]);

  useEffect(() => {
    if (!project) return;
    get<{ role?: string; workspace?: string }>("/auth/me").then((m) => {
      setRole(m.role || "");
      const ws = m.workspace;
      if (ws) get<{ members: WorkspaceMember[] }>(`/workspaces/${ws}/members`).then((r) => setWsUsers(r.members || [])).catch(() => {});
    }).catch(() => {});
    get<{ items: AgentInfo[] }>("/agents").then((r) => setAgents(r.items || [])).catch(() => {});
  }, [project]);

  const isAdmin = role === "owner" || role === "admin";

  function showErr(e: unknown) {
    setErr(e instanceof Error ? e.message : String(e));
  }
  async function act(fn: () => Promise<void>, msg: string) {
    setErr("");
    setOk("");
    try {
      await fn();
      setOk(msg);
      load();
    } catch (e) {
      showErr(e);
    }
  }

  const nameOf = (m: ProjectMember) => {
    if (m.member_type === "user") {
      const u = wsUsers.find((x) => x.user_id === m.member_id);
      return u ? u.name || u.email : m.member_id;
    }
    const a = agents.find((x) => x.id === m.member_id);
    return a ? a.name : m.member_id;
  };
  const candidates = memberType === "user"
    ? wsUsers.map((u) => ({ id: u.user_id, label: `${u.name || u.email}（${u.role}）` }))
    : agents.map((a) => ({ id: a.id, label: a.name }));

  if (notFound) {
    return (
      <Shell>
        <h1>项目不可见</h1>
        <p className="muted">项目不存在，或它是私有项目且你还不是成员。私有项目对非成员按不存在处理。</p>
        <Link href="/projects">返回项目列表</Link>
      </Shell>
    );
  }
  if (!project) {
    return (
      <Shell>
        <p className="muted">载入中…</p>
        {err && <div className="error-box">{err}</div>}
      </Shell>
    );
  }

  return (
    <Shell>
      <div className="toolbar">
        <h1 style={{ margin: 0 }}>{project.name}</h1>
        <span className={"badge " + (project.visibility === "private" ? "warn" : "accent")}>
          {project.visibility === "private" ? "私有项目" : "空间可见"}
        </span>
        <span className="spacer" />
        <Link href={`/issues?project=${project.id}`}>查看需求</Link>
        <Link href="/projects" className="muted">返回列表</Link>
      </div>
      {ok && <div className="notice">{ok}</div>}
      {err && <div className="error-box">{err}</div>}

      <section className="card">
        <div className="kv">
          <span>slug</span><b className="muted">{project.slug}</b>
          <span>项目 ID</span><b className="muted small">{project.id}</b>
          <span>创建时间</span>
          <b className="muted">{project.created_at ? new Date(project.created_at).toLocaleString() : "-"}</b>
        </div>
        {project.visibility === "private" && (
          <p className="muted small">
            私有项目：只有下列成员能读它的需求、run 与成本；workspace owner/admin 作为治理例外可见全部。
          </p>
        )}
      </section>

      <section className="card">
        <h2 style={{ fontSize: 17 }}>成员</h2>
        <table>
          <thead><tr><th>成员</th><th>类型</th><th>角色</th>{isAdmin && <th>操作</th>}</tr></thead>
          <tbody>
            {members.map((m) => (
              <tr key={m.member_type + ":" + m.member_id}>
                <td>{nameOf(m)}</td>
                <td className="muted">{m.member_type}</td>
                <td>
                  {isAdmin ? (
                    <select
                      value={m.role}
                      onChange={(e) => act(async () => {
                        await patch(`/projects/${project.id}/members/${m.member_type}/${m.member_id}`, { role: e.target.value });
                      }, `已把 ${nameOf(m)} 的角色改为 ${e.target.value}`)}
                    >
                      <option value="owner">owner</option>
                      <option value="member">member</option>
                      <option value="readonly">readonly</option>
                    </select>
                  ) : (
                    m.role
                  )}
                </td>
                {isAdmin && (
                  <td>
                    <button
                      onClick={() => act(async () => {
                        await del(`/projects/${project.id}/members/${m.member_type}/${m.member_id}`);
                      }, `已移除成员 ${nameOf(m)}`)}
                    >
                      移除
                    </button>
                  </td>
                )}
              </tr>
            ))}
            {members.length === 0 && (
              <tr><td colSpan={isAdmin ? 4 : 3} className="muted">还没有成员，非成员看不到这个私有项目。</td></tr>
            )}
          </tbody>
        </table>
        {isAdmin && (
          <div className="toolbar" style={{ marginTop: 12 }}>
            <select value={memberType} style={{ width: 140 }} onChange={(e) => { setMemberType(e.target.value); setMemberId(""); }}>
              <option value="user">空间成员</option>
              <option value="agent">数字员工</option>
            </select>
            <select value={memberId} style={{ flex: 1, minWidth: 200 }} onChange={(e) => setMemberId(e.target.value)}>
              <option value="">选择{memberType === "user" ? "成员" : " agent"}…</option>
              {candidates.map((c) => (
                <option key={c.id} value={c.id}>{c.label}</option>
              ))}
            </select>
            <select value={memberRole} style={{ width: 130 }} onChange={(e) => setMemberRole(e.target.value)}>
              <option value="member">member</option>
              <option value="owner">owner</option>
              <option value="readonly">readonly</option>
            </select>
            <button
              className="primary"
              disabled={!memberId}
              onClick={() => act(async () => {
                await post(`/projects/${project.id}/members`, { member_type: memberType, member_id: memberId, role: memberRole });
                setMemberId("");
              }, "已添加成员")}
            >
              添加成员
            </button>
          </div>
        )}
        {!isAdmin && (
          <p className="muted small">成员管理仅 workspace owner/admin 可操作。</p>
        )}
      </section>

      <section className="card">
        <h2 style={{ fontSize: 17 }}>绑定仓库</h2>
        <table>
          <thead><tr><th>仓库</th><th>托管</th><th>默认分支</th>{isAdmin && <th>操作</th>}</tr></thead>
          <tbody>
            {repos.map((rp) => (
              <tr key={rp.id}>
                <td>
                  <span title={rp.clone_url}>{rp.external_id || rp.id}</span>
                </td>
                <td className="muted">{rp.host_kind}</td>
                <td className="muted">{rp.default_branch}</td>
                {isAdmin && (
                  <td>
                    <button
                      onClick={() => act(async () => {
                        await del(`/projects/${project.id}/repos/${rp.id}`);
                      }, "已解绑仓库")}
                    >
                      解绑
                    </button>
                  </td>
                )}
              </tr>
            ))}
            {repos.length === 0 && (
              <tr><td colSpan={isAdmin ? 4 : 3} className="muted">未绑定仓库。绑定后 run 只允许涉及白名单内的仓库。</td></tr>
            )}
          </tbody>
        </table>
        {isAdmin && (
          <div className="toolbar" style={{ marginTop: 12 }}>
            <input
              value={repoId}
              style={{ flex: 1, minWidth: 220 }}
              onChange={(e) => setRepoId(e.target.value)}
              placeholder="repo id（空间内已存在的仓库）"
            />
            <button
              className="primary"
              disabled={!repoId.trim()}
              onClick={() => act(async () => {
                await post(`/projects/${project.id}/repos`, { repo_id: repoId.trim() });
                setRepoId("");
              }, "已绑定仓库")}
            >
              绑定
            </button>
          </div>
        )}
      </section>
    </Shell>
  );
}
