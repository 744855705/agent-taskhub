package db

// schema 是建表 DDL 的唯一真值来源：全部使用 IF NOT EXISTS，重复启动可幂等执行。
//
// 设计要点：
//   - events.seq 用 AUTOINCREMENT，保证全局严格单调且删除后不复用（审计流水不能回头号）；
//   - 依赖关系独立成 task_deps 关联表，tasks 表不冗余存 JSON，避免两处真值；
//   - approvals 用自增 id 作为行主键、approval_id 作为业务单号：送审时业务单号尚未签发，
//     只有 Architect 裁决通过才写入唯一非空 approval_id（部分唯一索引允许多个空值）。
var schema = []string{
	`CREATE TABLE IF NOT EXISTS groups (
	group_id           TEXT PRIMARY KEY,
	repo_path          TEXT NOT NULL DEFAULT '',
	base_commit        TEXT NOT NULL DEFAULT '',
	integration_branch TEXT NOT NULL DEFAULT '',
	title              TEXT NOT NULL DEFAULT '',
	status             TEXT NOT NULL DEFAULT '',
	created_at         TEXT NOT NULL DEFAULT '',
	updated_at         TEXT NOT NULL DEFAULT ''
)`,
	`CREATE TABLE IF NOT EXISTS tasks (
	task_id              TEXT PRIMARY KEY,
	group_id             TEXT NOT NULL REFERENCES groups(group_id),
	title                TEXT NOT NULL DEFAULT '',
	task_dir             TEXT NOT NULL DEFAULT '',
	status               TEXT NOT NULL DEFAULT '',
	worktree_path        TEXT NOT NULL DEFAULT '',
	branch_name          TEXT NOT NULL DEFAULT '',
	executor             TEXT NOT NULL DEFAULT '',
	session_id           TEXT NOT NULL DEFAULT '',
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
}
