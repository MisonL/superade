package service

// MISON-19（M5-F）：示例项目一键创建（SPEC-P1-01 §4 Should「示例项目」、§3 新人引导）。
//
// 目标：新装用户在 init/login 之后一条动作（POST /projects/sample 或 CLI
// `superade sample`）拿到一个能"看懂闭环"的样例：项目 + 3 条需求，每条带
// DoR 结构化验收清单与协作意图示例（assign/inquire/ready_to_merge 怎么用、
// 触发后发生什么）。
//
// 口径：
//   - 复用 CreateProject / CreateIssue 服务面：number 发号、状态校验、审计链、
//     建项目者自动进 project_member，全部走既有路径，不另写一条入库旁路。
//   - ci_mode=none：示例项目没有真仓库，走「隔离跑测试+强制人审」降级口径
//     （SPEC-P1-03 §4），照抄 CI 门会误导新人，none 恰好演示无流水线路径。
//   - 可重复点击：workspace 内项目名与 slug 都有唯一约束，冲突时退到编号名 +
//     "sample-<id>" slug，再建一份全新样例；每次调用都是新样本，
//     不与历史样例互相干扰（教学数据，删旧留新都无歧义）。
//   - 非原子：中途失败（如状态表被改坏）返回错误，已建出的部分保留原样——
//     示例数据多一份无害，不做跨 4 个事务的回滚花活。

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// SampleIssue 是样例需求的对外视图（只带理解闭环需要的字段）。
type SampleIssue struct {
	Issue      sqlc.Issue
	TemplateID string `json:"template_id"`
}

// SampleProjectResult 是 POST /projects/sample 的返回。
type SampleProjectResult struct {
	Project sqlc.Project  `json:"project"`
	Issues  []SampleIssue `json:"issues"`
}

const sampleProjectName = "示例项目 · 快速上手"

// sampleIssueSpec 描述一条样例需求：验收用哪套 DoR 模板、正文讲哪个闭环环节。
type sampleIssueSpec struct {
	templateID string
	title      string
	body       string
	priority   string
}

var sampleIssueSpecs = []sampleIssueSpec{
	{
		templateID: "feature",
		title:      "第 1 步：把需求派给数字员工（assign 意图触发 run）",
		priority:   "medium",
		body: "目的：看懂「需求即 issue → 指派 agent → 自动起 run」这条主链。\n\n" +
			"怎么做：\n" +
			"1. 在下方评论区 @ 一个数字员工并带 assign 意图，例如内容选「交给 Ada 处理」，" +
			"意图选 assign，提及选该 agent——服务端会按触发映射起一个 queued run；\n" +
			"2. 去 /runs 页面看这个 run：它会被在线 daemon 认领（lease 租约保护），" +
			"依次进入 preparing → working；\n" +
			"3. run 完成时必须带证据（head_sha、测试命令与结果）才进待评审——" +
			"没有证据或证据核验不过，只会进 blocked，不会伪装成功。\n\n" +
			"验收清单见右侧 acceptance；勾完再让人点「批准」。",
	},
	{
		templateID: "bugfix",
		title:      "第 2 步：人只审带证据的产出（review approve / reject）",
		priority:   "medium",
		body: "目的：看懂评审门——只有人能批准或打回，agent 调 review 会被 403 拒绝。\n\n" +
			"怎么做：\n" +
			"1. 等上一个环节有 run 进入待评审后，用 CLI 走一遍：`superade review list` 查看，" +
			"`superade review reject <run-id> --reason '...'` 打回（打回必须带原因，" +
			"原因会写进 issue_context，返工的下一轮 run 自动继承）；\n" +
			"2. 打回后 run 退回 queued、attempt+1，同一 agent 串行重做；\n" +
			"3. 满意时 `superade review approve <run-id>`，run 进 merged；" +
			"这一步同时是 §6 效率指标（一次通过率 / 返工率 / lead time）的数据源。\n\n" +
			"意图示例：想问清楚再批，可发意图 inquire 的评论——run 会转 blocked 等你答复，" +
			"答复后自动续跑，全程留痕。",
	},
	{
		templateID: "data-task",
		title:      "第 3 步：看钱和卡点（看板三视图 / 成本 / 预算 / 收件箱）",
		priority:   "low",
		body: "目的：闭环跑通后，从治理面回看这条链花了多少、卡在哪。\n\n" +
			"怎么做：\n" +
			"1. /dashboard 三视图（在跑 / 待评审 / 阻塞），支持按数字员工、按成员分组，" +
			"阻塞行带归因（证据未过、inquire 等人答复、租约回收等）；\n" +
			"2. /costs 按 issue / agent / project 归因成本；`GET /api/v1/metrics/summary` " +
			"给团队级效率口径（lead time、一次通过率、返工率、评审等待、每项目成本）；\n" +
			"3. 给空间设一条软性预算（GET/PUT /api/v1/budget）：超限只告警不拦截，" +
			"通知会进 /notifications 收件箱——预算是治理信号，不是门禁。\n\n" +
			"意图示例：agent 完成后可发意图 ready_to_merge 的评论（只通知人来合、不起新 run），" +
			"纯留痕通报用 notify——两类都不占用数字员工的执行额度。\n\n" +
			"这一条不需要 agent 执行：读懂它，就理解了 SuperADE「效率与成本可见」的完整闭环。",
	},
}

// CreateSampleProject 建示例项目与 3 条样例需求；权限与审计完全复用既有服务面。
//
// 冲突退避：project 每个 workspace 同时有 (workspace_id, slug)（0003）与
// (workspace_id, name)（0001）两条唯一约束，服务层把任一 23505 归为 slug_taken。
// 首次用稳定名 + "sample-project"；被占（重复点击、多成员各建一份）就退到
// 「示例项目 · 快速上手 N」+ id 派生 slug——Crockford base32 小写后天然满足
// slugRe（不含 I/L/O/U，无非法字符），最多试 sampleProjectRetries 次。
func (s *Service) CreateSampleProject(ctx context.Context, sub authz.Subject) (SampleProjectResult, error) {
	const sampleProjectRetries = 8
	pr, err := s.CreateProject(ctx, sub, sampleProjectName, "sample-project", "workspace")
	for attempt := 2; err != nil && attempt <= sampleProjectRetries+1; attempt++ {
		var se *Error
		if !errors.As(err, &se) || se.Code != "slug_taken" {
			return SampleProjectResult{}, err
		}
		pr, err = s.CreateProject(ctx, sub,
			fmt.Sprintf("%s %d", sampleProjectName, attempt),
			"sample-"+strings.ToLower(ids.New()), "workspace")
	}
	if err != nil {
		return SampleProjectResult{}, err
	}

	byID := make(map[string]DORTemplate, len(dorTemplates))
	for _, t := range dorTemplates {
		byID[t.ID] = t
	}
	out := SampleProjectResult{Project: pr}
	for _, spec := range sampleIssueSpecs {
		tpl := byID[spec.templateID]
		iss, err := s.CreateIssue(ctx, sub, CreateIssueInput{
			ProjectID:   pr.ID,
			Title:       spec.title,
			Description: spec.body,
			Status:      "todo",
			Priority:    spec.priority,
			Acceptance:  tpl.Acceptance,
			CIMode:      "none",
			Source:      "manual",
		})
		if err != nil {
			return SampleProjectResult{}, err
		}
		out.Issues = append(out.Issues, SampleIssue{Issue: iss, TemplateID: tpl.ID})
	}
	return out, nil
}
