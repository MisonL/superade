package domain

// 协作意图与唤醒语义（SPEC-P1-03 §5/§7）。这张表是"谁会被叫醒"的唯一真相源，
// trigger-preview 与发布后的 trigger_outcome 都必须由它推导，否则预览与实际不一致。

// Intent 是评论声明的协作意图。
type Intent string

const (
	IntentNotify       Intent = "notify"
	IntentInquire      Intent = "inquire"
	IntentAssign       Intent = "assign"
	IntentPassOn       Intent = "pass_on"
	IntentReadyToMerge Intent = "ready_to_merge"
	IntentLiveNote     Intent = "live_note"
)

// Action 是意图落到目标上的动作。
type Action string

const (
	ActionWake   Action = "wake"   // 起新 run
	ActionSteer  Action = "steer"  // 注入运行中的 run
	ActionBlock  Action = "block"  // 阻塞等待人回答
	ActionNotify Action = "notify" // 只通知人，不起 run
	ActionNone   Action = "none"   // 仅留痕
)

// steer 额度（SPEC-P1-03 §7）：超限退回普通触发，避免长 run 被注满。
const (
	SteerPerRunPerSource = 5
	SteerPerRunTotal     = 20
)

// ValidIntent 报告 intent 是否在自拟词表内。
func ValidIntent(s string) bool {
	switch Intent(s) {
	case IntentNotify, IntentInquire, IntentAssign, IntentPassOn, IntentReadyToMerge, IntentLiveNote:
		return true
	}
	return false
}

// ActionFor 把意图映射成"对 agent 目标"的默认动作。
func ActionFor(intent Intent, hasTargetRun bool) Action {
	switch intent {
	case IntentAssign, IntentPassOn:
		return ActionWake
	case IntentLiveNote:
		if hasTargetRun {
			return ActionSteer
		}
		return ActionWake // 没有可注入的 run：退回普通触发
	case IntentInquire:
		if hasTargetRun {
			return ActionBlock
		}
		return ActionNotify // 没有运行中的 run：问题留给人看
	case IntentReadyToMerge:
		return ActionNotify
	case IntentNotify:
		return ActionNone
	default:
		return ActionNone
	}
}

// SteerAllowed 报告能否把 live_note 注入某个 run：必须运行中且未超额。
func SteerAllowed(runState string, perSource, total int) bool {
	if runState != RunWorking {
		return false
	}
	return perSource < SteerPerRunPerSource && total < SteerPerRunTotal
}

// SteerActorAllowed 报告 actor 是不是这条 run 的"相关方"（MISON-46）：
//   - 人（user）可以对任何 run 注入——协作意见本就来自人；
//   - agent 只能注入自己名下的 run。跨 agent 的注入会让实现方趁第二路评审者的
//     run 在跑时塞原样文本，结论仍署评审者的名，判断的内容却是实现方写的；
//   - 其他类型（system 等）没登记，fail closed。
func SteerActorAllowed(actorType, actorID, runAgentID string) bool {
	switch actorType {
	case "user":
		return true
	case "agent":
		return actorID != "" && runAgentID != "" && actorID == runAgentID
	default:
		return false
	}
}

// CoalesceOutcome 决定入队结果：同线程同基线已有未终态 run 时并入，不另起。
func CoalesceOutcome(hasActiveRun bool) string {
	if hasActiveRun {
		return "coalesced"
	}
	return "queued"
}
