package db

// schema 是建表 DDL 的唯一真值来源：全部使用 IF NOT EXISTS，重复启动可幂等执行。
//
// 设计要点：
//   - events.seq 用 AUTOINCREMENT，保证全局严格单调且删除后不复用（审计流水不能回头号）；
//   - 依赖关系独立成 task_deps 关联表，tasks 表不冗余存 JSON，避免两处真值；
//   - approvals 用自增 id 作为行主键、approval_id 作为业务单号：送审时业务单号尚未签发，
//     只有 Architect 裁决通过才写入唯一非空 approval_id（部分唯一索引允许多个空值）；
//   - v1.1 新增列同时登记在 columnMigrations 中：CREATE TABLE IF NOT EXISTS 不会为已存在的
//     旧表补列，必须靠 ALTER TABLE 兜底，才能让 v1.0 建出的库平滑升级。
var schema = []string{
	`CREATE TABLE IF NOT EXISTS groups (
	group_id           TEXT PRIMARY KEY,
	repo_path          TEXT NOT NULL DEFAULT '',
	base_commit        TEXT NOT NULL DEFAULT '',
	integration_branch TEXT NOT NULL DEFAULT '',
	title              TEXT NOT NULL DEFAULT '',
	notes              TEXT NOT NULL DEFAULT '',
	purpose            TEXT NOT NULL DEFAULT '',
	goal               TEXT NOT NULL DEFAULT '',
	impact_scope       TEXT NOT NULL DEFAULT '',
	design_doc_path    TEXT NOT NULL DEFAULT '',
	manifest_path      TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT '',
	dispatch_mode      TEXT NOT NULL DEFAULT 'gated',
	owner_architect          TEXT NOT NULL DEFAULT '',
	default_executor         TEXT NOT NULL DEFAULT '',
	default_model            TEXT NOT NULL DEFAULT '',
	default_model_provider   TEXT NOT NULL DEFAULT '',
	default_reasoning_effort TEXT NOT NULL DEFAULT '',
	created_at               TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS tasks (
	task_id              TEXT PRIMARY KEY,
	group_id             TEXT NOT NULL REFERENCES groups(group_id),
	title                TEXT NOT NULL DEFAULT '',
	notes                TEXT NOT NULL DEFAULT '',
	purpose              TEXT NOT NULL DEFAULT '',
	goal                 TEXT NOT NULL DEFAULT '',
	impact_scope         TEXT NOT NULL DEFAULT '',
	task_dir             TEXT NOT NULL DEFAULT '',
	status               TEXT NOT NULL DEFAULT '',
	manual_hold          INTEGER NOT NULL DEFAULT 0,
	manual_hold_reason   TEXT NOT NULL DEFAULT '',
	manual_released_at   TEXT NOT NULL DEFAULT '',
	worktree_path        TEXT NOT NULL DEFAULT '',
	branch_name          TEXT NOT NULL DEFAULT '',
	executor                 TEXT NOT NULL DEFAULT '',
	target_executor          TEXT NOT NULL DEFAULT '',
	target_model             TEXT NOT NULL DEFAULT '',
	target_model_provider    TEXT NOT NULL DEFAULT '',
	target_reasoning_effort  TEXT NOT NULL DEFAULT '',
	session_id               TEXT NOT NULL DEFAULT '',
	plan_rev             INTEGER NOT NULL DEFAULT 0,
	approval_id          TEXT NOT NULL DEFAULT '',
	approved_scope_json  TEXT NOT NULL DEFAULT '',
	patch_path           TEXT NOT NULL DEFAULT '',
	delivery_report_path TEXT NOT NULL DEFAULT '',
	reject_count         INTEGER NOT NULL DEFAULT 0,
	rework_count         INTEGER NOT NULL DEFAULT 0,
	max_rejects          INTEGER NOT NULL DEFAULT 0,
	max_reworks          INTEGER NOT NULL DEFAULT 0,
	last_seq             INTEGER NOT NULL DEFAULT 0,
	escalation_reason    TEXT NOT NULL DEFAULT '',
	effective_base_commit TEXT NOT NULL DEFAULT '',
	merge_commit         TEXT NOT NULL DEFAULT '',
	report_rev           INTEGER NOT NULL DEFAULT 0,
	created_at           TEXT NOT NULL DEFAULT '',
	updated_at           TEXT NOT NULL DEFAULT ''
)`,
	`CREATE INDEX IF NOT EXISTS idx_tasks_group ON tasks(group_id, status)`,
	`CREATE TABLE IF NOT EXISTS task_deps (
	task_id    TEXT NOT NULL REFERENCES tasks(task_id) ON DELETE CASCADE,
	depends_on TEXT NOT NULL,
	PRIMARY KEY (task_id, depends_on)
)`,
	`CREATE INDEX IF NOT EXISTS idx_task_deps_dep ON task_deps(depends_on)`,
	`CREATE TABLE IF NOT EXISTS approvals (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	approval_id  TEXT NOT NULL DEFAULT '',
	task_id      TEXT NOT NULL REFERENCES tasks(task_id),
	plan_rev     INTEGER NOT NULL DEFAULT 0,
	plan_json    TEXT NOT NULL DEFAULT '',
	decision     TEXT NOT NULL DEFAULT 'pending',
	reason       TEXT NOT NULL DEFAULT '',
	decided_at   TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL DEFAULT ''
)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_approvals_business_id
	ON approvals(approval_id) WHERE approval_id <> ''`,
	`CREATE INDEX IF NOT EXISTS idx_approvals_task ON approvals(task_id, plan_rev)`,
	`CREATE TABLE IF NOT EXISTS events (
	seq          INTEGER PRIMARY KEY AUTOINCREMENT,
	group_id     TEXT NOT NULL DEFAULT '',
	task_id      TEXT NOT NULL DEFAULT '',
	event_type   TEXT NOT NULL DEFAULT '',
	payload_json TEXT NOT NULL DEFAULT '{}',
	actor_role   TEXT NOT NULL DEFAULT '',
	created_at   TEXT NOT NULL DEFAULT ''
)`,
	`CREATE INDEX IF NOT EXISTS idx_events_group ON events(group_id, seq)`,
	`CREATE INDEX IF NOT EXISTS idx_events_task ON events(task_id, seq)`,
	`CREATE TABLE IF NOT EXISTS observers (
	observer_id    TEXT PRIMARY KEY,
	task_id        TEXT NOT NULL DEFAULT '',
	kind           TEXT NOT NULL DEFAULT '',
	pid            INTEGER NOT NULL DEFAULT 0,
	session_id     TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL DEFAULT '',
	connected_at   TEXT NOT NULL DEFAULT '',
	last_heartbeat TEXT NOT NULL DEFAULT ''
)`,
	`CREATE INDEX IF NOT EXISTS idx_observers_task ON observers(task_id, status)`,
	`CREATE TABLE IF NOT EXISTS notification_deliveries (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	event_seq   INTEGER NOT NULL DEFAULT 0,
	event_type  TEXT NOT NULL DEFAULT '',
	channel     TEXT NOT NULL DEFAULT '',
	target      TEXT NOT NULL DEFAULT '',
	success     INTEGER NOT NULL DEFAULT 0,
	error_code  TEXT NOT NULL DEFAULT '',
	error_msg   TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS task_issues (
	task_id     TEXT NOT NULL REFERENCES tasks(task_id),
	issue_id    TEXT NOT NULL,
	group_id    TEXT NOT NULL DEFAULT '',
	source      TEXT NOT NULL DEFAULT '',
	severity    TEXT NOT NULL DEFAULT '',
	location    TEXT NOT NULL DEFAULT '',
	summary     TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL DEFAULT '',
	resolution  TEXT NOT NULL DEFAULT '',
	created_at  TEXT NOT NULL DEFAULT '',
	updated_at  TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (task_id, issue_id)
)`,
	`CREATE INDEX IF NOT EXISTS idx_task_issues_task ON task_issues(task_id, status)`,
	`CREATE TABLE IF NOT EXISTS task_runtime_state (
	task_id                TEXT PRIMARY KEY REFERENCES tasks(task_id),
	session_id             TEXT NOT NULL DEFAULT '',
	runtime_status         TEXT NOT NULL DEFAULT 'unknown',
	pending_input          TEXT NOT NULL DEFAULT '',
	last_assistant_excerpt TEXT NOT NULL DEFAULT '',
	last_error             TEXT NOT NULL DEFAULT '',
	idle_since             TEXT NOT NULL DEFAULT '',
	nudge_count            INTEGER NOT NULL DEFAULT 0,
	stalled_emitted        INTEGER NOT NULL DEFAULT 0,
	last_nudged_at         TEXT NOT NULL DEFAULT '',
	last_heartbeat_at      TEXT NOT NULL DEFAULT '',
	updated_at             TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS task_questions (
	task_id        TEXT NOT NULL REFERENCES tasks(task_id),
	question_id    TEXT NOT NULL,
	group_id       TEXT NOT NULL DEFAULT '',
	source         TEXT NOT NULL DEFAULT '',
	questions_json TEXT NOT NULL DEFAULT '',
	status         TEXT NOT NULL DEFAULT 'pending',
	answers_json   TEXT NOT NULL DEFAULT '',
	answer_text    TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL DEFAULT '',
	answered_at    TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (task_id, question_id)
)`,
	`CREATE INDEX IF NOT EXISTS idx_task_questions_task ON task_questions(task_id, status)`,
	`CREATE TABLE IF NOT EXISTS executors (
	executor_id    TEXT PRIMARY KEY,
	display_name   TEXT NOT NULL DEFAULT '',
	kind           TEXT NOT NULL DEFAULT '',
	profile        TEXT NOT NULL DEFAULT '',
	auto_session   INTEGER NOT NULL DEFAULT 0,
	steer          INTEGER NOT NULL DEFAULT 0,
	interrupt      INTEGER NOT NULL DEFAULT 0,
	question_modal INTEGER NOT NULL DEFAULT 0,
	helper         INTEGER NOT NULL DEFAULT 0,
	models_json    TEXT NOT NULL DEFAULT '[]',
	status         TEXT NOT NULL DEFAULT 'offline',
	last_seen_at   TEXT NOT NULL DEFAULT '',
	created_at     TEXT NOT NULL DEFAULT '',
	updated_at     TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS helper_routes (
	architect_id     TEXT PRIMARY KEY,
	executor_id      TEXT NOT NULL DEFAULT '',
	model_id         TEXT NOT NULL DEFAULT '',
	provider         TEXT NOT NULL DEFAULT '',
	reasoning_effort TEXT NOT NULL DEFAULT '',
	updated_at       TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS helper_runs (
	run_id             TEXT PRIMARY KEY,
	architect_id       TEXT NOT NULL DEFAULT '',
	executor_id        TEXT NOT NULL DEFAULT '',
	model_id           TEXT NOT NULL DEFAULT '',
	provider           TEXT NOT NULL DEFAULT '',
	reasoning_effort   TEXT NOT NULL DEFAULT '',
	kind               TEXT NOT NULL DEFAULT '',
	exec_mode          TEXT NOT NULL DEFAULT '',
	repo_path          TEXT NOT NULL DEFAULT '',
	worktree_path      TEXT NOT NULL DEFAULT '',
	group_id           TEXT NOT NULL DEFAULT '',
	task_id            TEXT NOT NULL DEFAULT '',
	prompt_excerpt     TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT '',
	claimed_by         TEXT NOT NULL DEFAULT '',
	error_code         TEXT NOT NULL DEFAULT '',
	error_message      TEXT NOT NULL DEFAULT '',
	accessed_files_cnt INTEGER NOT NULL DEFAULT 0,
	commands_cnt       INTEGER NOT NULL DEFAULT 0,
	workspace_mutated  INTEGER NOT NULL DEFAULT 0,
	artifact_rel_dir   TEXT NOT NULL DEFAULT '',
	result_rel_path    TEXT NOT NULL DEFAULT '',
	started_at         TEXT NOT NULL DEFAULT '',
	finished_at        TEXT NOT NULL DEFAULT '',
	elapsed_ms         INTEGER NOT NULL DEFAULT 0,
	input_tokens       INTEGER NOT NULL DEFAULT 0,
	output_tokens      INTEGER NOT NULL DEFAULT 0
)`,
	`CREATE INDEX IF NOT EXISTS idx_helper_runs_repo ON helper_runs(repo_path, started_at)`,
	`CREATE INDEX IF NOT EXISTS idx_helper_runs_group ON helper_runs(group_id, started_at)`,
	`CREATE INDEX IF NOT EXISTS idx_helper_runs_task ON helper_runs(task_id, started_at)`,
}

// columnMigration 描述一条「旧库补列」动作：table 为表名，column 为列名。
//
// ddl 是该列的完整定义（不含 ADD COLUMN 关键字），必须与 schema 中 CREATE TABLE 的定义
// 保持一致；带 DEFAULT 是为了让已存在的历史行在补列后立刻有确定取值而不是 NULL。
type columnMigration struct {
	table  string
	column string
	ddl    string
}

// columnMigrations 是 v1.1 起新增列的回填清单。
//
// CREATE TABLE IF NOT EXISTS 对已存在的旧表是空操作，不会补列；因此每次打开库都要对照
// PRAGMA table_info 把缺失的列 ALTER 进来，才能让 v1.0 建出的 taskhub.db 平滑升级。
var columnMigrations = []columnMigration{
	{table: "groups", column: "dispatch_mode", ddl: "TEXT NOT NULL DEFAULT 'gated'"},
	{table: "groups", column: "notes", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "purpose", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "goal", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "impact_scope", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "design_doc_path", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "manifest_path", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "owner_architect", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "default_executor", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "default_model", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "default_model_provider", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "groups", column: "default_reasoning_effort", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "notes", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "purpose", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "goal", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "impact_scope", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "manual_hold", ddl: "INTEGER NOT NULL DEFAULT 0"},
	{table: "tasks", column: "manual_hold_reason", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "manual_released_at", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "effective_base_commit", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "merge_commit", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "report_rev", ddl: "INTEGER NOT NULL DEFAULT 0"},
	{table: "tasks", column: "target_executor", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "target_model", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "target_model_provider", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "tasks", column: "target_reasoning_effort", ddl: "TEXT NOT NULL DEFAULT ''"},
	{table: "executors", column: "models_json", ddl: "TEXT NOT NULL DEFAULT '[]'"},
	{table: "executors", column: "helper", ddl: "INTEGER NOT NULL DEFAULT 0"},
	{table: "executors", column: "profile", ddl: "TEXT NOT NULL DEFAULT ''"},
}
