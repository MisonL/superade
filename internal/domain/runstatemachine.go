package domain

// runTransitions 是 SPEC-P1-03 §3 的权威迁移表（含取消优先、终态、重派）。
var runTransitions = map[string][]string{
	RunQueued:      {RunClaimed, RunDeferred, RunCancelling, RunCancelled},
	RunClaimed:     {RunPreparing, RunQueued, RunCancelling}, // lease 过期回收 -> queued
	RunPreparing:   {RunWorking, RunQueued, RunFailed, RunCancelling},
	RunWorking:     {RunReview, RunBlocked, RunInterrupted, RunQueued, RunFailed, RunCancelling},
	RunInterrupted: {RunWorking, RunReview, RunQueued, RunCancelling},
	RunReview:      {RunMerged, RunQueued, RunBlocked}, // merged 需仅 actor=user；queued=打回返工
	RunBlocked:     {RunQueued, RunCancelling},
	RunDeferred:    {RunQueued, RunCancelled},
	RunCancelling:  {RunCancelled},
	RunOrphaned:    {RunQueued, RunCancelled},
	RunFailed:      {RunQueued, RunCancelled}, // retryable 且换因且 attempt<max 才 ->queued；终态由调用方置
}

// CanTransition 报告 from -> to 是否为合法迁移。
func CanTransition(from, to string) bool {
	for _, t := range runTransitions[from] {
		if t == to {
			return true
		}
	}
	return false
}

// Terminal 报告某 run 状态是否为终态（不可再迁移）。
func Terminal(state string) bool {
	switch state {
	case RunMerged, RunCancelled:
		return true
	default:
		return false
	}
}

// Occupied 报告该状态是否占用某 agent/runtime（需租约/取消 ack/租约过期回收）。
func Occupied(state string) bool {
	switch state {
	case RunClaimed, RunPreparing, RunWorking, RunInterrupted:
		return true
	default:
		return false
	}
}
