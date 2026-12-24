package model

// v1.2 新增领域常量与结构体：托管会话运行态与托管问答闭环。
//
// 这些取值直接对应 SQLite 列与 HTTP/SSE JSON 契约，禁止在其它层散落字符串字面量。

// 运行态取值（task_runtime_state.runtime_status）。
const (
	// RuntimeUnknown 表示任务尚未上报过运行态（默认值）。
	RuntimeUnknown = "unknown"

	// RuntimeRunning 表示托管会话正在执行（只读扫描/编译/测试期间恒为 running，绝不误抽）。
	RuntimeRunning = "running"

	// RuntimeIdle 表示托管会话已停止输出、等待下一步指令。
	RuntimeIdle = "idle"

	// RuntimeWaitingQuestion 表示托管会话正在等待架构师答复托管提问。
	RuntimeWaitingQuestion = "waiting_question"

	// RuntimeError 表示宿主上报了模型请求错误或异常 turn/end。
	RuntimeError = "error"

	// RuntimeDisconnected 表示心跳长时间未更新，桥接失联。
	RuntimeDisconnected = "disconnected"
)

// 提问状态（task_questions.status）。
const (
	// QuestionPending 表示问题已落库，等待架构师答复。
	QuestionPending = "pending"

	// QuestionAnswered 表示架构师已提交结构化答复。
	QuestionAnswered = "answered"

	// QuestionCancelled 表示问题被取消（桥接侧应安全降级回原弹窗）。
	QuestionCancelled = "cancelled"

	// QuestionEscalated 表示问题需人工介入（桥接侧应安全降级回原弹窗）。
	QuestionEscalated = "escalated"
)

// 提问来源（task_questions.source）。
const (
	// QuestionSourceBridgeModal 表示桥接拦截宿主 user-questions/request 弹窗转交架构师。
	QuestionSourceBridgeModal = "bridge_modal"

	// QuestionSourceCLIAsk 表示执行端主动调用 taskhub ask 或 MCP ask_question。
	QuestionSourceCLIAsk = "cli_ask"
)

// TaskRuntimeState 是托管会话的实时运行态快照（task_runtime_state 1:1 挂任务）。
type TaskRuntimeState struct {
	TaskID               string `json:"task_id"`
	SessionID            string `json:"session_id"`
	RuntimeStatus        string `json:"runtime_status"`
	PendingInput         string `json:"pending_input"`
	LastAssistantExcerpt string `json:"last_assistant_excerpt"`
	LastError            string `json:"last_error"`
	IdleSince            string `json:"idle_since"`
	NudgeCount           int    `json:"nudge_count"`
	StalledEmitted       bool   `json:"stalled_emitted"`
	LastNudgedAt         string `json:"last_nudged_at"`
	LastHeartbeatAt      string `json:"last_heartbeat_at"`
	UpdatedAt            string `json:"updated_at"`
}

// QuestionOption 是托管提问的一个可选项。
type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// QuestionItem 是托管提问中的单条问题（对应宿主 AskUserQuestionItem）。
type QuestionItem struct {
	ID          string           `json:"id"`
	Question    string           `json:"question"`
	Detail      string           `json:"detail,omitempty"`
	Header      string           `json:"header,omitempty"`
	Options     []QuestionOption `json:"options,omitempty"`
	MultiSelect bool             `json:"multi_select,omitempty"`
}

// QuestionAnswerItem 是托管提问的单条结构化答复。
type QuestionAnswerItem struct {
	ID       string   `json:"id"`
	Selected []string `json:"selected"`
	Custom   string   `json:"custom,omitempty"`
}

// TaskQuestion 是托管问答账本条目（task_questions 行）。
type TaskQuestion struct {
	QuestionID    string `json:"question_id"`
	TaskID        string `json:"task_id"`
	GroupID       string `json:"group_id"`
	Source        string `json:"source"`
	QuestionsJSON string `json:"questions_json"`
	Status        string `json:"status"`
	AnswersJSON   string `json:"answers_json"`
	AnswerText    string `json:"answer_text"`
	CreatedAt     string `json:"created_at"`
	AnsweredAt    string `json:"answered_at"`
}

// IsValidRuntimeStatus 判断运行态字符串是否属于六个合法取值。
func IsValidRuntimeStatus(status string) bool {
	switch status {
	case RuntimeUnknown, RuntimeRunning, RuntimeIdle, RuntimeWaitingQuestion, RuntimeError, RuntimeDisconnected:
		return true
	}
	return false
}

// IsValidQuestionStatus 判断提问状态是否合法。
func IsValidQuestionStatus(status string) bool {
	switch status {
	case QuestionPending, QuestionAnswered, QuestionCancelled, QuestionEscalated:
		return true
	}
	return false
}

// IsValidQuestionSource 判断提问来源是否合法。
func IsValidQuestionSource(source string) bool {
	switch source {
	case QuestionSourceBridgeModal, QuestionSourceCLIAsk:
		return true
	}
	return false
}
