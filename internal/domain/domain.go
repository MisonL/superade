package domain

import "time"

// ID 是所有领域对象使用的字符串主键（ULID 形态由 store 层生成；此处保持无依赖）。
type ID string

// StatusCategory 描述生命周期分类，与 SPEC-P1-03 对齐。
type StatusCategory int

const (
	CatUnstarted StatusCategory = iota
	CatStarted
	CatDone
	CatCancelled
)

// Run 状态：见 SPEC-P1-03 §3。
const (
	RunQueued      = "queued"
	RunClaimed     = "claimed"
	RunPreparing   = "preparing"
	RunWorking     = "working"
	RunInterrupted = "interrupted"
	RunReview      = "review"
	RunBlocked     = "blocked"
	RunDeferred    = "deferred"
	RunCancelling  = "cancelling"
	RunCancelled   = "cancelled"
	RunOrphaned    = "orphaned"
	RunFailed      = "failed"
	RunMerged      = "merged"
)

// Issue / Actor / Evidence 等最小类型，供上层与测试使用。
type ActorType string

const (
	ActorUser  ActorType = "user"
	ActorAgent ActorType = "agent"
	ActorSys   ActorType = "system"
)

// Evidence 是产出证据（run.done 携带），服务端独立核验，不接受 agent 自证为唯一来源。
type Evidence struct {
	HeadSHA     string
	TestCmd     string
	TestExit    int
	HasTest     bool
	LogHash     string
	CIRef       string
	VerifiedBy  string // vcs_ci | daemon_isolated | human_override
	CollectedAt time.Time
}
