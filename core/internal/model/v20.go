package model

// v2.0 新增领域类型：多执行器注册中心与能力声明。
//
// 这些字段直接对应 executors 表与 HTTP/SSE JSON 契约，禁止在其它层散落同义字符串。

// 执行器在线状态（executors.status）。
const (
	ExecutorStatusOnline  = "online"
	ExecutorStatusOffline = "offline"
)

// ExecutorCapabilities 声明执行器支持的能力集合。
type ExecutorCapabilities struct {
	AutoSession   bool `json:"auto_session"`
	Steer         bool `json:"steer"`
	Interrupt     bool `json:"interrupt"`
	QuestionModal bool `json:"question_modal"`
	Helper        bool `json:"helper,omitempty"`
}

// ExecutorModelInfo 描述执行器上报的单个可用模型及其支持的推理强度档位。
type ExecutorModelInfo struct {
	ID               string   `json:"id"`
	Provider         string   `json:"provider,omitempty"`
	DisplayName      string   `json:"display_name,omitempty"`
	ReasoningEfforts []string `json:"reasoning_efforts,omitempty"`
	DefaultEffort    string   `json:"default_effort,omitempty"`
	IsDefault        bool     `json:"is_default,omitempty"`
}

// ExecutorGitIdentity 描述执行器宿主机探测到的 Git 提交身份状态（面向本机与远端执行器）。
type ExecutorGitIdentity struct {
	Configured bool   `json:"configured"`
	Name       string `json:"name,omitempty"`
	Email      string `json:"email,omitempty"`
	Source     string `json:"source,omitempty"` // "git_config" | "env" | "override" | ""
}

// ExecutorRecord 是执行器注册中心中的一条快照。
type ExecutorRecord struct {
	ExecutorID   string               `json:"executor_id"`
	DisplayName  string               `json:"display_name"`
	Kind         string               `json:"kind"`
	Profile      string               `json:"profile,omitempty"`
	Capabilities ExecutorCapabilities `json:"capabilities"`
	Models       []ExecutorModelInfo  `json:"models"`
	GitIdentity  *ExecutorGitIdentity `json:"git_identity,omitempty"`
	Status       string               `json:"status"` // "online" | "offline"
	AuthStatus   string               `json:"auth_status,omitempty"` // "authorized" | "pending" | "revoked"
	NodeID       string               `json:"node_id,omitempty"`
	Hostname     string               `json:"hostname,omitempty"`
	ActiveTasks  int                  `json:"active_tasks"`
	LastSeenAt   string               `json:"last_seen_at"`
	CreatedAt    string               `json:"created_at"`
	UpdatedAt    string               `json:"updated_at"`
}

// IsValidExecutorStatus 判断执行器状态是否合法。
func IsValidExecutorStatus(status string) bool {
	return status == ExecutorStatusOnline || status == ExecutorStatusOffline
}
