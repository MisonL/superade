"use client";

// 建需求（结构化验收 + DoR）：验收标准是清单文本（每行一条 - [ ]），
// DoR 模板来自服务端 GET /templates/dor（MISON-19，替换 MISON-12 前端硬编码）；
// 「无（自己写）」是本地空选项，不依赖服务端内容。ci_mode 默认 ci，无流水线仓库显式选 none。

import { useRouter } from "next/navigation";
import { useEffect, useState } from "react";
import Shell from "../../../components/shell";
import { get, post } from "../../../lib/api";
import type { AgentInfo, DORTemplate, Project } from "../../../lib/types";

// NONE 是纯 UI 哨兵（"不套模板，验收自己写"），不对应任何服务端模板 id。
const NONE = "__none__";

export default function NewIssuePage() {
  const router = useRouter();
  const [projects, setProjects] = useState<Project[]>([]);
  const [agents, setAgents] = useState<AgentInfo[]>([]);
  const [templates, setTemplates] = useState<DORTemplate[]>([]);
  const [title, setTitle] = useState("");
  const [desc, setDesc] = useState("");
  const [acceptance, setAcceptance] = useState("");
  const [template, setTemplate] = useState(NONE);
  const [ciMode, setCiMode] = useState("ci");
  const [priority, setPriority] = useState("medium");
  const [project, setProject] = useState("");
  const [agent, setAgent] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState("");
  const [warn, setWarn] = useState("");

  useEffect(() => {
    get<{ items: Project[] }>("/projects").then((r) => setProjects(r.items || [])).catch(() => {});
    get<{ items: AgentInfo[] }>("/agents").then((r) => setAgents(r.items || [])).catch(() => {});
    // 模板拉取失败不阻断建单：保持"自己写"即可（服务端仍是模板唯一数据源，这里只是兜底路径）。
    get<{ items: DORTemplate[] }>("/templates/dor")
      .then((r) => {
        const items = r.items || [];
        setTemplates(items);
        if (items.length > 0) {
          setTemplate(items[0].id);
          setAcceptance(items[0].acceptance);
        }
      })
      .catch(() => {});
  }, []);

  function onTemplateChange(id: string) {
    setTemplate(id);
    setAcceptance(id === NONE ? "" : templates.find((t) => t.id === id)?.acceptance ?? "");
  }

  async function submit(e: React.FormEvent) {
    e.preventDefault();
    setBusy(true);
    setErr("");
    setWarn("");
    try {
      const iss = await post<{ id: string; number: number }>("/issues", {
        title, description: desc, acceptance, ci_mode: ciMode, priority,
        project_id: project || undefined,
        assignee_type: agent ? "agent" : undefined,
        assignee_id: agent || undefined,
        source: "manual",
      });
      router.replace(`/issues/${iss.id}`);
    } catch (e2) {
      setErr(e2 instanceof Error ? e2.message : String(e2));
      setBusy(false);
    }
  }

  return (
    <Shell>
      <h1>新建需求</h1>
      <form onSubmit={submit} className="card">
        <label>标题</label>
        <input value={title} onChange={(e) => setTitle(e.target.value)} required maxLength={200} />
        <label>背景与目标</label>
        <textarea rows={4} value={desc} onChange={(e) => setDesc(e.target.value)} />
        <div className="row">
          <div>
            <label>DoR 模板</label>
            <select value={template} onChange={(e) => onTemplateChange(e.target.value)}>
              {templates.map((t) => (
                <option key={t.id} value={t.id}>
                  {t.name}
                </option>
              ))}
              <option value={NONE}>无（自己写）</option>
            </select>
          </div>
          <div>
            <label>优先级</label>
            <select value={priority} onChange={(e) => setPriority(e.target.value)}>
              <option value="urgent">紧急</option>
              <option value="high">高</option>
              <option value="medium">中</option>
              <option value="low">低</option>
            </select>
          </div>
          <div>
            <label>ci_mode</label>
            <select value={ciMode} onChange={(e) => setCiMode(e.target.value)}>
              <option value="ci">有流水线（CI 为唯一可信源）</option>
              <option value="none">无流水线（隔离跑测试 + 强制人审）</option>
            </select>
          </div>
        </div>
        <label>验收标准（每行一条，agent 与评审人共用）</label>
        <textarea rows={5} value={acceptance} onChange={(e) => setAcceptance(e.target.value)} />
        <div className="row">
          <div>
            <label>项目</label>
            <select value={project} onChange={(e) => setProject(e.target.value)}>
              <option value="">不关联</option>
              {projects.map((p) => (
                <option key={p.id} value={p.id}>
                  {p.name}
                </option>
              ))}
            </select>
          </div>
          <div>
            <label>创建后立即指派（可选，起 run）</label>
            <select value={agent} onChange={(e) => setAgent(e.target.value)}>
              <option value="">先不指派</option>
              {agents.map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name}
                  {a.runtime_online ? "" : "（runtime 不在线，将挂起）"}
                </option>
              ))}
            </select>
          </div>
        </div>
        {agent && agents.find((a) => a.id === agent) && !agents.find((a) => a.id === agent)!.runtime_online && (
          <div className="notice">该 agent 尚无在线 runtime：run 会入队等待，daemon 上线后自动开跑。</div>
        )}
        <div style={{ marginTop: 14 }}>
          <button className="primary" disabled={busy}>
            {busy ? "创建中…" : "创建需求"}
          </button>
        </div>
        {err && <div className="error-box">{err}</div>}
        {warn && <div className="notice">{warn}</div>}
      </form>
    </Shell>
  );
}
