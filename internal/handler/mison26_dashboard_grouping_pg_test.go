package handler_test

// MISON-26（M5-I）看板三视图分组与阻塞归因的 REST 级验收（真 PG）。
// 钉死：
//   - 三视图各桶 by_agent / by_member 分组自洽（sum == 桶总数），每桶成本小计
//     吃 MISON-23 final 核验值；unknown_cost 行计数量、不折金额；
//   - 阻塞桶 reason 归因（evidence_unverified / inquire_awaiting_human /
//     human_override_pending / unknown）与 run.last_error_code / defer_reason
//     逐条一致，推不出的行单独成 unknown 项；在跑桶只归因 deferred/orphaned；
//   - 待动作责任人（action_owner）：内容类指到 issue 真人，容量类归管理员；
//   - 跨 workspace 不串数据；私有项目收窄沿用 MISON-29 谓词（非成员连分组计数
//     都看不到私有行）；
//   - GET /dashboard/progress 向后兼容：剥掉新增字段后与 golden 逐字节一致，
//     既有字段名/取值/桶归属一字不动。

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
)

// m26Run 是一条 seed run 的行级形态。
type m26Run struct {
	id, issue, agent, state string
	deferReason             string
	lastErr                 string
	evVerifiedBy            string
	createdAt               string // RFC3339 固定值，保证桶内顺序确定
}

type m26Usage struct {
	run         string
	in, out     int64
	cost        *int64
	unknownCost bool
}

type m26Check struct {
	run    string
	status string // cost_verified|cost_mismatch|unknown_cost
	recost *int64
	final  bool
}

func m26Seed(t *testing.T, f *fixture, wsID string, runs []m26Run, usage []m26Usage, checks []m26Check) {
	t.Helper()
	ctx := context.Background()
	for _, r := range runs {
		if _, err := f.pool.Exec(ctx,
			`INSERT INTO run (id, workspace_id, issue_id, agent_id, state, idempotency_key,
			                  defer_reason, last_error_code, evidence_verified_by, created_at)
			 VALUES ($1,$2,$3,$4,$5,$6,NULLIF($7,''),NULLIF($8,''),NULLIF($9,''),$10::timestamptz)`,
			r.id, wsID, r.issue, r.agent, r.state, "idem-"+r.id,
			r.deferReason, r.lastErr, r.evVerifiedBy, r.createdAt); err != nil {
			t.Fatalf("seed run %s: %v", r.id, err)
		}
	}
	for _, u := range usage {
		if _, err := f.pool.Exec(ctx,
			`INSERT INTO run_usage (run_id, model, in_tok, out_tok, cost_microusd, unknown_cost)
			 VALUES ($1,'deepseek-chat',$2,$3,$4,$5)`,
			u.run, u.in, u.out, u.cost, u.unknownCost); err != nil {
			t.Fatalf("seed usage %s: %v", u.run, err)
		}
	}
	for _, c := range checks {
		if _, err := f.pool.Exec(ctx,
			`INSERT INTO run_cost_check (run_id, workspace_id, status, reason_code,
			                             completion_ts, final, recost_microusd)
			 VALUES ($1,$2,$3,'seed','2026-01-05T00:00:00Z',$4,$5)`,
			c.run, wsID, c.status, c.final, c.recost); err != nil {
			t.Fatalf("seed cost check %s: %v", c.run, err)
		}
	}
}

func m26Dashboard(t *testing.T, f *fixture, access, wsID string) map[string]any {
	t.Helper()
	r := f.call("GET", "/api/v1/dashboard/progress", access, wsID, nil)
	f.mustStatus(r, http.StatusOK)
	return r.Data
}

func m26Rows(v any) []map[string]any {
	var rows []map[string]any
	mustDecode(v, &rows)
	return rows
}

func m26Row(t *testing.T, rows []map[string]any, runID string) map[string]any {
	t.Helper()
	for _, r := range rows {
		if r["run_id"] == runID {
			return r
		}
	}
	t.Fatalf("row %s not found in %+v", runID, rows)
	return nil
}

// m26Group 读 buckets.<bucket>.<field> 的分组数组。
func m26Group(t *testing.T, data map[string]any, bucket, field string) []map[string]any {
	t.Helper()
	buckets, ok := data["buckets"].(map[string]any)
	if !ok {
		t.Fatalf("missing buckets in %+v", data)
	}
	b, ok := buckets[bucket].(map[string]any)
	if !ok {
		t.Fatalf("missing bucket %s", bucket)
	}
	var out []map[string]any
	mustDecode(b[field], &out)
	return out
}

func m26GroupSum(t *testing.T, data map[string]any, bucket, field string) int64 {
	t.Helper()
	var sum int64
	for _, g := range m26Group(t, data, bucket, field) {
		sum += jsonNum(g["runs"])
	}
	return sum
}

func m26Bucket(t *testing.T, data map[string]any, bucket string) map[string]any {
	t.Helper()
	buckets, ok := data["buckets"].(map[string]any)
	if !ok {
		t.Fatalf("missing buckets")
	}
	b, ok := buckets[bucket].(map[string]any)
	if !ok {
		t.Fatalf("missing bucket %s", bucket)
	}
	return b
}

func m26Reason(t *testing.T, data map[string]any, bucket, reason string) map[string]any {
	t.Helper()
	for _, rs := range m26Group(t, data, bucket, "by_reason") {
		if rs["reason"] == reason {
			return rs
		}
	}
	t.Fatalf("reason %s missing in %s", reason, bucket)
	return nil
}

func m26Code(t *testing.T, reason map[string]any, code string) int64 {
	t.Helper()
	var codes []map[string]any
	mustDecode(reason["codes"], &codes)
	for _, c := range codes {
		if c["code"] == code {
			return jsonNum(c["runs"])
		}
	}
	return 0
}

func TestMison26DashboardGrouping(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	owner, _, wsID := f.bootstrap("boss@m26.cn", "grpws26")
	memberTok := f.inviteAndLogin(owner, wsID, "dev@m26.cn", "member")
	var memberID string
	if err := f.pool.QueryRow(ctx,
		`SELECT id FROM users WHERE email='dev@m26.cn'`).Scan(&memberID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx,
		`UPDATE users SET name='开发成员' WHERE id=$1`, memberID); err != nil {
		t.Fatal(err)
	}

	proj := f.createProjectViaAPI(owner, wsID, "看板分组", "grp26", "workspace")
	priv := f.createProjectViaAPI(owner, wsID, "私有分区", "priv26", "private")
	i1 := f.createIssueViaAPI(owner, wsID, proj, "需求一")
	i2 := f.createIssueViaAPI(owner, wsID, proj, "需求二")
	i3 := f.createIssueViaAPI(owner, wsID, priv, "私有需求")
	if _, err := f.pool.Exec(ctx,
		`UPDATE issue SET assignee_type='user', assignee_id=$2 WHERE id=$1`, i1, memberID); err != nil {
		t.Fatal(err)
	}
	a1 := f.seedAgent(wsID, "m26-coder")
	a2 := f.seedAgent(wsID, "m26-doc")

	// i2 的上下文挂一条属于 r_openq 的 open question（无 last_error_code 的 inquire 兜底信号）。
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO issue_context (issue_id, workspace_id, state, revision)
		 VALUES ($1,$2,'{"v":1,"open_questions":[{"id":"q1","question":"口径选哪个？","run_id":"r_openq","status":"open"}]}'::jsonb,1)`,
		i2, wsID); err != nil {
		t.Fatal(err)
	}

	runs := []m26Run{
		{id: "r_work", issue: i1, agent: a1, state: "working", createdAt: "2026-01-11T00:00:00Z"},
		{id: "r_queue", issue: i2, agent: a2, state: "queued", createdAt: "2026-01-10T00:00:00Z"},
		{id: "r_defer", issue: i1, agent: a2, state: "deferred", deferReason: "no_runtime_capacity", createdAt: "2026-01-09T00:00:00Z"},
		{id: "r_orph", issue: i2, agent: a1, state: "orphaned", createdAt: "2026-01-08T00:00:00Z"},
		{id: "r_rev", issue: i1, agent: a1, state: "review", createdAt: "2026-01-07T00:00:00Z"},
		{id: "r_ev", issue: i1, agent: a1, state: "blocked", lastErr: "ci_not_green", createdAt: "2026-01-06T00:00:00Z"},
		{id: "r_inq", issue: i1, agent: a2, state: "blocked", lastErr: "inquire_awaiting_human", createdAt: "2026-01-05T00:00:00Z"},
		{id: "r_openq", issue: i2, agent: a1, state: "blocked", createdAt: "2026-01-04T00:00:00Z"},
		{id: "r_unk", issue: i2, agent: a2, state: "blocked", createdAt: "2026-01-03T00:00:00Z"},
		{id: "r_ovr", issue: i1, agent: a1, state: "blocked", lastErr: "missing_evidence", evVerifiedBy: "human_override", createdAt: "2026-01-02T00:00:00Z"},
		{id: "r_priv", issue: i3, agent: a1, state: "blocked", createdAt: "2026-01-01T00:00:00Z"},
	}
	m26Seed(t, f, wsID, runs, []m26Usage{
		{run: "r_work", in: 1000, out: 200, cost: i64p(1000)},
		{run: "r_queue", in: 400, out: 100, cost: i64p(400)},
		{run: "r_rev", in: 900, out: 300, cost: i64p(900)},
		{run: "r_ev", in: 5000, out: 1200, cost: i64p(5000)},
		{run: "r_inq", in: 900, out: 100, cost: i64p(900)},
		{run: "r_unk", in: 300, out: 50, cost: i64p(300), unknownCost: true},
	}, []m26Check{
		// final 核验：r_work 重算 1200 覆盖上报 1000；r_ev 无价可核（虽上报 5000）——只计数不折金额。
		{run: "r_work", status: "cost_verified", recost: i64p(1200), final: true},
		{run: "r_ev", status: "unknown_cost", final: true},
		// 预览核验（final=false）不得翻转标记/金额：r_queue 上报 400 照旧计入。
		{run: "r_queue", status: "cost_mismatch", recost: i64p(700), final: false},
	})

	data := m26Dashboard(t, f, owner, wsID)

	// --- 旧语义一字不动：桶归属与计数沿用 MISON-12（deferred/orphaned 在"在跑"）。
	act := m26Rows(data["active"])
	rev := m26Rows(data["awaiting_review"])
	blk := m26Rows(data["blocked"])
	if len(act) != 4 || len(rev) != 1 || len(blk) != 6 || jsonNum(data["total_runs"]) != 11 {
		t.Fatalf("legacy buckets act=%d rev=%d blk=%d total=%v", len(act), len(rev), len(blk), data["total_runs"])
	}

	// --- 分组自洽：sum(by_agent)==sum(by_member)==total（三桶都成立）。
	for _, bucket := range []struct {
		name string
		size int
	}{{"active", 4}, {"awaiting_review", 1}, {"blocked", 6}} {
		b := m26Bucket(t, data, bucket.name)
		if jsonNum(b["total"]) != int64(bucket.size) {
			t.Fatalf("%s.total = %v, want %d", bucket.name, b["total"], bucket.size)
		}
		if got := m26GroupSum(t, data, bucket.name, "by_agent"); got != int64(bucket.size) {
			t.Fatalf("sum(%s.by_agent) = %d, want %d", bucket.name, got, bucket.size)
		}
		if got := m26GroupSum(t, data, bucket.name, "by_member"); got != int64(bucket.size) {
			t.Fatalf("sum(%s.by_member) = %d, want %d", bucket.name, got, bucket.size)
		}
	}

	// --- 成本小计吃 final 核验值；unknown 计数量不折金额。
	// active: r_work 1200（recost 覆盖 1000）+ r_queue 400（预览核验不翻转）= 1600。
	if got := jsonNum(m26Bucket(t, data, "active")["cost_microusd"]); got != 1600 {
		t.Fatalf("active cost = %d, want 1600", got)
	}
	// blocked: r_inq 900；r_ev final-unknown 与 r_unk 上报-unknown 都不折进金额。
	if got := jsonNum(m26Bucket(t, data, "blocked")["cost_microusd"]); got != 900 {
		t.Fatalf("blocked cost = %d, want 900", got)
	}
	if got := jsonNum(m26Bucket(t, data, "blocked")["unknown_cost_runs"]); got != 2 {
		t.Fatalf("blocked unknown runs = %d, want 2", got)
	}
	if got := jsonNum(m26Bucket(t, data, "active")["unknown_cost_runs"]); got != 0 {
		t.Fatalf("active unknown runs = %d, want 0", got)
	}
	// 行级：final 核验带 verified_cost_microusd/cost_check_status，预览核验不带。
	if w := m26Row(t, act, "r_work"); w["verified_cost_microusd"] != float64(1200) || w["cost_check_status"] != "cost_verified" {
		t.Fatalf("r_work verified = %+v", w)
	}
	if q := m26Row(t, act, "r_queue"); q["verified_cost_microusd"] != nil || q["cost_check_status"] != nil {
		t.Fatalf("r_queue preview check must not surface: %+v", q)
	}
	if e := m26Row(t, blk, "r_ev"); e["verified_cost_microusd"] != nil || e["cost_check_status"] != "unknown_cost" {
		t.Fatalf("r_ev unknown check = %+v, want nil cost + status unknown_cost", e)
	}

	// --- 阻塞归因与 last_error_code/defer_reason 逐条一致 + unknown 单独成项。
	if sum := m26GroupSum(t, data, "blocked", "by_reason"); sum != int64(len(blk)) {
		t.Fatalf("sum(blocked.by_reason) = %d, want %d", sum, len(blk))
	}
	ev := m26Reason(t, data, "blocked", "evidence_unverified")
	if jsonNum(ev["runs"]) != 1 || m26Code(t, ev, "ci_not_green") != 1 {
		t.Fatalf("evidence reason = %+v", ev)
	}
	inq := m26Reason(t, data, "blocked", "inquire_awaiting_human")
	// r_inq 带 inquire 码，r_openq 无码但上下文有 open question（原始码明细为空）。
	if jsonNum(inq["runs"]) != 2 || m26Code(t, inq, "inquire_awaiting_human") != 1 {
		t.Fatalf("inquire reason = %+v", inq)
	}
	ovr := m26Reason(t, data, "blocked", "human_override_pending")
	if jsonNum(ovr["runs"]) != 1 || m26Code(t, ovr, "missing_evidence") != 1 {
		t.Fatalf("override reason = %+v", ovr)
	}
	unk := m26Reason(t, data, "blocked", "unknown")
	// r_unk 与私有项目的 r_priv 都推不出原因——独立成项，绝不并进已知类目。
	if jsonNum(unk["runs"]) != 2 {
		t.Fatalf("unknown reason = %+v", unk)
	}
	// --- 在跑桶只对等待行归因：deferred/orphaned 共 2，defer 明细 = defer_reason。
	if sum := m26GroupSum(t, data, "active", "by_reason"); sum != 2 {
		t.Fatalf("sum(active.by_reason) = %d, want 2 (deferred+orphaned only)", sum)
	}
	def := m26Reason(t, data, "active", "deferred")
	if jsonNum(def["runs"]) != 1 || m26Code(t, def, "no_runtime_capacity") != 1 {
		t.Fatalf("deferred reason = %+v", def)
	}
	orp := m26Reason(t, data, "active", "lease_reclaimed")
	if jsonNum(orp["runs"]) != 1 || m26Code(t, orp, "lease_expired") != 1 {
		t.Fatalf("lease reason = %+v", orp)
	}
	// --- 待动作责任人：内容类到真人（i1 指派人=成员），容量类到管理员。
	inqRow := m26Row(t, blk, "r_inq")
	if inqRow["block_reason"] != "inquire_awaiting_human" {
		t.Fatalf("r_inq block_reason = %v", inqRow["block_reason"])
	}
	ownerField, ok := inqRow["action_owner"].(map[string]any)
	if !ok || ownerField["type"] != "user" || ownerField["id"] != memberID {
		t.Fatalf("r_inq action owner = %+v, want member %s", inqRow["action_owner"], memberID)
	}
	defRow := m26Row(t, act, "r_defer")
	if defRow["block_reason"] != "deferred" || defRow["block_reason_code"] != "no_runtime_capacity" {
		t.Fatalf("r_defer attribution = %+v", defRow)
	}
	if ao := defRow["action_owner"].(map[string]any); ao["type"] != "admin" {
		t.Fatalf("r_defer owner = %+v, want admin", ao)
	}
	if w := m26Row(t, act, "r_work"); w["block_reason"] != nil {
		t.Fatalf("working row must not be attributed: %+v", w)
	}
	// by_member 按处理人：i1 指派给成员——blocked 里 i1 的三行（r_ev/r_inq/r_ovr）归成员。
	var memberRuns int64
	for _, g := range m26Group(t, data, "blocked", "by_member") {
		if g["id"] == memberID {
			memberRuns = jsonNum(g["runs"])
		}
	}
	if memberRuns != 3 {
		t.Fatalf("blocked member runs = %d, want 3", memberRuns)
	}

	// --- 私有项目收窄：非成员看不到 r_priv——桶、分组、by_reason 全链路一致。
	dataM := m26Dashboard(t, f, memberTok, wsID)
	blkM := m26Rows(dataM["blocked"])
	if len(blkM) != 5 || jsonNum(m26Bucket(t, dataM, "blocked")["total"]) != 5 {
		t.Fatalf("member blocked = %d, want 5 (private hidden)", len(blkM))
	}
	for _, r := range blkM {
		if r["run_id"] == "r_priv" {
			t.Fatal("private-project run leaked to non-member dashboard")
		}
	}
	if sum := m26GroupSum(t, dataM, "blocked", "by_reason"); sum != 5 {
		t.Fatalf("member sum(blocked.by_reason) = %d, want 5", sum)
	}
	if jsonNum(m26Reason(t, dataM, "blocked", "unknown")["runs"]) != 1 { // 只剩 r_unk
		t.Fatal("member unknown bucket must exclude private row")
	}

	// --- 跨 workspace 不串数据：第二个空间整体走直插（bootstrap 只允许系统首个
	// workspace，这里不另起登录态），ws1 视图在任何写入后保持原样，且不出现 r_x。
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO workspace (id, slug, display_name) VALUES ('ws_alien26','alien26','外区')`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO project (id, workspace_id, name, slug) VALUES ('prj_alien26','ws_alien26','外区项目','alien26')`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO issue (id, workspace_id, number, title, status, project_id)
		 VALUES ('iss_alien26','ws_alien26',1,'外区需求','todo','prj_alien26')`,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx,
		`INSERT INTO agent (id, workspace_id, name) VALUES ('agt_alien26','ws_alien26','alien-bot')`,
	); err != nil {
		t.Fatal(err)
	}
	m26Seed(t, f, "ws_alien26", []m26Run{{id: "r_x", issue: "iss_alien26", agent: "agt_alien26",
		state: "blocked", lastErr: "ci_not_green", createdAt: "2026-01-01T00:00:00Z"}}, nil, nil)
	after := m26Dashboard(t, f, owner, wsID)
	if jsonNum(after["total_runs"]) != 11 {
		t.Fatalf("ws1 totals bled after ws2 seeding: %v", after["total_runs"])
	}
	for _, key := range []string{"active", "awaiting_review", "blocked"} {
		for _, r := range m26Rows(after[key]) {
			if r["run_id"] == "r_x" {
				t.Fatal("cross-workspace run leaked into ws1 dashboard")
			}
		}
	}
	if sum := m26GroupSum(t, after, "blocked", "by_reason"); sum != 6 {
		t.Fatalf("blocked attribution bled: sum=%d want 6", sum)
	}

	// --- 向后兼容 golden：剥掉新增字段、把运行时生成的 issue id 归一为占位后，
	// 与旧契约逐字节一致。
	if got := m26LegacyJSON(t, data, map[string]string{i1: "ISS1", i2: "ISS2", i3: "ISS3"}); got != m26Golden {
		t.Fatalf("legacy projection drifted.\ngot:\n%s\nwant:\n%s", got, m26Golden)
	}
}

func i64p(v int64) *int64 { return &v }

// m26LegacyJSON 剥掉 MISON-26 新增的顶层与行级字段，并把 issue id 换成占位，
// 把剩余旧契约规范化输出（map 键按字典序，与 golden 同形）。
func m26LegacyJSON(t *testing.T, data map[string]any, idAlias map[string]string) string {
	t.Helper()
	cp := map[string]any{}
	for k, v := range data {
		if k == "buckets" {
			continue
		}
		cp[k] = v
	}
	cp["generated_at"] = "<fixed>"
	for _, key := range []string{"active", "awaiting_review", "blocked"} {
		rows := m26Rows(cp[key])
		for _, r := range rows {
			delete(r, "block_reason")
			delete(r, "block_reason_code")
			delete(r, "action_owner")
			delete(r, "verified_cost_microusd")
			delete(r, "cost_check_status")
			if alias, ok := idAlias[r["issue_id"].(string)]; ok {
				r["issue_id"] = alias
			}
		}
		cp[key] = rows
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// m26Golden 是 main@ca0557c 既有 /dashboard/progress 契约在本 seed 下的输出
// （generated_at 时刻固定化）。任何旧字段改名/换语义都会在这里变红。
const m26Golden = `{"active":[{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"cost_microusd":1000,"created_at":"2026-01-11T00:00:00Z","in_tok":1000,"issue_id":"ISS1","issue_number":1,"issue_title":"需求一","out_tok":200,"run_id":"r_work","state":"working","unknown_cost":false},{"agent_id":"agt_m26-doc","agent_name":"m26-doc","attempt":0,"cost_microusd":400,"created_at":"2026-01-10T00:00:00Z","in_tok":400,"issue_id":"ISS2","issue_number":2,"issue_title":"需求二","out_tok":100,"run_id":"r_queue","state":"queued","unknown_cost":false},{"agent_id":"agt_m26-doc","agent_name":"m26-doc","attempt":0,"created_at":"2026-01-09T00:00:00Z","defer_reason":"no_runtime_capacity","in_tok":0,"issue_id":"ISS1","issue_number":1,"issue_title":"需求一","out_tok":0,"run_id":"r_defer","state":"deferred","unknown_cost":false},{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"created_at":"2026-01-08T00:00:00Z","in_tok":0,"issue_id":"ISS2","issue_number":2,"issue_title":"需求二","out_tok":0,"run_id":"r_orph","state":"orphaned","unknown_cost":false}],"awaiting_review":[{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"cost_microusd":900,"created_at":"2026-01-07T00:00:00Z","in_tok":900,"issue_id":"ISS1","issue_number":1,"issue_title":"需求一","out_tok":300,"run_id":"r_rev","state":"review","unknown_cost":false}],"blocked":[{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"cost_microusd":5000,"created_at":"2026-01-06T00:00:00Z","in_tok":5000,"issue_id":"ISS1","issue_number":1,"issue_title":"需求一","last_error_code":"ci_not_green","out_tok":1200,"run_id":"r_ev","state":"blocked","unknown_cost":false},{"agent_id":"agt_m26-doc","agent_name":"m26-doc","attempt":0,"cost_microusd":900,"created_at":"2026-01-05T00:00:00Z","in_tok":900,"issue_id":"ISS1","issue_number":1,"issue_title":"需求一","last_error_code":"inquire_awaiting_human","out_tok":100,"run_id":"r_inq","state":"blocked","unknown_cost":false},{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"created_at":"2026-01-04T00:00:00Z","in_tok":0,"issue_id":"ISS2","issue_number":2,"issue_title":"需求二","out_tok":0,"run_id":"r_openq","state":"blocked","unknown_cost":false},{"agent_id":"agt_m26-doc","agent_name":"m26-doc","attempt":0,"cost_microusd":300,"created_at":"2026-01-03T00:00:00Z","in_tok":300,"issue_id":"ISS2","issue_number":2,"issue_title":"需求二","out_tok":50,"run_id":"r_unk","state":"blocked","unknown_cost":true},{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"created_at":"2026-01-02T00:00:00Z","in_tok":0,"issue_id":"ISS1","issue_number":1,"issue_title":"需求一","last_error_code":"missing_evidence","out_tok":0,"run_id":"r_ovr","state":"blocked","unknown_cost":false},{"agent_id":"agt_m26-coder","agent_name":"m26-coder","attempt":0,"created_at":"2026-01-01T00:00:00Z","in_tok":0,"issue_id":"ISS3","issue_number":3,"issue_title":"私有需求","out_tok":0,"run_id":"r_priv","state":"blocked","unknown_cost":false}],"generated_at":"\u003cfixed\u003e","total_runs":11}`
