package domain

import (
	"errors"
	"sort"
	"testing"
)

// specEdges 是 SPEC-P1-03 §3 状态图上的全部有向边（唯一真相源）。
// 增删边必须同时改这张表和 runTransitions —— 全矩阵断言保证"跳步被拒"。
var specEdges = map[string][]string{
	RunQueued:      {RunClaimed, RunCoalesced, RunDeferred, RunCancelled},
	RunDeferred:    {RunQueued, RunCancelled},
	RunClaimed:     {RunPreparing, RunQueued, RunCancelling},
	RunPreparing:   {RunWorking, RunQueued, RunFailed, RunCancelling},
	RunWorking:     {RunWorking, RunInterrupted, RunReview, RunBlocked, RunFailed, RunOrphaned, RunCancelling},
	RunInterrupted: {RunWorking, RunReview, RunCancelling},
	RunReview:      {RunMerged, RunQueued},
	RunBlocked:     {RunQueued, RunCancelled},
	RunOrphaned:    {RunQueued, RunCancelling},
	RunCancelling:  {RunCancelled},
	RunFailed:      {RunQueued},
	RunMerged:      {},
	RunCancelled:   {},
	RunCoalesced:   {},
}

func allStates() []string {
	out := make([]string, 0, len(specEdges))
	for s := range specEdges {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// TestFullEdgeMatrix 逐对断言迁移表与 SPEC §3 完全一致：既不能少边也不能多边。
func TestFullEdgeMatrix(t *testing.T) {
	states := allStates()
	if len(states) != len(runTransitions) {
		t.Fatalf("state set mismatch: spec %d, impl %d", len(states), len(runTransitions))
	}
	for _, from := range states {
		for _, to := range states {
			want := false
			for _, e := range specEdges[from] {
				if e == to {
					want = true
					break
				}
			}
			if got := CanTransition(from, to); got != want {
				t.Errorf("CanTransition(%s,%s) = %v, want %v", from, to, got, want)
			}
		}
	}
}

// TestSkipStepRejected 显式覆盖越级推进。
func TestSkipStepRejected(t *testing.T) {
	bad := [][2]string{
		{RunQueued, RunReview},
		{RunQueued, RunWorking},
		{RunQueued, RunMerged},
		{RunPreparing, RunReview},
		{RunWorking, RunMerged},
		{RunBlocked, RunReview},
		{RunDeferred, RunReview},
		{RunOrphaned, RunReview},
		{RunFailed, RunMerged},
		{RunCancelling, RunReview},
		{RunMerged, RunQueued},
		{RunCancelled, RunQueued},
		{RunCoalesced, RunQueued},
		{RunReview, RunWorking},
		{RunReview, RunCancelling},
		{RunWorking, RunPreparing},
		{"bogus", RunWorking},
		{RunWorking, ""},
	}
	for _, p := range bad {
		if CanTransition(p[0], p[1]) {
			t.Errorf("expected illegal %s -> %s", p[0], p[1])
		}
	}
}

func TestLegalTransitions(t *testing.T) {
	ok := [][2]string{
		{RunQueued, RunClaimed},
		{RunQueued, RunCoalesced},
		{RunQueued, RunDeferred},
		{RunClaimed, RunPreparing},
		{RunPreparing, RunWorking},
		{RunWorking, RunWorking},
		{RunWorking, RunReview},
		{RunInterrupted, RunReview},
		{RunReview, RunMerged},
		{RunReview, RunQueued},
		{RunClaimed, RunQueued},
		{RunPreparing, RunQueued},
		{RunWorking, RunOrphaned},
		{RunOrphaned, RunQueued},
		{RunFailed, RunQueued},
		{RunWorking, RunCancelling},
		{RunPreparing, RunCancelling},
		{RunInterrupted, RunCancelling},
		{RunCancelling, RunCancelled},
	}
	for _, p := range ok {
		if !CanTransition(p[0], p[1]) {
			t.Errorf("expected legal %s -> %s", p[0], p[1])
		}
	}
}

func TestTerminalAndOccupied(t *testing.T) {
	for _, st := range []string{RunMerged, RunCancelled, RunCoalesced} {
		if !Terminal(st) {
			t.Errorf("%s should be terminal", st)
		}
	}
	for _, st := range []string{RunFailed, RunReview, RunQueued, RunCancelling} {
		if Terminal(st) {
			t.Errorf("%s must not be terminal", st)
		}
	}
	if !Occupied(RunWorking) || !Occupied(RunInterrupted) || Occupied(RunQueued) || Occupied(RunReview) {
		t.Error("occupied classification wrong")
	}
	if !NeedsLease(RunWorking) || NeedsLease(RunQueued) || NeedsLease(RunReview) {
		t.Error("lease requirement wrong")
	}
}

func TestUserOnlyAndEvidenceRules(t *testing.T) {
	if !UserOnly(RunReview, RunMerged) || !UserOnly(RunReview, RunQueued) || !UserOnly(RunWorking, RunMerged) {
		t.Error("review 出口与 merged 必须限 user")
	}
	if UserOnly(RunWorking, RunReview) || UserOnly(RunQueued, RunClaimed) {
		t.Error("运行中迁移不应限 user")
	}
	if !NeedsEvidence(RunReview) || NeedsEvidence(RunMerged) || NeedsEvidence(RunWorking) {
		t.Error("只有进 review 需要证据")
	}
}

func TestGuardRules(t *testing.T) {
	cases := []struct {
		name string
		in   GuardInput
		want string
	}{
		{"merge by user", GuardInput{From: RunReview, To: RunMerged, ActorType: ActorUser}, ""},
		{"merge by agent", GuardInput{From: RunReview, To: RunMerged, ActorType: ActorAgent}, "actor_not_allowed"},
		{"merge by agent, gate passed", GuardInput{From: RunReview, To: RunMerged, ActorType: ActorAgent, GateSatisfied: true}, ""},
		{"merge by agent, gate unsatisfied", GuardInput{From: RunReview, To: RunMerged, ActorType: ActorAgent, GateSatisfied: false}, "actor_not_allowed"},
		{"merge by system", GuardInput{From: RunReview, To: RunMerged, ActorType: ActorSys}, "actor_not_allowed"},
		{"reject by agent", GuardInput{From: RunReview, To: RunQueued, ActorType: ActorAgent, Attempt: 1, MaxAttempts: 3}, "actor_not_allowed"},
		// ADR-019 口径：验收门只放开 agent 的 review->merged 自合，打回仍是人的动作。
		{"reject by agent, gate passed", GuardInput{From: RunReview, To: RunQueued, ActorType: ActorAgent, Attempt: 1, MaxAttempts: 3, GateSatisfied: true}, "actor_not_allowed"},
		// MISON-39 返修：阻断结论的自动返修派发只开 review->queued 这一条口。
		{"reject by agent, gate reject authorized", GuardInput{From: RunReview, To: RunQueued, ActorType: ActorAgent, Attempt: 1, MaxAttempts: 3, GateRejectAuthorized: true}, ""},
		{"gate reject flag does not leak to merged", GuardInput{From: RunReview, To: RunMerged, ActorType: ActorAgent, Attempt: 1, MaxAttempts: 3, GateRejectAuthorized: true}, "actor_not_allowed"},
		{"reject by user", GuardInput{From: RunReview, To: RunQueued, ActorType: ActorUser, Attempt: 1, MaxAttempts: 3}, ""},
		{"review without evidence", GuardInput{From: RunWorking, To: RunReview, ActorType: ActorAgent}, "missing_evidence"},
		{"review with evidence", GuardInput{From: RunWorking, To: RunReview, ActorType: ActorAgent, HasEvidence: true}, ""},
		{"retry not flagged", GuardInput{From: RunFailed, To: RunQueued, ActorType: ActorAgent, Attempt: 1, MaxAttempts: 3}, "not_retryable"},
		{"retry exhausted", GuardInput{From: RunFailed, To: RunQueued, ActorType: ActorAgent, Retryable: true, Attempt: 3, MaxAttempts: 3}, "attempts_exhausted"},
		{"reject exhausted", GuardInput{From: RunReview, To: RunQueued, ActorType: ActorUser, Attempt: 3, MaxAttempts: 3}, "attempts_exhausted"},
		{"skip step", GuardInput{From: RunQueued, To: RunReview, ActorType: ActorUser}, "illegal_transition"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := Guard(c.in)
			if c.want == "" {
				if err != nil {
					t.Fatalf("expected pass, got %v", err)
				}
				return
			}
			var ge *GuardErr
			if !errors.As(err, &ge) {
				t.Fatalf("expected GuardErr %s, got %v", c.want, err)
			}
			if ge.Code != c.want {
				t.Fatalf("code = %s, want %s", ge.Code, c.want)
			}
		})
	}
}

func TestUnknownStateHandling(t *testing.T) {
	if IsState("") || IsState("whatever") {
		t.Error("unknown state must not be accepted")
	}
	if CanTransition("", "") || Guard(GuardInput{From: "", To: RunWorking}) == nil {
		t.Error("guard must reject unknown states")
	}
}

func TestNextStatesReturnsCopy(t *testing.T) {
	for _, st := range allStates() {
		got := NextStates(st)
		if len(got) != len(specEdges[st]) {
			t.Errorf("NextStates(%s) len = %d, want %d", st, len(got), len(specEdges[st]))
		}
		if len(got) > 0 {
			got[0] = "mutated"
			if NextStates(st)[0] == "mutated" {
				t.Errorf("NextStates(%s) leaked the internal slice", st)
			}
		}
	}
}
