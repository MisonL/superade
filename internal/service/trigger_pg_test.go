package service

import (
	"context"
	"testing"

	"github.com/superade/superade/internal/domain"
)

// TestCommentAssignQueuesRunAndPersistsOutcome 覆盖评论触发 → run 入队 → trigger_outcome 落库。
func TestCommentAssignQueuesRunAndPersistsOutcome(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)

	res, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "@Ada 看下这个", Intent: string(domain.IntentAssign),
		Mentions: []MentionInput{{Kind: "agent", ID: "agent-1"}},
	})
	if err != nil {
		t.Fatalf("comment: %v", err)
	}
	if len(res.Runs) != 1 || res.Runs[0].State != domain.RunQueued {
		t.Fatalf("runs = %+v", res.Runs)
	}
	if len(res.Outcomes) != 1 {
		t.Fatalf("outcomes = %+v", res.Outcomes)
	}
	o := res.Outcomes[0]
	if o.Outcome != "queued" || o.Intent != string(domain.IntentAssign) || o.TargetID != "agent-1" {
		t.Fatalf("outcome = %+v", o)
	}
	// run 反向记录了触发评论
	if res.Runs[0].TriggerCommentID == nil || *res.Runs[0].TriggerCommentID != res.Comment.ID {
		t.Fatalf("run.trigger_comment_id = %v", res.Runs[0].TriggerCommentID)
	}
	rows, err := h.svc.ListTriggerOutcomesByComment(ctx, h.user, res.Comment.ID)
	if err != nil || len(rows) != 1 || rows[0].ID != o.ID {
		t.Fatalf("list outcomes = %+v err=%v", rows, err)
	}
	// 同线程再派同一 agent：并入而非另起（coalesced）
	again, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "再催一次", Intent: string(domain.IntentAssign),
		Mentions: []MentionInput{{Kind: "agent", ID: "agent-1"}},
	})
	if err != nil {
		t.Fatalf("second comment: %v", err)
	}
	if len(again.Outcomes) != 1 || again.Outcomes[0].Outcome != "coalesced" {
		t.Fatalf("expected coalesced, got %+v", again.Outcomes)
	}
	if derefStr(again.Outcomes[0].ReasonCode) != "duplicate_active_run" {
		t.Fatalf("reason = %s", derefStr(again.Outcomes[0].ReasonCode))
	}
	h.events(h.ws)
}

// TestCommentLiveNoteSteers 覆盖 live_note 注入运行中的 run，以及额度用尽后的拒绝。
func TestCommentLiveNoteSteers(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	epoch := h.toWorking(run.ID)

	for i := 0; i < domain.SteerPerRunPerSource; i++ {
		res, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
			IssueID: iss.ID, Content: "补充：金额取税后", Intent: string(domain.IntentLiveNote),
			SteerRunID: run.ID, Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
		})
		if err != nil {
			t.Fatalf("steer %d: %v", i, err)
		}
		if len(res.Outcomes) != 1 || res.Outcomes[0].Outcome != "steered" {
			t.Fatalf("steer outcome = %+v", res.Outcomes)
		}
	}
	// 超额：每来源上限 5
	if se := mustSvcErr(t, runErr(h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "第六条", Intent: string(domain.IntentLiveNote),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	}))); se.Status != 409 || se.Code != "steer_not_allowed" {
		t.Fatalf("over quota: %d/%s", se.Status, se.Code)
	}
	// 转录里能看到注入的 live_note（run_event 不入哈希链）
	evs, err := h.svc.ListRunEvents(ctx, h.user, run.ID, 50, 0)
	if err != nil || len(evs) != domain.SteerPerRunPerSource {
		t.Fatalf("transcript = %d err=%v", len(evs), err)
	}
	for _, e := range evs {
		if e.Kind != "live_note" {
			t.Fatalf("event kind = %s", e.Kind)
		}
	}
	if _, err := h.svc.TransitionRun(ctx, h.agent1, run.ID,
		TransitionInput{To: domain.RunInterrupted, LeaseEpoch: epoch}); err != nil {
		t.Fatal(err)
	}
	h.events(h.ws)
}

// TestCommentInquireBlocksRun 覆盖 inquire：run 进 blocked 并留 outcome。
func TestCommentInquireBlocksRun(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)

	res, err := h.svc.CreateComment(ctx, h.agent1, CreateCommentInput{
		IssueID: iss.ID, Content: "口径按自然月还是账期月？", Intent: string(domain.IntentInquire),
		Mentions: []MentionInput{{Kind: "run", ID: run.ID}},
	})
	if err != nil {
		t.Fatalf("inquire: %v", err)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Outcome != "blocked" {
		t.Fatalf("outcomes = %+v", res.Outcomes)
	}
	if got, _ := h.svc.GetRun(ctx, h.user, run.ID); got.State != domain.RunBlocked {
		t.Fatalf("state = %s, want blocked", got.State)
	}
	// 答复后可续跑
	if _, err := h.svc.TransitionRun(ctx, h.user, run.ID, TransitionInput{To: domain.RunQueued}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	h.events(h.ws)
}

// TestNotifyDoesNotWake 覆盖 notify/ready_to_merge 不起 run（SPEC §5 的唤醒三分法）。
func TestNotifyDoesNotWake(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	for _, intent := range []string{string(domain.IntentNotify), string(domain.IntentReadyToMerge)} {
		res, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
			IssueID: iss.ID, Content: "同步一下", Intent: intent,
			Mentions: []MentionInput{{Kind: "agent", ID: "agent-1"}},
		})
		if err != nil {
			t.Fatalf("%s: %v", intent, err)
		}
		if len(res.Runs) != 0 || len(res.Outcomes) != 0 {
			t.Fatalf("%s should not wake anyone: runs=%d outcomes=%d", intent, len(res.Runs), len(res.Outcomes))
		}
	}
	// 评论本身仍进了事件脊柱
	evs := h.events(h.ws)
	n := 0
	for _, e := range evs {
		if e.Verb == "comment.create" {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("comment.create events = %d, want 2", n)
	}
}

// TestPassOnMovesOwnership 覆盖 pass_on：改派、原 agent 的 run 被取消、新 agent 起 run。
func TestPassOnMovesOwnership(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	old, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(old.ID)

	res, err := h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "这块你来接", Intent: string(domain.IntentPassOn),
		Mentions: []MentionInput{{Kind: "agent", ID: "agent-2"}},
	})
	if err != nil {
		t.Fatalf("pass_on: %v", err)
	}
	if len(res.Outcomes) != 1 || res.Outcomes[0].Outcome != "passed_on" {
		t.Fatalf("outcomes = %+v", res.Outcomes)
	}
	if got, _ := h.svc.GetIssue(ctx, h.user, iss.ID); got.AssigneeID == nil || *got.AssigneeID != "agent-2" {
		t.Fatalf("assignee = %v", got.AssigneeID)
	}
	// 原 agent 的 run 被取消（cancelling 等 ack，或 queued 直接 cancelled）
	if got, _ := h.svc.GetRun(ctx, h.user, old.ID); got.State == domain.RunWorking {
		t.Fatalf("old run still working: %s", got.State)
	}
	// 新 agent 起了 run
	if len(res.Runs) != 1 || res.Runs[0].AgentID != "agent-2" {
		t.Fatalf("new run = %+v", res.Runs)
	}
	h.events(h.ws)
}

// TestCommentIntentValidation 覆盖非法 intent / mention 类型的参数校验。
func TestCommentIntentValidation(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	iss := h.issue(h.user, h.project().ID)
	if se := mustSvcErr(t, runErr(h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "x", Intent: "yolo"}))); se.Status != 400 {
		t.Fatalf("bad intent status = %d", se.Status)
	}
	if se := mustSvcErr(t, runErr(h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "x", Intent: string(domain.IntentAssign),
		Mentions: []MentionInput{{Kind: "webhook", ID: "z"}}}))); se.Status != 400 {
		t.Fatalf("bad mention kind status = %d", se.Status)
	}
	if se := mustSvcErr(t, runErr(h.svc.CreateComment(ctx, h.user, CreateCommentInput{
		IssueID: iss.ID, Content: "x", Intent: string(domain.IntentAssign),
		Mentions: []MentionInput{{Kind: "agent", ID: "ghost"}}}))); se.Status != 404 {
		t.Fatalf("unknown agent status = %d", se.Status)
	}
}
