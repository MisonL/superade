// 后端 JSON 视图的 TS 投影（与 internal/handler/views.go 对齐；契约以 SPEC-P1-03 为准）。

export interface User { id: string; email: string; name: string }
export interface Bundle { access_token: string; refresh_token: string }
export interface Membership { workspace_id: string; role: string }
export interface Me {
  user: User; actor_type: string; memberships: Membership[];
  workspace?: string; role?: string;
}
export interface Workspace { id: string; slug: string; display_name: string }
export interface Project {
  id: string; name: string; slug: string; visibility: string; created_at?: string;
}
export interface ProjectMember { member_type: string; member_id: string; role: string }
export interface ProjectRepo {
  id: string; host_kind: string; external_id: string; clone_url: string;
  default_branch: string; created_at?: string;
}
export interface WorkspaceMember { user_id: string; email: string; name: string; role: string }
export interface Issue {
  id: string; number: number; title: string; description: string; status: string;
  assignee_type?: string; assignee_id?: string; project_id?: string; priority?: string;
  acceptance?: string; ci_mode: string; source: string;
  review_requested_at?: string; created_at?: string; updated_at?: string;
}
export interface Comment {
  id: string; issue_id: string; parent_id?: string; author_type: string; author_id: string;
  content: string; intent?: string; mentions?: unknown; created_at?: string;
}
export interface TriggerOutcome {
  id: string; comment_id: string; target_kind: string; target_id: string;
  outcome: string; reason_code?: string; intent?: string;
}
export interface PreviewTarget {
  id: string; kind: string; action: string; outcome?: string; reason_code?: string; note?: string;
}
export interface PreviewConflict { kind: string; id?: string; code: string; message: string }
export interface PreviewResult { targets: PreviewTarget[]; conflicts: PreviewConflict[] }
export interface Candidate { id: string; kind: string; name: string; role?: string }
export interface Run {
  id: string; issue_id: string; agent_id: string; state: string; attempt: number;
  head_sha?: string; ci_mode: string; defer_reason?: string; last_error_code?: string;
  evidence_verified_by?: string; created_at?: string; started_at?: string; ended_at?: string;
  allowed_next?: string[]; lease?: { expires_at?: string; epoch?: number };
}
export interface RunBrief {
  run_id: string; state: string; issue_id: string; issue_number: number; issue_title: string;
  agent_id: string; agent_name?: string; attempt: number; head_sha?: string;
  defer_reason?: string; last_error_code?: string; created_at: string; started_at?: string;
  in_tok: number; out_tok: number; cost_microusd?: number; unknown_cost: boolean;
  // MISON-26：等待行（blocked/deferred/orphaned）的归因与待动作责任人；
  // verified_cost_microusd/cost_check_status 仅在有 final 成本核验时出现。
  block_reason?: string; block_reason_code?: string; action_owner?: ActionOwner;
  verified_cost_microusd?: number; cost_check_status?: string;
}
// MISON-26（M5-I）看板分组扩展。全部为新增可选字段，旧客户端不受影响。
export interface ActionOwner { type: string; id?: string; name?: string }
export interface GroupStat {
  id: string; name: string; runs: number; cost_microusd: number; unknown_cost_runs: number;
}
export interface CodeStat { code: string; runs: number }
export interface ReasonStat {
  reason: string; runs: number; cost_microusd: number; unknown_cost_runs: number;
  codes?: CodeStat[]; owners?: ActionOwner[];
}
export interface BucketGroup {
  total: number; cost_microusd: number; unknown_cost_runs: number;
  by_agent: GroupStat[]; by_member: GroupStat[]; by_reason?: ReasonStat[];
}
export interface DashboardBuckets {
  active: BucketGroup; awaiting_review: BucketGroup; blocked: BucketGroup;
}
export interface DashboardView {
  generated_at: string; active: RunBrief[]; awaiting_review: RunBrief[]; blocked: RunBrief[];
  total_runs: number;
  buckets?: DashboardBuckets;
}
export interface UsageRow {
  id: string; name: string; in_tok: number; out_tok: number;
  cost_microusd: number; has_unknown_cost: boolean;
}
// MISON-18（M5-C）预算视图：spent/state 由服务端按当期口径给出。
export interface BudgetView {
  id: string; scope: "workspace" | "project"; project_id?: string; project_name?: string;
  period: "monthly" | "total"; limit_microusd: number; warn_pct: number; enabled: boolean;
  spent_microusd: number; has_unknown_cost: boolean; state: "normal" | "warn" | "over";
}
export interface PRRef {
  id: string; repo_id: string; number: number; head_sha?: string; url?: string;
  review_state?: string; merged?: boolean; run_id?: string;
  // MISON-39（ADR-019）：验收门分级快照（登记 PR 时服务端判定）。
  gate_class?: "standard" | "critical" | "unknown";
  gate_categories?: string[];
}
export interface DiffFile {
  path: string; diff: string; new_file: boolean; deleted_file: boolean; renamed_file: boolean;
}
export interface AgentInfo {
  id: string; name: string; model?: string; runtime_id?: string; runtime_online: boolean;
}
export interface ReviewDecision {
  id: string; run_id: string; reviewer_id: string; decision: string;
  reason?: string; head_sha?: string; decided_at?: string;
}
export interface TranscriptEvent {
  seq: number;
  // src 区分两条 seq 流（daemon 转录 / server 注入，0004 分区）；kind 是事件类型
  // （历史字段名 type 与服务端 JSON 不一致，MISON-27 改造回放页时一并纠偏）。
  src?: "daemon" | "server";
  kind: string;
  payload?: unknown; created_at?: string;
}

// MISON-27 run 回放（与 internal/service/replay.go 的 ReplayResult 对齐）。
export type ReplayMarker =
  | "steer" | "usage" | "claim" | "transition" | "cancel" | "fail" | "blocked"
  | "rework_queued" | "review_requested" | "merged" | "lease_lost" | "fenced_reject"
  | "override" | "cost_check" | "pr" | "review_approve" | "review_reject"
  | "inquire" | "answered" | "rework" | "gate_review" | "gate_downgrade"
  | "cancel_requested" | "cancel_ack" | "interrupt" | "interrupt_ack" | "truncated"
  | "chunk_incomplete";

export interface ReplayUsageSeg {
  model?: string; provider_id?: string;
  input_tokens: number; output_tokens: number; cache_read_tokens?: number;
  cost_microusd: number; unknown_cost?: boolean;
}
export interface ReplayToolInfo { name?: string; is_error?: boolean }
export interface ReplayChunkInfo {
  index: number; count: number;
  total_bytes: number; kept_bytes: number;
  full_sha256: string; kept_sha256: string;
  truncated: boolean;
}
export interface ReplayItem {
  at: string;
  src: "daemon" | "server" | "audit" | "review" | "context";
  seq?: number; kind: string; marker?: ReplayMarker; attempt: number;
  text?: string; payload?: unknown; reason_code?: string;
  usage?: ReplayUsageSeg; tool?: ReplayToolInfo;
  cumulative_cost_microusd?: number;
  chunk?: ReplayChunkInfo; truncated?: boolean;
}
export interface ReplayAttempt {
  attempt: number; claimed_at?: string; ended_at?: string; events: number;
  usage_in: number; usage_out: number; cost_microusd: number;
  failure_reason_code?: string;
}
export interface ReplayFailure {
  reason_code: string; attempt: number; index: number; src: string; kind: string;
}
export interface ReplayResult {
  run_id: string; issue_id: string; state: string; attempt: number;
  last_error_code?: string;
  timeline: ReplayItem[]; attempts: ReplayAttempt[];
  failure?: ReplayFailure;
  truncated: boolean;
  output_truncated?: boolean;
  context_revision: number; context_available: boolean;
  totals: {
    events: number; markers: number; in_tok: number; out_tok: number;
    cost_microusd: number; unknown_cost: boolean;
  };
}

export interface Runtime {
  id: string; name: string; os?: string; arch?: string; status: string;
  last_heartbeat?: string;
}

// MISON-17 通知与收件箱（与 internal/handler/register_notifications.go 视图对齐）。
export type NotifyKind =
  | "review" | "rejected" | "blocked" | "merged"
  | "budget_warn" | "budget_over";
export interface NotificationRef {
  // MISON-18：预算告警的 ref 没有 issue/run，快照带预算事实（收件箱直读）。
  issue_id?: string; issue_number?: number; issue_title?: string;
  run_id?: string; reason?: string;
  budget_id?: string; scope?: string; project_id?: string; project_name?: string;
  period?: string; period_start?: string; level?: string;
  spent_microusd?: number; limit_microusd?: number; warn_pct?: number;
}
export interface NotificationItem {
  id: string; kind: NotifyKind; read: boolean; ref: NotificationRef; created_at?: string;
}
export interface NotifyPref { channel: string; kind: string; enabled: boolean }

// MISON-36 通知渠道可用性视图（与 GET /api/v1/notifications/channels 对齐）：
// connected=渠道是否接通，mapped=本人是否已绑定该渠道身份。email 本期 connected 恒 false。
export interface NotifyChannel { channel: string; connected: boolean; mapped: boolean }

// MISON-35/36 飞书集成脱敏回显（与 service.FeishuIntegrationView 对齐；永不含 app_secret）。
export interface FeishuBindingView { chat_id: string; project_id?: string }
export interface FeishuIntegrationView {
  provider: string; status: string; verified_at?: string | null;
  app_id: string; bot_name?: string; bot_open_id?: string;
  secret_configured: boolean; chat_bindings: FeishuBindingView[]; event_kinds: string[];
}

// MISON-19 DoR 模板服务端化（与 internal/handler/register_m5f.go dorTemplateView 对齐）：
// 建需求表单改从 GET /templates/dor 读取，替换 MISON-12 的前端硬编码。
export interface DORTemplate {
  id: string; name: string; description: string; acceptance: string;
}

// MISON-32 外部身份待认领队列（与 internal/handler/register_claims.go pendingClaimView 对齐）。
// 注意：接口从不返回 payload 原文（外部不可信内容），页面也没有可展示它的字段。
export interface PendingClaimItem {
  id: string; provider: string; external_user_id: string; status: string;
  created_at?: string; claimed_by?: string; claimed_at?: string;
  inbound_count?: number; first_seen_at?: string; last_seen_at?: string;
}
// MISON-33 Skills 最简集（与 internal/handler/register_skills.go 视图对齐）。
export interface Skill {
  id: string; name: string; description: string; visibility: string; revision: number;
  created_by_type?: string; created_by?: string; created_at?: string; updated_at?: string;
  content?: string; can_edit: boolean; deleted?: boolean;
}
export interface AgentSkillItem { id: string; name: string; revision: number }
