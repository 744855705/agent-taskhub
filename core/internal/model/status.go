// Package model 定义 TaskHub 核心层的领域类型、状态常量与哨兵错误。
//
// 该包不依赖任何存储或 IO 设施，db 与 dag 两层共用这里的类型定义，
// 避免状态字面量在多层之间重复出现而漂移。
package model

// TaskStatus 是任务状态机的状态取值。
//
// 状态跃迁的唯一合法入口是 dag.Engine 的各个方法，禁止在别处直接拼写字符串，
// 因此这里用自定义字符串类型而不是裸 string。
type TaskStatus string

// 任务状态常量，取值与 SQLite tasks.status 列一一对应。
const (
	StatusStaged          TaskStatus = "staged"
	StatusBlocked         TaskStatus = "blocked"
	StatusReady           TaskStatus = "ready"
	StatusPlanning        TaskStatus = "planning"
	StatusPendingApproval TaskStatus = "pending_approval"
	StatusPlanRejected    TaskStatus = "plan_rejected"
	StatusApproved        TaskStatus = "approved"
	StatusInProgress      TaskStatus = "in_progress"
	StatusPendingVerify   TaskStatus = "pending_verify"
	StatusRework          TaskStatus = "rework"
	StatusMerging         TaskStatus = "merging"
	StatusDone            TaskStatus = "done"
	StatusEscalated       TaskStatus = "escalated"
	StatusCancelled       TaskStatus = "cancelled"
)

// String 便于日志与事件负载直接打印状态。
func (s TaskStatus) String() string { return string(s) }

// IsActive 判断任务是否仍占用执行器（用于断言“同一任务不得被两个会话同时施工”）。
func (s TaskStatus) IsActive() bool {
	switch s {
	case StatusPlanning, StatusPendingApproval, StatusApproved, StatusInProgress, StatusPendingVerify, StatusMerging:
		return true
	}
	return false
}

// GroupStatus 是任务组的状态取值。
type GroupStatus string

// 任务组状态常量。
const (
	GroupStaged    GroupStatus = "staged"
	GroupRunning   GroupStatus = "running"
	GroupDone      GroupStatus = "done"
	GroupAbandoned GroupStatus = "abandoned"
)

// String 便于日志输出。
func (s GroupStatus) String() string { return string(s) }
