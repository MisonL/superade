package service

// MISON-33（M3-D）服务层验收：Skills 绑定与 run 注入。
//   - 绑定变更只影响下一次 RunPrompt 的组装，已发出的上一段 prompt 文本不受影响
//     （"在跑 run 不受影响"的机制就是提示词在 run.start 时刻定稿，这里把快照钉住）；
//   - 注入遵守 ADR-018 §1 最小上下文：单条与总预算双上限、超限截断/整条省略都显式
//     留痕（skills_truncated 标记 + refs 标志位），绝不静默；
//   - 同一绑定集两次组装逐字节一致（名字序稳定）；软删技能不再注入。

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

func (h *harness) createSkill(sub authz.Subject, name, content, vis string) string {
	h.t.Helper()
	v, err := h.svc.CreateSkill(context.Background(), sub, CreateSkillInput{
		Name: name, Description: "说明-" + name, Content: content, Visibility: vis,
	})
	if err != nil {
		h.t.Fatalf("create skill %s: %v", name, err)
	}
	return v.Row.ID
}

func (h *harness) bindSkills(sub authz.Subject, agentID string, ids []string) error {
	h.t.Helper()
	return h.svc.SetAgentSkills(context.Background(), sub, agentID, ids)
}

func (h *harness) mustBind(sub authz.Subject, agentID string, ids []string) {
	h.t.Helper()
	if err := h.bindSkills(sub, agentID, ids); err != nil {
		h.t.Fatalf("bind %v -> %s: %v", ids, agentID, err)
	}
}

func (h *harness) newMember(id string) authz.Subject {
	h.t.Helper()
	ctx := context.Background()
	if _, err := h.q.CreateUser(ctx, sqlc.CreateUserParams{ID: id, Email: id + "@m33.invalid", Name: id}); err != nil {
		h.t.Fatalf("create member: %v", err)
	}
	if _, err := h.q.CreateMembership(ctx, sqlc.CreateMembershipParams{
		ID: ids.New(), WorkspaceID: h.ws, UserID: id, Role: "member",
	}); err != nil {
		h.t.Fatalf("create membership: %v", err)
	}
	return authz.Subject{ActorType: "user", ActorID: id, WorkspaceID: h.ws, ExplicitRole: "member"}
}

// TestSkillBindingAffectsNextRunPromptOnly 钉住核心契约：绑定整组替换后，
// 下一次组装只含新绑定；此前已交付的提示词快照不变（对应"不影响在跑 run"）。
func TestSkillBindingAffectsNextRunPromptOnly(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	alpha := h.createSkill(h.user, "alpha", "A 正文内容", "workspace")
	beta := h.createSkill(h.user, "beta", "B 正文内容", "workspace")
	h.mustBind(h.user, "agent-1", []string{alpha, beta})

	rp1 := h.mustPrompt(h.agent1, run.ID)
	if !strings.Contains(rp1.Prompt, "## 技能") ||
		!strings.Contains(rp1.Prompt, "A 正文内容") || !strings.Contains(rp1.Prompt, "B 正文内容") {
		t.Fatalf("首轮 prompt 未注入两个技能:\n%s", rp1.Prompt)
	}
	if got := skillNames(rp1.Skills); strings.Join(got, ",") != "alpha,beta" {
		t.Fatalf("注入引用应按名字序: %v", got)
	}
	if rp1.SkillsTruncated {
		t.Fatalf("正常体量不该报截断")
	}

	// 整组替换：换成 gamma（拆掉 alpha/beta）。
	gamma := h.createSkill(h.user, "gamma", "G 正文内容", "workspace")
	h.mustBind(h.user, "agent-1", []string{gamma})
	rp2 := h.mustPrompt(h.agent1, run.ID)
	if !strings.Contains(rp2.Prompt, "G 正文内容") {
		t.Fatalf("改绑后下一轮没带新技能:\n%s", rp2.Prompt)
	}
	if strings.Contains(rp2.Prompt, "A 正文内容") || strings.Contains(rp2.Prompt, "B 正文内容") {
		t.Fatalf("改绑后仍带旧技能正文")
	}
	// 快照不变性：已交付给在跑 run 的第一段提示词不受后续绑定影响。
	if !strings.Contains(rp1.Prompt, "A 正文内容") || strings.Contains(rp1.Prompt, "G 正文内容") {
		t.Fatalf("上一轮 prompt 快照被后续绑定改动污染")
	}

	// 稳定序：同一绑定集两次组装逐字节一致（不随认领/重试抖动）。
	rp3 := h.mustPrompt(h.agent1, run.ID)
	if rp3.Prompt != rp2.Prompt {
		t.Fatalf("同一绑定集两次组装不一致")
	}

	// 解绑（空集）后技能段整体消失。
	h.mustBind(h.user, "agent-1", []string{})
	rp4 := h.mustPrompt(h.agent1, run.ID)
	if strings.Contains(rp4.Prompt, "## 技能") || len(rp4.Skills) != 0 {
		t.Fatalf("全解绑后仍注入技能")
	}
}

// TestSkillInjectionTruncationVisible 钉住超限截断路径：单条超限截断留痕、
// 总预算耗尽整条省略留痕，且注入段长度有硬上界。
func TestSkillInjectionTruncationVisible(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	big := makeSkillBody(skillRunPerCapRunes + 500)
	sBig := h.createSkill(h.user, "big", big, "workspace")
	h.mustBind(h.user, "agent-1", []string{sBig})
	rp := h.mustPrompt(h.agent1, run.ID)
	if !rp.SkillsTruncated || len(rp.Skills) != 1 || !rp.Skills[0].Truncated {
		t.Fatalf("单条超限应截断并置位: %+v", rp.Skills)
	}
	section := extractSkillSection(rp.Prompt)
	if !strings.Contains(section, skillsTruncMark) {
		t.Fatalf("截断必须在文本里留痕:\n%s", section)
	}
	if utf8.RuneCountInString(section) > SkillsRunMaxTotalRunes {
		t.Fatalf("注入段超过总预算: %d", utf8.RuneCountInString(section))
	}

	// 多条撑爆总预算：后面的条目整条省略，且省略也留痕、可枚举。
	var many []string
	for i := 0; i < 6; i++ {
		id := h.createSkill(h.user, string(rune('m'+i))+"-cap", makeSkillBody(skillRunPerCapRunes), "workspace")
		many = append(many, id)
	}
	h.mustBind(h.user, "agent-1", many)
	rp2 := h.mustPrompt(h.agent1, run.ID)
	if !rp2.SkillsTruncated {
		t.Fatalf("总预算耗尽必须置位")
	}
	skipped := 0
	for _, r := range rp2.Skills {
		if r.Skipped {
			skipped++
		}
	}
	if skipped == 0 {
		t.Fatalf("6 条满预算技能应出现整条省略: %+v", rp2.Skills)
	}
	if utf8.RuneCountInString(extractSkillSection(rp2.Prompt)) > SkillsRunMaxTotalRunes {
		t.Fatalf("多条路径同样不得突破总预算")
	}
}

// TestSkillSoftDeleteRemovesInjection 钉住：技能软删后不再进 run 注入，
// 绑定视图也不再显示。
func TestSkillSoftDeleteRemovesInjection(t *testing.T) {
	h := newHarness(t)
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")

	s := h.createSkill(h.user, "gone", "会被删掉的正文", "workspace")
	h.mustBind(h.user, "agent-1", []string{s})
	if !strings.Contains(h.mustPrompt(h.agent1, run.ID).Prompt, "会被删掉的正文") {
		t.Fatalf("删除前应注入")
	}
	if _, err := h.svc.DeleteSkill(context.Background(), h.user, s); err != nil {
		t.Fatalf("delete skill: %v", err)
	}
	rp := h.mustPrompt(h.agent1, run.ID)
	if strings.Contains(rp.Prompt, "会被删掉的正文") || len(rp.Skills) != 0 {
		t.Fatalf("软删技能仍在注入: %+v", rp.Skills)
	}
	rows, err := h.svc.ListAgentSkills(context.Background(), h.agent1, "agent-1")
	if err != nil || len(rows) != 0 {
		t.Fatalf("软删技能仍在绑定视图: %v %v", rows, err)
	}
}

// TestSetAgentSkillsAtomicity 钉住整组替换的原子性与显式失败：
// 混入不存在的 id 时整次 PUT 失败、旧绑定原样保留；重复 id 幂等折叠。
func TestSetAgentSkillsAtomicity(t *testing.T) {
	h := newHarness(t)
	a := h.createSkill(h.user, "keep-a", "A", "workspace")
	b := h.createSkill(h.user, "keep-b", "B", "workspace")
	h.mustBind(h.user, "agent-1", []string{a, b})

	err := h.bindSkills(h.user, "agent-1", []string{a, "nonexistent-skill"})
	if err == nil {
		t.Fatalf("不存在的技能 id 必须显式失败")
	}
	d, ok := err.(*Error)
	if !ok || d.Status != 400 || d.Code != "skill_not_found" {
		t.Fatalf("失败形态应为 400 skill_not_found: %+v", err)
	}
	// 旧绑定未被拆：重复 id 折叠也不报错。
	h.mustBind(h.user, "agent-1", []string{a, b, b})
	rows, err := h.svc.ListAgentSkills(context.Background(), h.user, "agent-1")
	if err != nil || len(rows) != 2 {
		t.Fatalf("重复 id 应折叠为两条: %v %v", rows, err)
	}
	// 给不存在的 agent 绑定：显式 404，不留半成品。
	if err := h.bindSkills(h.user, "agent-ghost", []string{a}); err == nil {
		t.Fatalf("agent 不存在应显式失败")
	}
}

// TestSkillVisibilityServiceLayer 钉住 private 的"仅创建者/空间管理员"口径
// 在读、编辑两个动作上的表现，以及 MISON-46 收紧后的绑定写面（仅 owner/admin 真人）。
func TestSkillVisibilityServiceLayer(t *testing.T) {
	h := newHarness(t)
	priv := h.createSkill(h.admin, "secret", "机密正文", "private")
	member := h.newMember("user-m33")

	if _, err := h.svc.GetSkill(context.Background(), member, priv); err == nil {
		t.Fatalf("成员不该看到他人 private 技能")
	}
	if _, err := h.svc.PatchSkill(context.Background(), member, priv,
		PatchSkillInput{Content: strPtr2("覆盖")}); err == nil {
		t.Fatalf("成员不该编辑他人 private 技能")
	}
	// admin（creator 即 admin）可编辑。
	if _, err := h.svc.PatchSkill(context.Background(), h.admin, priv,
		PatchSkillInput{Description: strPtr2("改了")}); err != nil {
		t.Fatalf("创建者应可编辑: %v", err)
	}
	// MISON-46：绑定写面收紧到 workspace owner/admin 的真人。成员连 workspace 技能都
	// 不能绑（403 在 Gate 的 skill.bind_manage 口，不再走到 private 分支——那条检查留作
	// 内层兜底，万一 verb 口径再放宽仍然拦得住越权绑定他人 private）。
	pub := h.createSkill(h.admin, "pub", "公开正文", "workspace")
	if se := mustSvcErr(t, h.bindSkills(member, "agent-1", []string{priv})); se.Status != 403 ||
		se.Code != "permission_denied" {
		t.Fatalf("成员绑他人 private = %d/%s, want 403 permission_denied", se.Status, se.Code)
	}
	if se := mustSvcErr(t, h.bindSkills(member, "agent-1", []string{pub})); se.Status != 403 {
		t.Fatalf("成员绑 workspace 技能也应 403: %d/%s", se.Status, se.Code)
	}
	// 管理员可以（含他人创建的 workspace 技能）。
	h.mustBind(h.admin, "agent-1", []string{pub})
	// 列表可见性：成员列表里没有 private。
	views, err := h.svc.ListSkills(context.Background(), member)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	for _, v := range views {
		if v.Row.ID == priv {
			t.Fatalf("private 泄漏进成员列表")
		}
	}
}

func skillNames(refs []RunSkillRef) []string {
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		out = append(out, r.Name)
	}
	return out
}

// extractSkillSection 截出注入段（从 "## 技能" 到下一个二级标题），供长度断言。
func extractSkillSection(prompt string) string {
	i := strings.Index(prompt, "\n## 技能")
	if i < 0 {
		return ""
	}
	rest := prompt[i+1:]
	if j := strings.Index(rest[strings.Index(rest, "\n")+1:], "\n## "); j >= 0 {
		return rest[:strings.Index(rest, "\n")+1+j]
	}
	return rest
}

func makeSkillBody(runes int) string {
	return strings.Repeat("知", runes)
}

func strPtr2(v string) *string { return &v }
