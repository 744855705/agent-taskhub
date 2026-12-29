package model

// Group 是任务组（锚定一个 Base Commit 的一批任务）的元数据。
//
// JSON tag 统一 snake_case，供 HTTP API 与 SSE 事件直接序列化。
type Group struct {
	GroupID           string `json:"group_id"`
	RepoPath          string `json:"repo_path"`
	BaseCommit        string `json:"base_commit"`
	IntegrationBranch string `json:"integration_branch"`
	Title             string `json:"title"`
	// Notes 是面向人类阅读的备注（可随时修改；Title 建组后严格只读不可改）。
	Notes string `json:"notes"`
	// Purpose / Goal / ImpactScope 是任务组详情页展示的三大核心元数据：
	// 具体目的、要达成的目标与影响面评估。
	Purpose     string `json:"purpose"`
	Goal        string `json:"goal"`
	ImpactScope string `json:"impact_scope"`
	// DesignDocPath 指向主仓内的原始总需求与设计定稿文档（如 .tasks/G261225-001-<slug>/DESIGN.md），
	// 让任务组详情与每个子任务详情都能直接对照最初拍板的原始需求。
	DesignDocPath string `json:"design_doc_path"`
	// ManifestPath 指向主仓内自包含交接文档（如 .tasks/G261225-001-<slug>/MANIFEST.md），
	// 保证任意空白新对话无需历史上下文即可完整启动与托管该任务组。
	ManifestPath string `json:"manifest_path"`
	// OwnerArchitect 是建组时锁定的发布架构师身份；建组后严格不可修改，也不提供接盘/转移入口。
	OwnerArchitect string `json:"owner_architect"`
	// DefaultExecutor 是组级默认目标执行器 ID；任务未显式指定 target_executor 时自动继承。
	DefaultExecutor string `json:"default_executor"`
	// DefaultModel / DefaultModelProvider / DefaultReasoningEffort 是组级默认模型与推理强度。
	DefaultModel           string      `json:"default_model"`
	DefaultModelProvider   string      `json:"default_model_provider"`
	DefaultReasoningEffort string      `json:"default_reasoning_effort"`
	Status                 GroupStatus `json:"status"`
	// DispatchMode 取值见 DispatchGated/DispatchAuto；旧库迁移后为 "gated"。
	DispatchMode string `json:"dispatch_mode"`
	// IsolationMode 是组级隔离模式，合法值见 IsolationWorktree/IsolationNone（空串表示未显式配置）。
	IsolationMode string `json:"isolation_mode,omitempty"`
	// MaxTokens / MaxDurationSec 是组级可选预算护栏；0 表示不限制。
	MaxTokens      int64  `json:"max_tokens,omitempty"`
	MaxDurationSec int64  `json:"max_duration_sec,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// Task 是单个任务的全量状态快照。
//
// DependsOn 不落 tasks 表，而是由 db 层从 task_deps 关联表拼装，
// 保证依赖关系只有一处真值来源。
type Task struct {
	TaskID      string     `json:"task_id"`
	GroupID     string     `json:"group_id"`
	Title       string     `json:"title"`
	Notes       string     `json:"notes"`
	Purpose     string     `json:"purpose"`
	Goal        string     `json:"goal"`
	ImpactScope string     `json:"impact_scope"`
	TaskDir     string     `json:"task_dir"`
	Status      TaskStatus `json:"status"`
	// ManualHold 是正交于 depends_on 的人工前置闸门：为 true 时即使无前置依赖或上游已全完成，
	// 也不会自动进入 ready，必须由人类在控制台或 CLI 显式点击「手动放行」后才解锁。
	ManualHold       bool     `json:"manual_hold"`
	ManualHoldReason string   `json:"manual_hold_reason"`
	ManualReleasedAt string   `json:"manual_released_at"`
	DependsOn        []string `json:"depends_on"`
	WorktreePath     string   `json:"worktree_path"`
	BranchName       string   `json:"branch_name"`
	Executor         string   `json:"executor"`
	// TargetExecutor 是任务定向路由目标执行器 ID；执行前必须显式选定。
	TargetExecutor string `json:"target_executor"`
	// TargetModel / TargetModelProvider / TargetReasoningEffort 是任务级目标模型与推理强度。
	TargetModel           string `json:"target_model"`
	TargetModelProvider   string `json:"target_model_provider"`
	TargetReasoningEffort string `json:"target_reasoning_effort"`
	SessionID             string `json:"session_id"`
	PlanRev               int    `json:"plan_rev"`
	ApprovalID            string `json:"approval_id"`
	ApprovedScopeJSON     string `json:"approved_scope_json"`
	PatchPath             string `json:"patch_path"`
	DeliveryReportPath    string `json:"delivery_report_path"`
	RejectCount           int    `json:"reject_count"`
	ReworkCount           int    `json:"rework_count"`
	MaxRejects            int    `json:"max_rejects"`
	MaxReworks            int    `json:"max_reworks"`
	LastSeq               int64  `json:"last_seq"`
	EscalationReason      string `json:"escalation_reason"`
	// EffectiveBaseCommit 记录本任务实际的基线提交：链式推进时等于上游任务的
	// merge_commit，首次派发时等于组 Base Commit，保证「从哪一版开工」可回溯。
	EffectiveBaseCommit string `json:"effective_base_commit"`
	// MergeCommit 记录本任务合并回集成分支后的提交 SHA（done 后才有值）。
	MergeCommit string `json:"merge_commit"`
	// ReportRev 是交付报告提交次数，每次 SubmitVerify 自增，便于识别被驳回后重交。
	ReportRev int `json:"report_rev"`
	// InputTokens / OutputTokens / CachedInputTokens 是正式任务累计 Token 用量。
	InputTokens       int64 `json:"input_tokens"`
	OutputTokens      int64 `json:"output_tokens"`
	CachedInputTokens int64 `json:"cached_input_tokens"`
	// LastFailureFingerprint / SameFailureStreak 记录最近一次失败指纹与连续命中次数。
	LastFailureFingerprint string `json:"last_failure_fingerprint,omitempty"`
	SameFailureStreak      int    `json:"same_failure_streak,omitempty"`
	// ScopeCheckJSON 保存最近一次确定性 Scope/Guardrail 校验结果 JSON。
	ScopeCheckJSON string `json:"scope_check_json,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

// PlanSubmission 是执行器提交的施工计划（双闸门第一道闸门的输入）。
//
// Files/Commands 即授权范围（approved_scope）的原始素材，审批通过后整份计划会
// 以 JSON 形式快照进 task.approved_scope_json，执行器只能在该快照范围内施工。
type PlanSubmission struct {
	Files    []string `json:"files"`
	Commands []string `json:"commands"`
	Summary  string   `json:"summary"`
	Rollback string   `json:"rollback"`
}

// Approval 是一次计划送审/裁决记录，每次 submit-plan 追加一条。
//
// PlanRev 单调递增且与 Task.PlanRev 同步，避免复用旧授权。
type Approval struct {
	ApprovalID string `json:"approval_id"`
	TaskID     string `json:"task_id"`
	PlanRev    int    `json:"plan_rev"`
	PlanJSON   string `json:"plan_json"`
	Decision   string `json:"decision"`
	Reason     string `json:"reason"`
	DecidedAt  string `json:"decided_at"`
	CreatedAt  string `json:"created_at"`
}

// Event 是全局单调递增的审计事件（events.seq 为 SQLite AUTOINCREMENT 主键）。
//
// GroupID/TaskID 允许为空：GroupID 为空表示跨组事件（如守护进程心跳），
// 归组失败时至少保证 seq 单调性不被破坏。
type Event struct {
	Seq         int64  `json:"seq"`
	GroupID     string `json:"group_id"`
	TaskID      string `json:"task_id"`
	EventType   string `json:"event_type"`
	PayloadJSON string `json:"payload_json"`
	ActorRole   string `json:"actor_role"`
	CreatedAt   string `json:"created_at"`
}

// Observer 是 watch 会话的在线记录，用于看板展示 🟢 监听中 / ⚪ 已休眠。
type Observer struct {
	ObserverID    string `json:"observer_id"`
	TaskID        string `json:"task_id"`
	Kind          string `json:"kind"`
	PID           int    `json:"pid"`
	SessionID     string `json:"session_id"`
	Status        string `json:"status"`
	ConnectedAt   string `json:"connected_at"`
	LastHeartbeat string `json:"last_heartbeat"`
}

// NotificationDelivery 是一条出站推送投递台账记录（保留最近 200 条）。
type NotificationDelivery struct {
	ID        int64  `json:"id"`
	EventSeq  int64  `json:"event_seq"`
	EventType string `json:"event_type"`
	Channel   string `json:"channel"`
	Target    string `json:"target"`
	Success   bool   `json:"success"`
	ErrorCode string `json:"error_code"`
	ErrorMsg  string `json:"error_msg"`
	CreatedAt string `json:"created_at"`
}
