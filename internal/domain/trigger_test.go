package domain

import "testing"

func TestActionForMatchesSpecIntentTable(t *testing.T) {
	cases := []struct {
		intent Intent
		hasRun bool
		want   Action
	}{
		{IntentNotify, true, ActionNone},          // 仅留痕
		{IntentNotify, false, ActionNone},         //
		{IntentReadyToMerge, true, ActionNotify},  // 通知人，不起 run
		{IntentReadyToMerge, false, ActionNotify}, //
		{IntentAssign, false, ActionWake},         // 派活起 run
		{IntentAssign, true, ActionWake},          //
		{IntentPassOn, true, ActionWake},          // 移交后目标 agent 起 run
		{IntentLiveNote, true, ActionSteer},       // 运行中注入
		{IntentLiveNote, false, ActionWake},       // 没有可注入的 run → 退回普通触发
		{IntentInquire, true, ActionBlock},        // 提问阻塞等待
		{IntentInquire, false, ActionNotify},      // 无 run 可阻塞 → 留给人
		{Intent("unknown"), true, ActionNone},
	}
	for _, c := range cases {
		if got := ActionFor(c.intent, c.hasRun); got != c.want {
			t.Errorf("ActionFor(%s,%v) = %s, want %s", c.intent, c.hasRun, got, c.want)
		}
	}
}

func TestValidIntent(t *testing.T) {
	for _, ok := range []string{"notify", "inquire", "assign", "pass_on", "ready_to_merge", "live_note"} {
		if !ValidIntent(ok) {
			t.Errorf("intent %q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "yolo", "assign_run", "ASSIGN"} {
		if ValidIntent(bad) {
			t.Errorf("intent %q should be invalid", bad)
		}
	}
}

func TestSteerAllowed(t *testing.T) {
	if !SteerAllowed(RunWorking, 0, 0) {
		t.Fatal("working run with budget should accept steer")
	}
	if SteerAllowed(RunReview, 0, 0) || SteerAllowed(RunQueued, 0, 0) {
		t.Error("only working runs accept steer")
	}
	if SteerAllowed(RunWorking, SteerPerRunPerSource, 0) {
		t.Error("per-source quota exceeded must fall back")
	}
	if SteerAllowed(RunWorking, 0, SteerPerRunTotal) {
		t.Error("total quota exceeded must fall back")
	}
}

// TestSteerActorAllowed 钉住 MISON-46 的主体边界：运行中注入只放行"与本 run 相关"的
// 来源，否则实现方可以往第二路评审者的在跑 run 里塞原样文本。
func TestSteerActorAllowed(t *testing.T) {
	cases := []struct {
		name      string
		actorType string
		actorID   string
		runAgent  string
		want      bool
	}{
		{"人可对任何 run 注入", "user", "u1", "agent-1", true},
		{"agent 可注入自己的 run", "agent", "agent-1", "agent-1", true},
		{"agent 不得注入他人的 run", "agent", "agent-1", "agent-2", false},
		{"agent 空 id 不匹配任何 run", "agent", "", "agent-1", false},
		{"run 无归属 agent 时一律拒", "agent", "agent-1", "", false},
		{"未登记的 actor 类型 fail closed", "system", "sys-1", "agent-1", false},
		{"空 actor 类型 fail closed", "", "x", "agent-1", false},
	}
	for _, c := range cases {
		if got := SteerActorAllowed(c.actorType, c.actorID, c.runAgent); got != c.want {
			t.Errorf("%s: SteerActorAllowed(%q,%q,%q) = %v, want %v",
				c.name, c.actorType, c.actorID, c.runAgent, got, c.want)
		}
	}
}

func TestCoalesceOutcome(t *testing.T) {
	if CoalesceOutcome(true) != "coalesced" || CoalesceOutcome(false) != "queued" {
		t.Fatal("coalesce mapping wrong")
	}
}
