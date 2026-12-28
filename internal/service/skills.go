package service

// MISON-33（M3-D）· Skills 最简可用（SPEC-P1-02 §10 P1 Should 口径）：
// skill 内容 CRUD、agent 整组绑定、run 注入的有界拼装。
//
// 可见性沿用 agent 同规则（SPEC-P1-03 §1「private 仅 creator/workspace admin」）：
// workspace 技能空间成员按 Gate 角色可读；private 技能只有创建者与 owner/admin 可见、可编辑。
// 授权只走 Gate 既有 verb（读/建/改/删 + MISON-46 新增的 skill.bind_manage），不新增绕过入口；
// 所有写与事件脊柱同事务（service.go 包注释的规矩）。
// MISON-46：绑定写面收紧到 owner/admin 真人；已绑定技能的正文只由真人创建者/管理员可改。

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/superade/superade/internal/authz"
	"github.com/superade/superade/internal/ids"
	"github.com/superade/superade/internal/store/sqlc"
)

// 输入与注入上限。存储侧按 SPEC「最简」收紧（超限 400，不静默截断入库）；
// run 注入侧按 ADR-018 §1「最小上下文」：有界长度、超限截断并显式留痕。
const (
	skillMaxNameRunes    = 64
	skillMaxDescRunes    = 200
	skillMaxContentRunes = 32 << 10 // 单技能正文存储上限（32K rune）
	// SkillsRunMaxTotalRunes / skillRunPerCapRunes 是一次 run 提示词里技能段的总预算
	// 与单条预算；超出的条目整条省略并计数（宁可少注入，不可无界撑爆上下文）。
	SkillsRunMaxTotalRunes = 6000
	skillRunPerCapRunes    = 2000
	// skillsTruncMark 是注入段固定可见的截断标记（客户端/测试都按它断言，与 ctxTruncMark 同手法）。
	skillsTruncMark = "skills_truncated"
	// skillMaxBindingsPerAgent 限定单 agent 绑定数（最小集先给硬上界，不做分页）。
	skillMaxBindingsPerAgent = 20
)

// CreateSkillInput 是新建技能的最小定义。
type CreateSkillInput struct {
	Name        string
	Description string
	Content     string
	Visibility  string // workspace | private（默认 workspace）
}

// SkillView 是技能的服务端视图（列表不带 content 正文，单条读取带）。
type SkillView struct {
	Row sqlc.Skill
	// ContentIncluded 标记本视图是否携带正文（ListSkills 为 false）。
	ContentIncluded bool
	// CanManage = 创建者或 workspace owner/admin（private 的可编辑口径）。
	CanManage bool
}

// skillAdminSubject 归一"workspace admin"口径：principal 填 IsAdmin/IsOwner，
// 服务层夹具/内部主体只带 ExplicitRole，两边都要认（与 authz.Role 同源）。
func skillAdminSubject(sub authz.Subject) bool {
	return sub.IsAdmin || sub.IsOwner || sub.Role() == "owner" || sub.Role() == "admin"
}

// skillVisibleTo 判定主体对技能的可读性（workspace 恒可见；private 仅创建者与 owner/admin）。
func skillVisibleTo(sk sqlc.Skill, sub authz.Subject) bool {
	if sk.Visibility != "private" {
		return true
	}
	return skillAdminSubject(sub) || skillCreatedByMe(sk, sub)
}

// boundSkillHumanEditor 判定已绑定技能的 PATCH 能否由 sub 做（MISON-46）：
// 绑定一落，正文就是每个后续 run 的提示词输入（daemonio_run.go 按绑定现读组装），
// 改正文等于改被绑定 agent 下一次的判断依据——所以只放行真人（user）且是创建者
// 或 workspace owner/admin。agent 主体即便正是创建者也不得改写（实现方不能在管理员
// 绑好口径之后，把同一份技能悄悄换成自己写的内容）。
func boundSkillHumanEditor(sk sqlc.Skill, sub authz.Subject) bool {
	if sub.ActorType != "user" {
		return false
	}
	return skillAdminSubject(sub) || skillCreatedByMe(sk, sub)
}

func skillCreatedByMe(sk sqlc.Skill, sub authz.Subject) bool {
	return sk.CreatedByType != nil && sk.CreatedBy != nil &&
		*sk.CreatedByType == sub.ActorType && *sk.CreatedBy == sub.ActorID
}

func (s *Service) skillView(sk sqlc.Skill, sub authz.Subject, withContent bool) SkillView {
	return SkillView{
		Row:             sk,
		ContentIncluded: withContent,
		CanManage:       skillAdminSubject(sub) || skillCreatedByMe(sk, sub),
	}
}

// CreateSkill 落一个技能行；重名 409（技能名在空间内唯一，沿用 0001 的 UNIQUE）。
func (s *Service) CreateSkill(ctx context.Context, sub authz.Subject, in CreateSkillInput) (SkillView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return SkillView{}, err
	}
	if err := s.authorize(ctx, sub, "create", "skill", ""); err != nil {
		return SkillView{}, err
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || utf8.RuneCountInString(name) > skillMaxNameRunes {
		return SkillView{}, errInvalid("invalid_name", "技能名必填且不超过 64 字符")
	}
	if utf8.RuneCountInString(in.Description) > skillMaxDescRunes {
		return SkillView{}, errInvalid("invalid_description", "技能描述不超过 200 字符")
	}
	if utf8.RuneCountInString(in.Content) > skillMaxContentRunes {
		return SkillView{}, errInvalid("invalid_content", "技能正文不超过 32768 字符（超限请拆分）")
	}
	vis := strings.TrimSpace(in.Visibility)
	if vis == "" {
		vis = "workspace"
	}
	if vis != "workspace" && vis != "private" {
		return SkillView{}, errInvalid("invalid_visibility", "visibility 只能是 workspace|private")
	}
	var out sqlc.Skill
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		sk, err := q.CreateSkill(ctx, sqlc.CreateSkillParams{
			ID: ids.New(), WorkspaceID: wsID, Name: name,
			Description: in.Description, Content: in.Content, Visibility: vis,
			CreatedByType: optStr(sub.ActorType), CreatedBy: optStr(sub.ActorID),
		})
		if err != nil {
			if isUniqueViolation(err) {
				return errConflict("skill_name_taken", "同名技能已存在")
			}
			if isCheckViolation(err) {
				return errInvalid("invalid_skill_field", "技能字段取值不在枚举内")
			}
			return newError(httpStatusInternal, "create_skill", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, "skill.create", "skill", sk.ID, "", "",
			map[string]any{"name": sk.Name, "visibility": sk.Visibility}); err != nil {
			return err
		}
		out = sk
		return nil
	})
	if err != nil {
		return SkillView{}, err
	}
	return s.skillView(out, sub, true), nil
}

// ListSkills 列当前主体可见的技能（不带正文）。
func (s *Service) ListSkills(ctx context.Context, sub authz.Subject) ([]SkillView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "skill", ""); err != nil {
		return nil, err
	}
	rows, err := s.q().ListSkills(ctx, wsID)
	if err != nil {
		return nil, newError(httpStatusInternal, "list_skills", err.Error())
	}
	out := make([]SkillView, 0, len(rows))
	for _, r := range rows {
		if !skillVisibleTo(rowToSkill(r), sub) {
			continue
		}
		out = append(out, s.skillView(rowToSkill(r), sub, false))
	}
	return out, nil
}

// GetSkill 单条读取（带正文）；不可见按不存在处理，不给"存在但无权"的信号。
func (s *Service) GetSkill(ctx context.Context, sub authz.Subject, id string) (SkillView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return SkillView{}, err
	}
	if err := s.authorize(ctx, sub, "read", "skill", ""); err != nil {
		return SkillView{}, err
	}
	sk, err := s.q().GetSkill(ctx, sqlc.GetSkillParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SkillView{}, errNotFound("skill", id)
		}
		return SkillView{}, newError(httpStatusInternal, "get_skill", err.Error())
	}
	if !skillVisibleTo(sk, sub) {
		return SkillView{}, errNotFound("skill", id)
	}
	return s.skillView(sk, sub, true), nil
}

// PatchSkillInput 是 PATCH 的部分更新（nil = 不改该列；空串 = 显式清空）。
type PatchSkillInput struct {
	Description *string
	Content     *string
	Visibility  *string
}

// PatchSkill 更新技能内容/可见性并 revision+1；private 仅创建者/owner/admin 可改；
// 已绑定到任一 agent 的技能收紧到"真人创建者或 owner/admin"（MISON-46，见 boundSkillHumanEditor）。
func (s *Service) PatchSkill(ctx context.Context, sub authz.Subject, id string, in PatchSkillInput) (SkillView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return SkillView{}, err
	}
	if err := s.authorize(ctx, sub, "update", "skill", ""); err != nil {
		return SkillView{}, err
	}
	cur, err := s.q().GetSkill(ctx, sqlc.GetSkillParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SkillView{}, errNotFound("skill", id)
		}
		return SkillView{}, newError(httpStatusInternal, "get_skill", err.Error())
	}
	if !skillVisibleTo(cur, sub) {
		return SkillView{}, errNotFound("skill", id)
	}
	if cur.Visibility == "private" && !(skillAdminSubject(sub) || skillCreatedByMe(cur, sub)) {
		return SkillView{}, errForbidden("private_skill_creator_only", "private 技能仅创建者或空间管理员可编辑")
	}
	if in.Description != nil && utf8.RuneCountInString(*in.Description) > skillMaxDescRunes {
		return SkillView{}, errInvalid("invalid_description", "技能描述不超过 200 字符")
	}
	if in.Content != nil && utf8.RuneCountInString(*in.Content) > skillMaxContentRunes {
		return SkillView{}, errInvalid("invalid_content", "技能正文不超过 32768 字符（超限请拆分）")
	}
	if in.Visibility != nil {
		vis := strings.TrimSpace(*in.Visibility)
		if vis != "workspace" && vis != "private" {
			return SkillView{}, errInvalid("invalid_visibility", "visibility 只能是 workspace|private")
		}
		trimmed := vis
		in.Visibility = &trimmed
	}
	var out sqlc.Skill
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		// MISON-46：已被绑定的技能，正文就是被绑定 agent 每个后续 run 的输入。
		// 未绑定时维持原口径（create 自己的可改、成员可改 workspace 技能）。
		bound, berr := q.CountSkillBindings(ctx, sqlc.CountSkillBindingsParams{WorkspaceID: wsID, SkillID: id})
		if berr != nil {
			return newError(httpStatusInternal, "count_skill_bindings", berr.Error())
		}
		if bound > 0 && !boundSkillHumanEditor(cur, sub) {
			return errForbidden("bound_skill_creator_or_admin",
				"技能已绑定到 agent：正文是该 agent 后续 run 的输入，仅创建者或空间管理员真人可改（agent 不得改写已绑定口径；先由管理员解绑再改）")
		}
		sk, err := q.PatchSkill(ctx, sqlc.PatchSkillParams{
			WorkspaceID: wsID, ID: id,
			Description: in.Description, Content: in.Content, Visibility: in.Visibility,
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("skill", id)
			}
			if isCheckViolation(err) {
				return errInvalid("invalid_skill_field", "技能字段取值不在枚举内")
			}
			return newError(httpStatusInternal, "patch_skill", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, "skill.update", "skill", sk.ID, "", "",
			map[string]any{"name": sk.Name, "revision": sk.Revision}); err != nil {
			return err
		}
		out = sk
		return nil
	})
	if err != nil {
		return SkillView{}, err
	}
	return s.skillView(out, sub, true), nil
}

// DeleteSkill 软删技能（deleted_at）；空间语义下删除收紧到 Gate 的 delete verb
// （owner/admin、仅 user），与项目/预算等治理面一致。软删后绑定行保留但不再注入。
func (s *Service) DeleteSkill(ctx context.Context, sub authz.Subject, id string) (SkillView, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return SkillView{}, err
	}
	if err := s.authorize(ctx, sub, "delete", "skill", ""); err != nil {
		return SkillView{}, err
	}
	cur, err := s.q().GetSkill(ctx, sqlc.GetSkillParams{WorkspaceID: wsID, ID: id})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return SkillView{}, errNotFound("skill", id)
		}
		return SkillView{}, newError(httpStatusInternal, "get_skill", err.Error())
	}
	if !skillVisibleTo(cur, sub) {
		return SkillView{}, errNotFound("skill", id)
	}
	var out sqlc.Skill
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		sk, err := q.DeleteSkill(ctx, sqlc.DeleteSkillParams{WorkspaceID: wsID, ID: id})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("skill", id)
			}
			return newError(httpStatusInternal, "delete_skill", err.Error())
		}
		if _, err := s.appendAudit(ctx, tx, wsID, sub, "skill.delete", "skill", sk.ID, "", "",
			map[string]any{"name": sk.Name}); err != nil {
			return err
		}
		out = sk
		return nil
	})
	if err != nil {
		return SkillView{}, err
	}
	return s.skillView(out, sub, false), nil
}

// SetAgentSkills 整组替换 agent 的技能绑定：同事务删旧插新，原子生效。
// 任一 skill id 不存在/已软删 → 显式 400，旧绑定原样保留（不做静默剔除）。
// MISON-46：绑定写面走 authz.VerbSkillBind——只有 workspace owner/admin 的真人可写
// （agent/system 一律 403）。绑定决定该 agent 每个后续 run 读什么正文，与集成凭据、
// 验收门信任根同属治理面；实现 agent 若能改，就能给 Verifier 换一份自己写的口径。
func (s *Service) SetAgentSkills(ctx context.Context, sub authz.Subject, agentID string, skillIDs []string) error {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return err
	}
	if err := s.authorize(ctx, sub, authz.VerbSkillBind, "agent_skill_binding", agentID); err != nil {
		return err
	}
	if utf8.RuneCountInString(agentID) == 0 {
		return errInvalid("invalid_agent", "agent id 必填")
	}
	seen := make(map[string]bool, len(skillIDs))
	wantIDs := make([]string, 0, len(skillIDs))
	for _, raw := range skillIDs {
		sid := strings.TrimSpace(raw)
		if sid == "" {
			return errInvalid("invalid_skill_id", "技能 id 不能为空")
		}
		if seen[sid] {
			continue // 重复 id 幂等折叠，不算错
		}
		seen[sid] = true
		wantIDs = append(wantIDs, sid)
	}
	if len(wantIDs) > skillMaxBindingsPerAgent {
		return errInvalid("too_many_skills", "单 agent 绑定技能不超过 20 个")
	}
	err = s.wsTx(ctx, wsID, func(tx pgx.Tx, q *sqlc.Queries) error {
		if _, err := q.GetAgent(ctx, sqlc.GetAgentParams{WorkspaceID: wsID, ID: agentID}); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return errNotFound("agent", agentID)
			}
			return newError(httpStatusInternal, "get_agent", err.Error())
		}
		if len(wantIDs) > 0 {
			found, err := q.CountSkillsByID(ctx, sqlc.CountSkillsByIDParams{WorkspaceID: wsID, Column2: wantIDs})
			if err != nil {
				return newError(httpStatusInternal, "check_skills", err.Error())
			}
			ok := make(map[string]bool, len(found))
			for _, f := range found {
				ok[f] = true
			}
			for _, want := range wantIDs {
				if !ok[want] {
					return errInvalid("skill_not_found", "技能不存在或已删除: "+want)
				}
			}
			// private 技能的绑定收紧：非 admin 只能绑自己创建的。
			if !(skillAdminSubject(sub)) {
				for _, want := range wantIDs {
					sk, err := q.GetSkill(ctx, sqlc.GetSkillParams{WorkspaceID: wsID, ID: want})
					if err != nil {
						return newError(httpStatusInternal, "get_skill", err.Error())
					}
					if sk.Visibility == "private" && !skillCreatedByMe(sk, sub) {
						return errForbidden("private_skill_not_bindable", "private 技能仅创建者或空间管理员可绑定")
					}
				}
			}
		}
		if err := q.DeleteAgentSkills(ctx, sqlc.DeleteAgentSkillsParams{WorkspaceID: wsID, AgentID: agentID}); err != nil {
			return newError(httpStatusInternal, "replace_skills", err.Error())
		}
		if len(wantIDs) > 0 {
			if err := q.InsertAgentSkillBindings(ctx, sqlc.InsertAgentSkillBindingsParams{
				WorkspaceID: wsID, AgentID: agentID, SkillIds: wantIDs,
			}); err != nil {
				return newError(httpStatusInternal, "replace_skills", err.Error())
			}
		}
		_, aerr := s.appendAudit(ctx, tx, wsID, sub, "agent.skills_update", "agent", agentID, "", "",
			map[string]any{"skill_ids": wantIDs})
		return aerr
	})
	return err
}

// AgentSkillItem 是绑定视图条目（正文不外泄给列表；run 注入另有口径）。
type AgentSkillItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Revision int32  `json:"revision"`
}

// ListAgentSkills 读 agent 当前绑定（软删技能不显示；绑定变更只影响下一次 run 组装）。
func (s *Service) ListAgentSkills(ctx context.Context, sub authz.Subject, agentID string) ([]AgentSkillItem, error) {
	wsID, err := s.requireScope(sub)
	if err != nil {
		return nil, err
	}
	if err := s.authorize(ctx, sub, "read", "agent", ""); err != nil {
		return nil, err
	}
	rows, err := s.q().ListAgentSkillBindings(ctx, sqlc.ListAgentSkillBindingsParams{WorkspaceID: wsID, AgentID: agentID})
	if err != nil {
		return nil, newError(httpStatusInternal, "list_agent_skills", err.Error())
	}
	out := make([]AgentSkillItem, 0, len(rows))
	for _, r := range rows {
		out = append(out, AgentSkillItem{ID: r.ID, Name: r.Name, Revision: r.Revision})
	}
	return out, nil
}

// RunSkillRef 是一次 run 实际注入的技能引用（进 run.start 载荷与 daemon 日志）。
type RunSkillRef struct {
	ID       string
	Name     string
	Revision int32
	// Skipped 为 true 表示该条整条未注入（总预算耗尽）。
	Skipped bool
	// Truncated 为 true 表示正文被截。
	Truncated bool
}

// skillsSectionForRun 按绑定组装注入段：名字序、单条与总预算双上限、
// 超限截断/省略在文本里留显式标记，并以返回值为调用方打点（不静默）。
// 读取失败返回错误——静默少一段上下文等于把注入降级成"看起来做了"。
func (s *Service) skillsSectionForRun(ctx context.Context, wsID, agentID string) (section string, refs []RunSkillRef, truncated bool, err error) {
	rows, err := s.q().ListAgentSkills(ctx, sqlc.ListAgentSkillsParams{WorkspaceID: wsID, AgentID: agentID})
	if err != nil {
		return "", nil, false, newError(httpStatusInternal, "list_agent_skills", err.Error())
	}
	if len(rows) == 0 {
		return "", nil, false, nil
	}
	remaining := SkillsRunMaxTotalRunes
	var sb strings.Builder
	for _, r := range rows {
		head := "### 技能「" + r.Name + "」（revision " + strconv.Itoa(int(r.Revision)) + "）\n"
		reserve := utf8.RuneCountInString(head) + utf8.RuneCountInString(skillsTruncMark) + 32
		ref := RunSkillRef{ID: r.ID, Name: r.Name, Revision: r.Revision}
		if remaining <= reserve {
			ref.Skipped = true
			truncated = true
			refs = append(refs, ref)
			continue
		}
		body := r.Content
		capLeft := remaining - reserve
		budget := capLeft
		if budget > skillRunPerCapRunes {
			budget = skillRunPerCapRunes
		}
		if n := utf8.RuneCountInString(body); n > budget {
			body = truncateRunes(body, budget)
			body += "\n…" + skillsTruncMark + "\n"
			ref.Truncated = true
			truncated = true
		}
		sb.WriteString(head)
		sb.WriteString(body)
		sb.WriteString("\n")
		remaining -= reserve + utf8.RuneCountInString(body)
		refs = append(refs, ref)
	}
	section = sb.String()
	return section, refs, truncated, nil
}

func rowToSkill(r sqlc.ListSkillsRow) sqlc.Skill {
	return sqlc.Skill{
		ID: r.ID, WorkspaceID: r.WorkspaceID, Name: r.Name, Revision: r.Revision,
		Description: r.Description, Visibility: r.Visibility,
		CreatedByType: r.CreatedByType, CreatedBy: r.CreatedBy,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func truncateRunes(str string, max int) string {
	if max <= 0 {
		return ""
	}
	count := 0
	for i := range str {
		if count == max {
			return str[:i]
		}
		count++
	}
	return str
}
