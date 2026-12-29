package model

// v2.2 Helper 打杂控制面领域类型与常量。
//
// Helper 路由与运行记录独立于正式任务表，绝不侵入 groups/tasks/approvals。

// HelperKind 是 Helper 调用类型。
const (
	HelperKindInspect = "inspect"
	HelperKindReview  = "review"
	HelperKindTest    = "test"
	HelperKindTriage  = "triage"
)

// IsValidHelperKind 判断调用类型是否受支持。
func IsValidHelperKind(kind string) bool {
	switch kind {
	case HelperKindInspect, HelperKindReview, HelperKindTest, HelperKindTriage:
		return true
	}
	return false
}

// HelperExecMode 是执行模式。
const (
	HelperExecModeReadonly = "readonly"
	HelperExecModeTest     = "test"
)

// HelperRunStatus 是运行记录状态机取值。
const (
	HelperStatusPendingClaim       = "pending_claim"
	HelperStatusRunning            = "running"
	HelperStatusOk                 = "ok"
	HelperStatusNeedsClarification = "needs_clarification"
	HelperStatusTimeout            = "timeout"
	HelperStatusCancelled          = "cancelled"
	HelperStatusError              = "error"
)

// Helper 规范错误码；HTTP 错误信封与 MCP 文本统一使用这些常量。
const (
	HelperErrNotConfigured       = "helper_not_configured"
	HelperErrExecutorOffline     = "helper_executor_offline"
	HelperErrCapabilityUnsupported = "helper_capability_unsupported"
	HelperErrModelUnavailable    = "helper_model_unavailable"
	HelperErrExecutorUnreachable = "helper_executor_unreachable"
	HelperErrBusy                = "helper_busy"
	HelperErrTimeout             = "helper_timeout"
	HelperErrCancelled           = "helper_cancelled"
	HelperErrInvalidPath         = "helper_invalid_path"
	HelperErrArtifactWriteFailed = "helper_artifact_write_failed"
	HelperErrRunner              = "helper_runner_error"
)

// HelperRoute 是按 architect_id 保存的 Helper 路由配置。
type HelperRoute struct {
	ArchitectID     string `json:"architect_id"`
	ExecutorID      string `json:"executor_id"`
	ModelID         string `json:"model_id"`
	Provider        string `json:"provider,omitempty"`
	ReasoningEffort string `json:"reasoning_effort"`
	UpdatedAt       string `json:"updated_at,omitempty"`
}

// HelperRunRecord 是 helper_runs 表的一行快照。
type HelperRunRecord struct {
	RunID             string `json:"run_id"`
	ArchitectID       string `json:"architect_id"`
	ExecutorID        string `json:"executor_id"`
	ModelID           string `json:"model_id"`
	Provider          string `json:"provider,omitempty"`
	ReasoningEffort   string `json:"reasoning_effort"`
	Kind              string `json:"kind"`
	ExecMode          string `json:"exec_mode"`
	RepoPath          string `json:"repo_path"`
	WorktreePath      string `json:"worktree_path,omitempty"`
	GroupID           string `json:"group_id,omitempty"`
	TaskID            string `json:"task_id,omitempty"`
	PromptExcerpt     string `json:"prompt_excerpt,omitempty"`
	Status            string `json:"status"`
	ClaimedBy         string `json:"claimed_by,omitempty"`
	ErrorCode         string `json:"error_code,omitempty"`
	ErrorMessage      string `json:"error_message,omitempty"`
	AccessedFilesCnt  int    `json:"accessed_files_count"`
	CommandsCnt       int    `json:"commands_count"`
	WorkspaceMutated  bool   `json:"workspace_mutated"`
	ArtifactRelDir    string `json:"artifact_rel_dir,omitempty"`
	ResultRelPath     string `json:"result_rel_path,omitempty"`
	StartedAt         string `json:"started_at,omitempty"`
	FinishedAt        string `json:"finished_at,omitempty"`
	ElapsedMs         int64  `json:"elapsed_ms,omitempty"`
	InputTokens       int    `json:"input_tokens,omitempty"`
	OutputTokens      int    `json:"output_tokens,omitempty"`
}

// HelperRunFilter 是 ListHelperRuns 的过滤条件。
type HelperRunFilter struct {
	RepoPath string
	Kind     string
	GroupID  string
	TaskID   string
	Status   string
	Limit    int
}

// HelperRunRequest 是 POST /api/v1/helper/runs 与 CLI/MCP 的请求体。
// 2.0 架构不再使用全局/持久化默认 Helper 路由：每次调用必须显式传入 ExecutorID / ModelID / ReasoningEffort。
type HelperRunRequest struct {
	ExecutorID        string   `json:"executor_id"`
	ModelID           string   `json:"model_id"`
	Provider          string   `json:"provider,omitempty"`
	ReasoningEffort   string   `json:"reasoning_effort"`
	Kind              string   `json:"kind"`
	Prompt            string   `json:"prompt"`
	RepoPath          string   `json:"repo_path"`
	WorktreePath      string   `json:"worktree_path,omitempty"`
	FocusPaths        []string `json:"focus_paths,omitempty"`
	IncludeGitHistory bool     `json:"include_git_history,omitempty"`
	BaseRef           string   `json:"base_ref,omitempty"`
	SpecPaths         []string `json:"spec_paths,omitempty"`
	TestCommands      []string `json:"test_commands,omitempty"`
	LogPaths          []string `json:"log_paths,omitempty"`
	AllowRepro        *bool    `json:"allow_repro,omitempty"`
	GroupID           string   `json:"group_id,omitempty"`
	TaskID            string   `json:"task_id,omitempty"`
	TimeoutSec        int      `json:"timeout_sec,omitempty"`
}

// HelperRunResponse 是返回给架构师的紧凑结果（完整正文在 result.md）。
type HelperRunResponse struct {
	OK                   bool                   `json:"ok"`
	RunID                string                 `json:"run_id"`
	Status               string                 `json:"status"`
	Kind                 string                 `json:"kind,omitempty"`
	ExecMode             string                 `json:"exec_mode,omitempty"`
	Answer               string                 `json:"answer,omitempty"`
	AnswerTruncated      bool                   `json:"answer_truncated"`
	AccessedFilesCount   int                    `json:"accessed_files_count"`
	AccessedFilesSummary []string               `json:"accessed_files_summary"`
	CommandsSummary      []HelperCommandRecord  `json:"commands_summary"`
	Snapshot             *HelperSnapshot        `json:"snapshot,omitempty"`
	ArtifactRelDir       string                 `json:"artifact_rel_dir,omitempty"`
	ResultRelPath        string                 `json:"result_rel_path,omitempty"`
	Usage                *HelperUsage           `json:"usage,omitempty"`
	ErrorCode            string                 `json:"error_code,omitempty"`
	ErrorMessage         string                 `json:"error_message,omitempty"`
	ElapsedMs            int64                  `json:"elapsed_ms,omitempty"`
}

// HelperCallbackPayload 是执行器 POST /runs/{run_id}/result 的回传体。
type HelperCallbackPayload struct {
	Status        string                  `json:"status"`
	Answer        string                  `json:"answer,omitempty"`
	Thinking      string                  `json:"thinking,omitempty"`
	Transcript    []HelperTranscriptEvent `json:"transcript"`
	AccessedFiles []HelperAccessedFile    `json:"accessed_files"`
	Commands      []HelperCommandRecord   `json:"commands"`
	RawArtifacts  []HelperRawArtifact     `json:"raw_artifacts"`
	Usage         *HelperUsage            `json:"usage,omitempty"`
	ErrorCode     string                  `json:"error_code,omitempty"`
	ErrorMessage  string                  `json:"error_message,omitempty"`
}

// HelperAccessedFile 描述执行器读取过的文件证据。
type HelperAccessedFile struct {
	Path          string `json:"path"`
	Root          string `json:"root,omitempty"`
	Operation     string `json:"operation,omitempty"`
	LineStart     int    `json:"line_start,omitempty"`
	LineEnd       int    `json:"line_end,omitempty"`
	Query         string `json:"query,omitempty"`
	RawID         string `json:"raw_id,omitempty"`
	ContentHash   string `json:"content_hash,omitempty"`
	Excerpt       string `json:"excerpt,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
	OriginalBytes int64  `json:"original_bytes,omitempty"`
}

// HelperCommandRecord 描述执行器运行过的命令。
type HelperCommandRecord struct {
	Command    string `json:"command"`
	Cwd        string `json:"cwd,omitempty"`
	ExitCode   int    `json:"exit_code"`
	DurationMs int64  `json:"duration_ms,omitempty"`
	Output     string `json:"output,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Truncated  bool   `json:"truncated,omitempty"`
	RawID      string `json:"raw_id,omitempty"`
}

// HelperTranscriptEvent 是执行器短循环轨迹中的一条事件。
type HelperTranscriptEvent struct {
	Seq       int    `json:"seq"`
	Timestamp string `json:"timestamp,omitempty"`
	Type      string `json:"type"`
	ToolName  string `json:"tool_name,omitempty"`
	Input     any    `json:"input,omitempty"`
	Output    string `json:"output,omitempty"`
	Text      string `json:"text,omitempty"`
}

// HelperRawArtifact 是执行器回传的原始证据文本。
type HelperRawArtifact struct {
	ID            string `json:"id"`
	Kind          string `json:"kind,omitempty"`
	Label         string `json:"label,omitempty"`
	Content       string `json:"content,omitempty"`
	Truncated     bool   `json:"truncated,omitempty"`
	OriginalBytes int64  `json:"original_bytes,omitempty"`
}

// HelperUsage 记录用量与耗时。
type HelperUsage struct {
	InputTokens       int   `json:"input_tokens"`
	OutputTokens      int   `json:"output_tokens"`
	CachedInputTokens int   `json:"cached_input_tokens,omitempty"`
	ElapsedMs         int64 `json:"elapsed_ms,omitempty"`
}

// HelperSnapshot 是前后 git status 采样结果。
type HelperSnapshot struct {
	Head             string   `json:"head,omitempty"`
	Dirty            bool     `json:"dirty"`
	DirtyHash        string   `json:"dirty_hash,omitempty"`
	Files            []string `json:"files,omitempty"`
	WorkspaceMutated bool     `json:"workspace_mutated"`
}

// HelperRequestPayload 是经 SSE helper_request 发给执行器的载荷。
type HelperRequestPayload struct {
	RunID           string   `json:"run_id"`
	ArchitectID     string   `json:"architect_id"`
	ExecutorID      string   `json:"executor_id"`
	Kind            string   `json:"kind"`
	ExecMode        string   `json:"exec_mode"`
	ModelID         string   `json:"model_id"`
	Model           string   `json:"model,omitempty"`
	Provider        string   `json:"provider,omitempty"`
	ModelProvider   string   `json:"model_provider,omitempty"`
	ReasoningEffort string   `json:"reasoning_effort"`
	Prompt          string   `json:"prompt"`
	RepoPath        string   `json:"repo_path"`
	WorktreePath    string   `json:"worktree_path,omitempty"`
	ContextPaths    []string `json:"context_paths,omitempty"`
	GroupID         string   `json:"group_id,omitempty"`
	TaskID          string   `json:"task_id,omitempty"`
	TimeoutSec      int      `json:"timeout_sec"`
	TimeoutMs       int64    `json:"timeout_ms,omitempty"`
	ClaimTimeoutMs  int64    `json:"claim_timeout_ms,omitempty"`
	CreatedAt       string   `json:"created_at,omitempty"`
}

// HelperCancelPayload 是经 SSE helper_cancel 发给执行器的载荷。
type HelperCancelPayload struct {
	RunID    string `json:"run_id"`
	ExecutorID string `json:"executor_id"`
	Reason   string `json:"reason,omitempty"`
}
