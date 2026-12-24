package service

// MISON-26（M5-I）inquire 阻塞边的行内留痕验收（真 PG，走状态机正门）：
// inquire 协作阻塞必须把 reason 写进 run.last_error_code——看板阻塞归因因此
// 只靠 run 行自证（trigger_outcome 与 issue_context 的同一 reason 早已有）。

import (
	"context"
	"testing"

	"github.com/superade/superade/internal/domain"
	"github.com/superade/superade/internal/store/sqlc"
)

func TestInquireBlockPersistsReasonCode(t *testing.T) {
	h := newHarness(t)
	h.svc = h.service(ciVerifier{accept: true})
	iss := h.issue(h.user, "")
	run, _ := h.enqueue(h.user, iss.ID, "agent-1")
	h.toWorking(run.ID)
	if _, err := h.svc.TransitionRun(context.Background(), h.admin, run.ID,
		TransitionInput{To: domain.RunBlocked, Reason: "inquire_awaiting_human", CollabDriven: true}); err != nil {
		t.Fatalf("collab block: %v", err)
	}
	got, err := h.q.GetRun(context.Background(), sqlc.GetRunParams{WorkspaceID: h.ws, ID: run.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != domain.RunBlocked || got.LastErrorCode == nil || *got.LastErrorCode != "inquire_awaiting_human" {
		t.Fatalf("blocked run = state %q last_error_code %v, want inquire_awaiting_human",
			got.State, derefStr(got.LastErrorCode))
	}
	// reason 空的迁移不得把行内既有码擦掉（COALESCE 语义回归钉）。
	if _, err := h.svc.TransitionRun(context.Background(), h.admin, run.ID,
		TransitionInput{To: domain.RunQueued, CollabDriven: true}); err != nil {
		t.Fatalf("resume: %v", err)
	}
	got, err = h.q.GetRun(context.Background(), sqlc.GetRunParams{WorkspaceID: h.ws, ID: run.ID})
	if err != nil {
		t.Fatal(err)
	}
	if got.LastErrorCode == nil || *got.LastErrorCode != "inquire_awaiting_human" {
		t.Fatalf("resume must not clear code, got %v", derefStr(got.LastErrorCode))
	}
}
