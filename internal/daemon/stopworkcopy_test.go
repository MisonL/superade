package daemon

// MISON-41 × MISON-40 的接缝（评审 N1）：取消/打断收口回执不一律按"终态即收"处理工作副本。

import (
	"testing"

	"github.com/superade/superade/internal/daemon/protocol"
)

func TestStopReclaimsWorkcopy(t *testing.T) {
	cases := []struct {
		name     string
		kind     string
		treeGone bool
		want     bool
	}{
		// 取消且进程树确认收干净：终态即收。
		{"cancel + tree_gone", protocol.TypeRunCancel, true, true},
		// tree_gone=false 的几种来源（no_record / timeout / SIGKILL 后仍有残留 / 非 unix kill）：
		// 那组进程可能还在写这份副本，不能删目录、摘 worktree 注册、删 run 分支。
		{"cancel + no_record", protocol.TypeRunCancel, false, false},
		{"cancel + timeout", protocol.TypeRunCancel, false, false},
		// 打断落非终态 interrupted：持有者可带同代次 epoch 续跑，孤儿重派也会复用同一 run 的副本，
		// 所以即便 tree_gone=true 也保留现场。
		{"interrupt + tree_gone", protocol.TypeRunInterrupt, true, false},
		{"interrupt + timeout", protocol.TypeRunInterrupt, false, false},
		// not_started（harness 还没起起来就收到取消）走同一条 cancel+tree_gone 分支。
		{"cancel/not_started + tree_gone", protocol.TypeRunCancel, true, true},
	}
	for _, tc := range cases {
		if got := stopReclaimsWorkcopy(tc.kind, tc.treeGone); got != tc.want {
			t.Errorf("%s: stopReclaimsWorkcopy(%q, %v) = %v, want %v",
				tc.name, tc.kind, tc.treeGone, got, tc.want)
		}
	}
}
