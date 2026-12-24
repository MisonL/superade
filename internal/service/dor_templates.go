package service

// MISON-19（M5-F）：DoR 模板服务端化（SPEC-P1-01 §4 Should「示例项目 + 1 套
// 需求/验收模板(DoR)」，本 issue 落 ≥3 套）。
//
// 口径：
//   - 模板是产品预置文案而非用户数据：放服务层代码常量，不建表、不进 migration
//     ——没有写路径，就没有"改模板要走迁移"的负担；内容变更随 PR 评审即可。
//   - acceptance 一律是结构化验收清单文本（每行一条 `- [ ] …`），与 issue.acceptance
//     列的既有语义（MISON-8/12 定下的清单格式）逐字兼容，前端可直接预填。
//   - Web 建需求表单从 GET /api/v1/templates/dor 读取（替换 MISON-12 前端硬编码），
//     「无（自己写）」空选项是 UI 行为，不属于模板内容，不进服务端。

import "slices"

// DORTemplate 是一套需求验收预置（Definition of Ready）。
type DORTemplate struct {
	// ID 是稳定机器名（kebab-case），供前端与 CLI 引用；改名走 name，不动 id。
	ID          string
	Name        string
	Description string
	// Acceptance 是结构化验收清单文本（每行一条 "- [ ] …"）。
	Acceptance string
}

// dorTemplates 是模板全集，顺序即预填优先级（第一套是建需求默认选中项）。
// 维度设计对齐 SPEC-P1-01 §4/§5：行为可测、边界显式、权限与数据影响、
// 回滚与证据（防假 done 的人审侧对应物）。
var dorTemplates = []DORTemplate{
	{
		ID:          "feature",
		Name:        "功能开发",
		Description: "新功能/能力增强：行为、边界、数据影响与回滚都可验收",
		Acceptance: "- [ ] 验收行为：给定输入与操作，页面/接口的预期结果可复现\n" +
			"- [ ] 异常与边界：空值、超长、并发、失败路径有明确表现（不白屏、不静默吞错）\n" +
			"- [ ] 数据/权限影响：涉及的表与接口权限已核对，私有项目对非成员不泄露\n" +
			"- [ ] 回滚方案：可安全回退（迁移可逆或新旧字段兼容）\n" +
			"- [ ] 交付证据：测试命令与结果（或截图）随 PR 可查",
	},
	{
		ID:          "bugfix",
		Name:        "缺陷修复",
		Description: "修既有缺陷：先复现、再修复、回归覆盖，不引入新失败模式",
		Acceptance: "- [ ] 复现步骤通过：按 issue 里的最小复现不再出现原现象\n" +
			"- [ ] 回归测试覆盖该路径：新增或收紧用例，先红后绿\n" +
			"- [ ] 根因说明：修复针对根因而非表象，写在评论或 PR 描述\n" +
			"- [ ] 不引入新的失败模式：受影响路径的手测/自动化清单已过\n" +
			"- [ ] 交付证据：修复前后对比（日志、截图或测试结果）",
	},
	{
		ID:          "data-task",
		Name:        "数据任务",
		Description: "迁移/回填/对账/报表类任务：口径、幂等与数据安全都可验收",
		Acceptance: "- [ ] 口径一致：输入输出行数与金额/指标口径核对通过（附对账 SQL 或脚本）\n" +
			"- [ ] 幂等可重跑：任务重复执行结果收敛，失败批次可定位\n" +
			"- [ ] 数据安全：不碰生产明文密钥与未脱敏个人信息；先备份或确认可恢复\n" +
			"- [ ] 超时与告警：有超时、重试上限与失败告警，不无限空转\n" +
			"- [ ] 落点可查：产出（表/文件/报表）位置与校验方式写清楚",
	},
}

// DORTemplates 返回模板全集副本（调用方可安全持有，不共享可变切片）。
func DORTemplates() []DORTemplate {
	return slices.Clone(dorTemplates)
}
