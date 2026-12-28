package service

// MISON-50 P3-4（PR #33 三轮评审登记）：合并门 evaluateGateForAgentMerge 的
// mergeable 分支原先 `verr != nil || cur != r.VerifierAgentID` 一把吞——
// projectVerifierFor 除了「未配置」还会返回真实内部错（get_issue / get_project 非
// ErrNoRows），这类本该 500 重试的故障被并入「换绑撤销」报 409，
// gate_verifier_rebounded 的提示把排障方向带偏。修后口径与 pending 分支对齐：
// 内部错冒泡；「查到且不一致 / 未配置」才落 409。

import (
	"context"
	"testing"

	"github.com/superade/superade/internal/domain"
)

// mergeableAtCurrentHead 沿正路登记 critical PR 并由现行 Verifier 回写
// 「可合并」结论，返回 pr.ID。前置断言：此刻门是通的（排除"本来就合不动"假阳性）。
func mergeableAtCurrentHead(t *testing.T, gh *gateHarness) string {
	t.Helper()
	ctx := context.Background()
	_, _, pr := gh.toReview(m39CriticalFiles)
	req, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := gh.p.svc.RecordGateVerdict(ctx, gh.p.agent2, req.ID, GateVerdictInput{
		Verdict: domain.GateVerdictMergeable, Reason: "评审通过",
	}); err != nil {
		t.Fatalf("mergeable 结论: %v", err)
	}
	if _, merged, err := gh.p.svc.MergePR(ctx, gh.p.agent1, pr.ID, MergePRInput{Reason: "按结论合并"}); err != nil {
		t.Fatalf("结论有效时应可合并: %v", err)
	} else if merged.State != domain.RunMerged {
		t.Fatalf("run = %s", merged.State)
	}
	return pr.ID
}

// mergeableThen 在新现场登记 mergeable 结论（不做合并），供故障注入后判定。
func mergeableThen(t *testing.T, gh *gateHarness) string {
	t.Helper()
	ctx := context.Background()
	_, _, pr := gh.toReview(m39CriticalFiles)
	req, _, err := gh.p.svc.RequestGateReview(ctx, gh.p.agent1, pr.ID, GateRequestInput{})
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if _, err := gh.p.svc.RecordGateVerdict(ctx, gh.p.agent2, req.ID, GateVerdictInput{
		Verdict: domain.GateVerdictMergeable, Reason: "评审通过",
	}); err != nil {
		t.Fatalf("mergeable 结论: %v", err)
	}
	return pr.ID
}

func TestMison50MergeableBranchErrorSemantics(t *testing.T) {
	ctx := context.Background()

	t.Run("真实内部错冒泡 500 不吞成换绑 409", func(t *testing.T) {
		// 正向对照：结论有效时门是通的。
		gh := newGateHarness(t)
		mergeableAtCurrentHead(t, gh)

		// 换一个现场注入真实库故障：mergeable 分支里 GetIssue 正常、GetProject 报错
		// （DROP TABLE 后是 "relation does not exist"，非 ErrNoRows——测试独享 schema，
		// 不伤其它用例）。旧实现把它并入换绑语义报 409 gate_verifier_rebounded；
		// 修后必须按 get_project 500 冒泡，提示可重试方向正确。
		gh2 := newGateHarness(t)
		prID := mergeableThen(t, gh2)
		if _, err := gh2.p.pool.Exec(ctx, `DROP TABLE project CASCADE`); err != nil {
			t.Fatalf("drop project: %v", err)
		}
		if _, _, err := gh2.p.svc.MergePR(ctx, gh2.p.agent1, prID, MergePRInput{}); err == nil {
			t.Fatal("库读故障下不应放行合并")
		} else if se := mustSvcErr(t, err); se.Status != 500 || se.Code != "get_project" {
			t.Fatalf("内部错应冒泡为 500 get_project，实得 %d/%s（被吞成换绑 409 就带偏排障）", se.Status, se.Code)
		}
	})

	t.Run("未配置仍按换绑撤销落 409", func(t *testing.T) {
		// verifier_not_configured 是 fail closed 的业务冲突，不是内部错：
		// 合并门命中 mergeable 时项目清空了 Verifier，仍按「不信任旧结论」拒 409。
		gh := newGateHarness(t)
		prID := mergeableThen(t, gh)
		gh.bindVerifier("")
		if _, _, err := gh.p.svc.MergePR(ctx, gh.p.agent1, prID, MergePRInput{}); err == nil {
			t.Fatal("清空 Verifier 后旧 mergeable 不应放行")
		} else if se := mustSvcErr(t, err); se.Status != 409 || se.Code != "gate_verifier_rebounded" {
			t.Fatalf("未配置应落 409 gate_verifier_rebounded，实得 %d/%s", se.Status, se.Code)
		}
	})
}
