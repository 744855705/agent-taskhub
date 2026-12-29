// Package dag 实现 TaskHub 的任务组依赖图（Kahn 环检测）、双闸门审批状态机
// 与 >3 次打回/返工的升级熔断。
//
// 所有写操作都在单个 SQLite 事务内完成「状态跃迁 + 事件追加」，断电不留半态。
package dag

import (
	"github.com/744855705/agent-taskhub/core/internal/db"
)

// 默认阈值：打回/返工「超过」该次数即熔断转 escalated（即第 4 次触发）。
const (
	defaultMaxRejects = 3
	defaultMaxReworks = 3
)

// 事件类型常量，集中管理便于 SSE/推送侧按名字订阅。
const (
	eventGroupCreated    = "group_created"
	eventGroupStarted    = "group_started"
	eventGroupDone       = "group_done"
	eventGroupAbandoned  = "group_abandoned"
	eventGroupUpdated    = "group_updated"
	eventGroupDeleted    = "group_deleted"
	eventTaskClaimed     = "task_claimed"
	eventTaskUnlocked    = "task_unlocked"
	eventPlanSubmitted   = "plan_submitted"
	eventPlanApproved    = "plan_approved"
	eventPlanRejected    = "plan_rejected"
	eventExecutionStart  = "execution_started"
	eventVerifySubmitted = "verify_submitted"
	eventReworkRequested = "rework_requested"
	eventMergeStarted    = "merge_started"
	eventMergeReverted   = "merge_reverted"
	eventTaskDone        = "task_done"
	eventTaskEscalated   = "task_escalated"
	eventTaskCancelled   = "task_cancelled"
	eventTaskUpdated     = "task_updated"

	// v1.1 新增事件：动态追加任务、链式基线派发、问题账本与架构师自由消息。
	eventTaskAdded        = "task_added"
	eventTaskDispatched   = "task_dispatched"
	eventIssueRecorded    = "issue_recorded"
	eventIssueUpdated     = "issue_updated"
	eventArchitectMessage = "architect_message"
	// v1.2 新增事件：托管会话运行态、自动/手动抽动、停摆熔断与托管问答闭环。
	eventSessionStateUpdated = "session_state_updated"
	eventSessionNudged       = "session_nudged"
	eventSessionStalled      = "session_stalled"
	eventExecutorQuestion    = "executor_question"
	eventQuestionAnswered    = "question_answered"
	// v1.4 新增事件：人工前置闸门（手动 Block、手动放行、上游已就绪等待人工放行）、轻量进度汇报与强制急停。
	eventTaskManualHeld        = "task_manual_held"
	eventTaskManualReleased    = "task_manual_released"
	eventTaskManualGateWaiting = "task_manual_gate_waiting"
	eventTaskProgress          = "task_progress"
	eventSessionInterrupted    = "session_interrupted"
)

// Engine 是 DAG 状态机的唯一入口；零值不可用，必须经 NewEngine 构造。
type Engine struct {
	store *db.Store
}

// NewEngine 绑定持久层；store 为 nil 时所有方法都会返回明确错误而不是 panic。
func NewEngine(store *db.Store) *Engine {
	return &Engine{store: store}
}

// CreateTaskInput 描述建组时提交的单个任务。
type CreateTaskInput struct {
	TaskID           string
	Title            string
	Notes            string
	Purpose          string
	Goal             string
	ImpactScope      string
	ManualHold       bool
	ManualHoldReason string
	TaskDir          string
	// TargetExecutor / TargetModel / TargetModelProvider / TargetReasoningEffort 为空时继承组默认值。
	TargetExecutor        string
	TargetModel           string
	TargetModelProvider   string
	TargetReasoningEffort string
	DependsOn             []string
	MaxRejects            int
	MaxReworks            int
}

// CreateGroupInput 描述一次建组请求。
type CreateGroupInput struct {
	GroupID           string
	RepoPath          string
	BaseCommit        string
	IntegrationBranch string
	Title             string
	Notes             string
	Purpose           string
	Goal              string
	ImpactScope       string
	DesignDocPath     string
	ManifestPath      string
	// OwnerArchitect 建组后锁定不可改；为空时由 HTTP 层按调用方身份回填。
	OwnerArchitect string
	// DefaultExecutor / DefaultModel / DefaultModelProvider / DefaultReasoningEffort 为组级默认执行配置。
	DefaultExecutor        string
	DefaultModel           string
	DefaultModelProvider   string
	DefaultReasoningEffort string
	// DispatchMode 为空时按 model.DispatchGated 建组；非空且不是
	// "gated"/"auto" 会被拒绝（见 CreateGroup）。
	DispatchMode string
	// IsolationMode 为空或 worktree/none，非法值会被拒绝（见 CreateGroup）。
	IsolationMode string
	// MaxTokens / MaxDurationSec 是组级可选预算护栏；0 表示不限制。
	MaxTokens      int64
	MaxDurationSec int64
	Tasks          []CreateTaskInput
}

// StartGroupOptions 描述启动任务组时可选的基线与执行配置覆盖。
type StartGroupOptions struct {
	BaseCommit             string
	DefaultExecutor        string
	DefaultModel           string
	DefaultModelProvider   string
	DefaultReasoningEffort string
}
