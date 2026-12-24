package model

// v1.1 新增领域常量与结构体：派发模式、问题账本与架构师消息相关的枚举值。
//
// 这些取值与 SQLite 列值一一对应（groups.dispatch_mode、task_issues.status/
// source/severity），因此集中定义在此，避免字符串字面量在 db 与 dag 两层漂移。

// 派发模式（groups.dispatch_mode）。
const (
	// DispatchGated 表示逐波次人工确认后再派发下一批任务（默认值）。
	DispatchGated = "gated"

	// DispatchAuto 表示前置任务完成后由系统自动派发后置任务。
	DispatchAuto = "auto"
)

// 问题状态（task_issues.status）。
const (
	// IssueOpen 表示问题已登记但尚未处理。
	IssueOpen = "open"

	// IssueResolved 表示问题已在交付物中修复。
	IssueResolved = "resolved"

	// IssueWontfix 表示经架构师确认不做修改（保留记录备查）。
	IssueWontfix = "wontfix"
)

// 问题来源（task_issues.source），同时也是 issue_recorded 事件的 actor_role。
const (
	// IssueSourceArchitect 表示问题由架构师在评审中提出。
	IssueSourceArchitect = "architect"

	// IssueSourceExecutor 表示问题由执行器在施工中自行登记（如发现的后续清理项）。
	IssueSourceExecutor = "executor"
)

// 问题级别（task_issues.severity）。
const (
	// SeverityBlocker 表示必须先修复才能继续推进的阻塞项。
	SeverityBlocker = "blocker"

	// SeveritySuggestion 表示建议改进项，不阻塞当前交付。
	SeveritySuggestion = "suggestion"

	// SeverityDeferred 表示确认存在但延后到后续任务处理。
	SeverityDeferred = "deferred"
)

// TaskIssue 是挂在单个任务下的问题账本条目。
//
// IssueID 在任务内按 ISS-01、ISS-02…… 单调递增签发；账本只追加不删除，
// 因此「问题是否处理干净」可凭 status 字段完整回溯。
type TaskIssue struct {
	IssueID    string `json:"issue_id"`
	TaskID     string `json:"task_id"`
	GroupID    string `json:"group_id"`
	Source     string `json:"source"`
	Severity   string `json:"severity"`
	Location   string `json:"location"`
	Summary    string `json:"summary"`
	Status     string `json:"status"`
	Resolution string `json:"resolution"`
	CreatedAt  string `json:"created_at"`
	UpdatedAt  string `json:"updated_at"`
}

// IsValidIssueStatus 判断 status 是否为合法的问题状态取值。
func IsValidIssueStatus(status string) bool {
	switch status {
	case IssueOpen, IssueResolved, IssueWontfix:
		return true
	}
	return false
}

// IsValidIssueSource 判断 source 是否为合法的问题来源取值。
func IsValidIssueSource(source string) bool {
	switch source {
	case IssueSourceArchitect, IssueSourceExecutor:
		return true
	}
	return false
}

// IsValidSeverity 判断 severity 是否为合法的问题级别取值。
func IsValidSeverity(severity string) bool {
	switch severity {
	case SeverityBlocker, SeveritySuggestion, SeverityDeferred:
		return true
	}
	return false
}

// IsValidDispatchMode 判断 dispatchMode 是否为合法的派发模式取值。
func IsValidDispatchMode(dispatchMode string) bool {
	switch dispatchMode {
	case DispatchGated, DispatchAuto:
		return true
	}
	return false
}
