package domain

import "testing"

func TestLegalTransitions(t *testing.T) {
	ok := [][2]string{
		{RunQueued, RunClaimed},
		{RunWorking, RunReview},
		{RunReview, RunMerged},
		{RunReview, RunQueued},  // 打回返工
		{RunClaimed, RunQueued}, // 租约过期回收
		{RunWorking, RunCancelling},
		{RunPreparing, RunCancelling}, // Wave3 补：每活跃态可取消
		{RunOrphaned, RunQueued},
		{RunFailed, RunQueued},
	}
	for _, p := range ok {
		if !CanTransition(p[0], p[1]) {
			t.Errorf("expected legal %s -> %s", p[0], p[1])
		}
	}
}

func TestIllegalTransitions(t *testing.T) {
	bad := [][2]string{
		{RunMerged, RunQueued}, // 终态不可回退
		{RunCancelled, RunQueued},
		{RunQueued, RunReview},  // 不能跳步直入待评审
		{RunReview, RunWorking}, // 打回走 queued 不走 working
	}
	for _, p := range bad {
		if CanTransition(p[0], p[1]) {
			t.Errorf("expected illegal %s -> %s", p[0], p[1])
		}
	}
}

func TestTerminalAndOccupied(t *testing.T) {
	if !Terminal(RunMerged) || !Terminal(RunCancelled) {
		t.Error("merged/cancelled must be terminal")
	}
	if Terminal(RunFailed) {
		t.Error("failed is not terminal (retryable)")
	}
	if !Occupied(RunWorking) || Occupied(RunQueued) {
		t.Error("occupied classification wrong")
	}
}
