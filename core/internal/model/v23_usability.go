package model

// v2.3 正式任务成本、阶段耗时与效能度量领域类型。
//
// 这些字段与 groups/tasks 表新增列一一对应，供 HTTP API 与 Web 控制台直接序列化，
// 避免统计口径在 server 与 dag 层重复实现。

// 组级隔离模式（groups.isolation_mode）。
const (
	IsolationWorktree = "worktree"
	IsolationNone     = "none"
)

// IsValidIsolationMode 判断隔离模式是否合法：空串（未显式配置）、worktree、none。
func IsValidIsolationMode(mode string) bool {
	switch mode {
	case "", IsolationWorktree, IsolationNone:
		return true
	}
	return false
}

// TaskUsage 是单个任务（或聚合维度）的 Token 用量。
type TaskUsage struct {
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
}

// TaskStageDurations 是任务各阶段耗时（秒）。
type TaskStageDurations struct {
	PlanningSec     int64 `json:"planning_sec"`
	WaitApprovalSec int64 `json:"wait_approval_sec"`
	ExecutionSec    int64 `json:"execution_sec"`
	WaitVerifySec   int64 `json:"wait_verify_sec"`
	ReworkSec       int64 `json:"rework_sec"`
	TotalSec        int64 `json:"total_sec"`
}

// TaskMetrics 是单个任务的成本、阶段耗时与质量快照。
type TaskMetrics struct {
	TaskID      string             `json:"task_id"`
	GroupID     string             `json:"group_id"`
	Title       string             `json:"title"`
	Status      TaskStatus         `json:"status"`
	Usage       TaskUsage          `json:"usage"`
	Stages      TaskStageDurations `json:"stages"`
	RejectCount int                `json:"reject_count"`
	ReworkCount int                `json:"rework_count"`
	NudgeCount  int                `json:"nudge_count"`
	FirstPass   bool               `json:"first_pass"`
}

// GroupMetrics 是任务组级效能与成本聚合。
type GroupMetrics struct {
	GroupID          string        `json:"group_id"`
	Title            string        `json:"title"`
	Status           GroupStatus   `json:"status"`
	TotalTasks       int           `json:"total_tasks"`
	DoneTasks        int           `json:"done_tasks"`
	FirstPassTasks   int           `json:"first_pass_tasks"`
	FirstPassRate    float64       `json:"first_pass_rate"`
	TotalRejects     int           `json:"total_rejects"`
	TotalReworks     int           `json:"total_reworks"`
	TotalNudges      int           `json:"total_nudges"`
	Usage            TaskUsage     `json:"usage"`
	AvgTaskSec       int64         `json:"avg_task_sec"`
	TotalDurationSec int64         `json:"total_duration_sec"`
	BudgetExceeded   bool          `json:"budget_exceeded"`
	BudgetReason     string        `json:"budget_reason,omitempty"`
	Tasks            []TaskMetrics `json:"tasks"`
}

// OverviewMetrics 是全局（或按架构师作用域）的效能与成本总览。
type OverviewMetrics struct {
	TotalGroups     int       `json:"total_groups"`
	ActiveGroups    int       `json:"active_groups"`
	DoneGroups      int       `json:"done_groups"`
	AbandonedGroups int       `json:"abandoned_groups"`
	TotalTasks      int       `json:"total_tasks"`
	DoneTasks       int       `json:"done_tasks"`
	FirstPassRate   float64   `json:"first_pass_rate"`
	TotalRejects    int       `json:"total_rejects"`
	TotalReworks    int       `json:"total_reworks"`
	TotalNudges     int       `json:"total_nudges"`
	TaskUsage       TaskUsage `json:"task_usage"`
	HelperRuns      int       `json:"helper_runs"`
	HelperUsage     TaskUsage `json:"helper_usage"`
}
