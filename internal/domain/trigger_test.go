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

func TestCoalesceOutcome(t *testing.T) {
	if CoalesceOutcome(true) != "coalesced" || CoalesceOutcome(false) != "queued" {
		t.Fatal("coalesce mapping wrong")
	}
}
