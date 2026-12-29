package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrNotFound is returned when a cluster auth record does not exist.
var ErrNotFound = errors.New("db: record not found")

type AdminAuth struct {
	AdminID   string `json:"admin_id"`
	KeyHash   string `json:"key_hash"`
	UpdatedAt string `json:"updated_at"`
}

type AuthSession struct {
	SessionID  string `json:"session_id"`
	AdminID    string `json:"admin_id"`
	CSRFToken  string `json:"csrf_token"`
	CreatedAt  string `json:"created_at"`
	ExpiresAt  string `json:"expires_at"`
	LastSeenAt string `json:"last_seen_at"`
	RevokedAt  string `json:"revoked_at,omitempty"`
}

type AgentNode struct {
	NodeID           string `json:"node_id"`
	Role             string `json:"role"`
	HostApp          string `json:"host_app"`
	AgentID          string `json:"agent_id"`
	Hostname         string `json:"hostname"`
	AgentCLIVersion  string `json:"agent_cli_version"`
	GitVersion       string `json:"git_version"`
	ProtocolVersion  string `json:"protocol_version"`
	CapabilitiesJSON string `json:"capabilities_json"`
	Status           string `json:"status"`
	Online           bool   `json:"online"`
	LastSeenAt       string `json:"last_seen_at"`
	CreatedAt        string `json:"created_at"`
}

type NodeFilter struct {
	Status string
	Role   string
	Online *bool
	Query  string
}

type NodeWorkspace struct {
	WorkspaceID     string `json:"workspace_id"`
	NodeID          string `json:"node_id"`
	FolderName      string `json:"folder_name"`
	WorkspacePath   string `json:"workspace_path"`
	ProjectID       string `json:"project_id"`
	RepoFingerprint string `json:"repo_fingerprint"`
	IsGitRepo       bool   `json:"is_git_repo"`
	CurrentBranch   string `json:"current_branch"`
	HeadCommit      string `json:"head_commit"`
	IsDirty         bool   `json:"is_dirty"`
	GitIdentity     string `json:"git_identity"`
	UpdatedAt       string `json:"updated_at"`
}

type NodeCredential struct {
	CredentialID string `json:"credential_id"`
	NodeID       string `json:"node_id"`
	TokenHash    string `json:"token_hash"`
	Role         string `json:"role"`
	ScopesJSON   string `json:"scopes_json"`
	Fingerprint  string `json:"fingerprint"`
	CreatedAt    string `json:"created_at"`
	ExpiresAt    string `json:"expires_at"`
	LastUsedAt   string `json:"last_used_at"`
	RevokedAt    string `json:"revoked_at,omitempty"`
}

type NodePairingCode struct {
	CodeID     string `json:"code_id"`
	CodeHash   string `json:"code_hash"`
	NodeID     string `json:"node_id"`
	Role       string `json:"role"`
	ScopesJSON string `json:"scopes_json"`
	CreatedBy  string `json:"created_by"`
	CreatedAt  string `json:"created_at"`
	ExpiresAt  string `json:"expires_at"`
	UsedAt     string `json:"used_at,omitempty"`
	RevokedAt  string `json:"revoked_at,omitempty"`
}

type MergeTask struct {
	MergeTaskID        string `json:"merge_task_id"`
	SourceTaskID       string `json:"source_task_id"`
	GroupID            string `json:"group_id"`
	ProjectID          string `json:"project_id"`
	FolderName         string `json:"folder_name"`
	WorkspaceID        string `json:"workspace_id"`
	SourceTaskBranch   string `json:"source_task_branch"`
	TargetBaseBranch   string `json:"target_base_branch"`
	TaskBaseCommit     string `json:"task_base_commit"`
	ExpectedBaseTip    string `json:"expected_base_tip"`
	HeadCommit         string `json:"head_commit"`
	RequirementSummary string `json:"requirement_summary"`
	ChangeSummary      string `json:"change_summary"`
	ExecutorID         string `json:"executor_id"`
	MergeGrantHash     string `json:"merge_grant_hash,omitempty"`
	Status             string `json:"status"`
	MergeCommit        string `json:"merge_commit,omitempty"`
	ConflictFilesJSON  string `json:"conflict_files_json"`
	Error              string `json:"error,omitempty"`
	CreatedAt          string `json:"created_at"`
	UpdatedAt          string `json:"updated_at"`
}

type AuthAuditLog struct {
	ID         int64  `json:"id"`
	ActorType  string `json:"actor_type"`
	ActorID    string `json:"actor_id"`
	Action     string `json:"action"`
	Target     string `json:"target"`
	DetailJSON string `json:"detail_json"`
	CreatedAt  string `json:"created_at"`
}

func nowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// --- admin_auth ---

func (s *Store) UpsertAdminAuth(ctx context.Context, rec AdminAuth) error {
	if strings.TrimSpace(rec.AdminID) == "" || strings.TrimSpace(rec.KeyHash) == "" {
		return errors.New("db: admin_id and key_hash are required")
	}
	if rec.UpdatedAt == "" {
		rec.UpdatedAt = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO admin_auth (admin_id, key_hash, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(admin_id) DO UPDATE SET key_hash=excluded.key_hash, updated_at=excluded.updated_at
	`, rec.AdminID, rec.KeyHash, rec.UpdatedAt)
	return err
}

func (s *Store) GetAdminAuth(ctx context.Context, adminID string) (AdminAuth, error) {
	var rec AdminAuth
	err := s.db.QueryRowContext(ctx, `SELECT admin_id, key_hash, updated_at FROM admin_auth WHERE admin_id = ?`, adminID).
		Scan(&rec.AdminID, &rec.KeyHash, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AdminAuth{}, ErrNotFound
	}
	return rec, err
}

// --- auth_sessions ---

func (s *Store) CreateAuthSession(ctx context.Context, sess AuthSession) error {
	if sess.CreatedAt == "" {
		sess.CreatedAt = nowRFC3339()
	}
	if sess.LastSeenAt == "" {
		sess.LastSeenAt = sess.CreatedAt
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auth_sessions (session_id, admin_id, csrf_token, created_at, expires_at, last_seen_at, revoked_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, sess.SessionID, sess.AdminID, sess.CSRFToken, sess.CreatedAt, sess.ExpiresAt, sess.LastSeenAt, sess.RevokedAt)
	return err
}

func (s *Store) GetAuthSession(ctx context.Context, sessionID string) (AuthSession, error) {
	var sess AuthSession
	err := s.db.QueryRowContext(ctx, `
		SELECT session_id, admin_id, csrf_token, created_at, expires_at, last_seen_at, revoked_at
		FROM auth_sessions WHERE session_id = ?
	`, sessionID).Scan(&sess.SessionID, &sess.AdminID, &sess.CSRFToken, &sess.CreatedAt, &sess.ExpiresAt, &sess.LastSeenAt, &sess.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthSession{}, ErrNotFound
	}
	return sess, err
}

func (s *Store) TouchAuthSession(ctx context.Context, sessionID, ts string) error {
	if ts == "" {
		ts = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE auth_sessions SET last_seen_at = ? WHERE session_id = ?`, ts, sessionID)
	return err
}

func (s *Store) ListActiveAuthSessions(ctx context.Context, now string) ([]AuthSession, error) {
	if now == "" {
		now = nowRFC3339()
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT session_id, admin_id, csrf_token, created_at, expires_at, last_seen_at, revoked_at
		FROM auth_sessions
		WHERE revoked_at = '' AND expires_at > ?
		ORDER BY created_at DESC
	`, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthSession
	for rows.Next() {
		var sess AuthSession
		if err := rows.Scan(&sess.SessionID, &sess.AdminID, &sess.CSRFToken, &sess.CreatedAt, &sess.ExpiresAt, &sess.LastSeenAt, &sess.RevokedAt); err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

func (s *Store) RevokeAuthSession(ctx context.Context, sessionID, ts string) error {
	if ts == "" {
		ts = nowRFC3339()
	}
	res, err := s.db.ExecContext(ctx, `UPDATE auth_sessions SET revoked_at = ? WHERE session_id = ? AND revoked_at = ''`, ts, sessionID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		if _, err := s.GetAuthSession(ctx, sessionID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) PruneExpiredAuthSessions(ctx context.Context, now string) (int64, error) {
	if now == "" {
		now = nowRFC3339()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE expires_at <= ? OR revoked_at <> ''`, now)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// --- agent_nodes ---

func (s *Store) UpsertAgentNode(ctx context.Context, node AgentNode) error {
	if strings.TrimSpace(node.NodeID) == "" || strings.TrimSpace(node.Role) == "" {
		return errors.New("db: node_id and role are required")
	}
	now := nowRFC3339()
	if node.CapabilitiesJSON == "" {
		node.CapabilitiesJSON = "[]"
	}
	if node.Status == "" {
		node.Status = "pending"
	}
	if node.CreatedAt == "" {
		node.CreatedAt = now
	}
	if node.LastSeenAt == "" {
		node.LastSeenAt = now
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO agent_nodes (
			node_id, role, host_app, agent_id, hostname,
			agent_cli_version, git_version, protocol_version, capabilities_json,
			status, online, last_seen_at, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(node_id) DO UPDATE SET
			role=excluded.role,
			host_app=excluded.host_app,
			agent_id=excluded.agent_id,
			hostname=excluded.hostname,
			agent_cli_version=excluded.agent_cli_version,
			git_version=excluded.git_version,
			protocol_version=excluded.protocol_version,
			capabilities_json=excluded.capabilities_json,
			online=excluded.online,
			last_seen_at=excluded.last_seen_at
	`, node.NodeID, node.Role, node.HostApp, node.AgentID, node.Hostname,
		node.AgentCLIVersion, node.GitVersion, node.ProtocolVersion, node.CapabilitiesJSON,
		node.Status, boolToInt(node.Online), node.LastSeenAt, node.CreatedAt)
	return err
}

func (s *Store) GetAgentNode(ctx context.Context, nodeID string) (AgentNode, error) {
	var n AgentNode
	var onlineInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT node_id, role, host_app, agent_id, hostname,
		       agent_cli_version, git_version, protocol_version, capabilities_json,
		       status, online, last_seen_at, created_at
		FROM agent_nodes WHERE node_id = ?
	`, nodeID).Scan(&n.NodeID, &n.Role, &n.HostApp, &n.AgentID, &n.Hostname,
		&n.AgentCLIVersion, &n.GitVersion, &n.ProtocolVersion, &n.CapabilitiesJSON,
		&n.Status, &onlineInt, &n.LastSeenAt, &n.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return AgentNode{}, ErrNotFound
	}
	n.Online = onlineInt != 0
	return n, err
}

func (s *Store) UpdateAgentNodeStatus(ctx context.Context, nodeID, status string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE agent_nodes SET status = ?, last_seen_at = ? WHERE node_id = ?`, status, nowRFC3339(), nodeID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListAgentNodes(ctx context.Context, f NodeFilter) ([]AgentNode, error) {
	var conds []string
	var args []any
	if v := strings.TrimSpace(f.Status); v != "" {
		conds = append(conds, "status = ?")
		args = append(args, v)
	}
	if v := strings.TrimSpace(f.Role); v != "" {
		conds = append(conds, "role = ?")
		args = append(args, v)
	}
	if f.Online != nil {
		conds = append(conds, "online = ?")
		args = append(args, boolToInt(*f.Online))
	}
	if q := strings.TrimSpace(f.Query); q != "" {
		like := "%" + strings.ToLower(q) + "%"
		conds = append(conds, "(LOWER(node_id) LIKE ? OR LOWER(hostname) LIKE ? OR LOWER(host_app) LIKE ? OR LOWER(agent_id) LIKE ?)")
		args = append(args, like, like, like, like)
	}
	query := `SELECT node_id, role, host_app, agent_id, hostname,
	                 agent_cli_version, git_version, protocol_version, capabilities_json,
	                 status, online, last_seen_at, created_at
	          FROM agent_nodes`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY created_at DESC, node_id ASC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AgentNode
	for rows.Next() {
		var n AgentNode
		var onlineInt int
		if err := rows.Scan(&n.NodeID, &n.Role, &n.HostApp, &n.AgentID, &n.Hostname,
			&n.AgentCLIVersion, &n.GitVersion, &n.ProtocolVersion, &n.CapabilitiesJSON,
			&n.Status, &onlineInt, &n.LastSeenAt, &n.CreatedAt); err != nil {
			return nil, err
		}
		n.Online = onlineInt != 0
		out = append(out, n)
	}
	return out, rows.Err()
}

// --- node_workspaces ---

func (s *Store) UpsertNodeWorkspace(ctx context.Context, ws NodeWorkspace) error {
	if strings.TrimSpace(ws.WorkspaceID) == "" || strings.TrimSpace(ws.NodeID) == "" || strings.TrimSpace(ws.FolderName) == "" {
		return errors.New("db: workspace_id, node_id and folder_name are required")
	}
	if ws.UpdatedAt == "" {
		ws.UpdatedAt = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO node_workspaces (
			workspace_id, node_id, folder_name, workspace_path, project_id,
			repo_fingerprint, is_git_repo, current_branch, head_commit, is_dirty, git_identity, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(workspace_id) DO UPDATE SET
			node_id=excluded.node_id,
			folder_name=excluded.folder_name,
			workspace_path=excluded.workspace_path,
			project_id=excluded.project_id,
			repo_fingerprint=excluded.repo_fingerprint,
			is_git_repo=excluded.is_git_repo,
			current_branch=excluded.current_branch,
			head_commit=excluded.head_commit,
			is_dirty=excluded.is_dirty,
			git_identity=excluded.git_identity,
			updated_at=excluded.updated_at
	`, ws.WorkspaceID, ws.NodeID, ws.FolderName, ws.WorkspacePath, ws.ProjectID,
		ws.RepoFingerprint, boolToInt(ws.IsGitRepo), ws.CurrentBranch, ws.HeadCommit,
		boolToInt(ws.IsDirty), ws.GitIdentity, ws.UpdatedAt)
	return err
}

func (s *Store) ListNodeWorkspaces(ctx context.Context, nodeID, folderName string) ([]NodeWorkspace, error) {
	var conds []string
	var args []any
	if strings.TrimSpace(nodeID) != "" {
		conds = append(conds, "node_id = ?")
		args = append(args, nodeID)
	}
	if strings.TrimSpace(folderName) != "" {
		conds = append(conds, "folder_name = ?")
		args = append(args, folderName)
	}
	query := `SELECT workspace_id, node_id, folder_name, workspace_path, project_id,
	                 repo_fingerprint, is_git_repo, current_branch, head_commit, is_dirty, git_identity, updated_at
	          FROM node_workspaces`
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY updated_at DESC"
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NodeWorkspace
	for rows.Next() {
		var ws NodeWorkspace
		var isGit, isDirty int
		if err := rows.Scan(&ws.WorkspaceID, &ws.NodeID, &ws.FolderName, &ws.WorkspacePath, &ws.ProjectID,
			&ws.RepoFingerprint, &isGit, &ws.CurrentBranch, &ws.HeadCommit, &isDirty, &ws.GitIdentity, &ws.UpdatedAt); err != nil {
			return nil, err
		}
		ws.IsGitRepo = isGit != 0
		ws.IsDirty = isDirty != 0
		out = append(out, ws)
	}
	return out, rows.Err()
}

// --- node_credentials ---

func (s *Store) CreateNodeCredential(ctx context.Context, cred NodeCredential) error {
	if cred.ScopesJSON == "" {
		cred.ScopesJSON = "[]"
	}
	if cred.CreatedAt == "" {
		cred.CreatedAt = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO node_credentials (
			credential_id, node_id, token_hash, role, scopes_json, fingerprint,
			created_at, expires_at, last_used_at, revoked_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, cred.CredentialID, cred.NodeID, cred.TokenHash, cred.Role, cred.ScopesJSON, cred.Fingerprint,
		cred.CreatedAt, cred.ExpiresAt, cred.LastUsedAt, cred.RevokedAt)
	return err
}

func (s *Store) GetNodeCredentialByID(ctx context.Context, credID string) (NodeCredential, error) {
	var c NodeCredential
	err := s.db.QueryRowContext(ctx, `
		SELECT credential_id, node_id, token_hash, role, scopes_json, fingerprint,
		       created_at, expires_at, last_used_at, revoked_at
		FROM node_credentials WHERE credential_id = ?
	`, credID).Scan(&c.CredentialID, &c.NodeID, &c.TokenHash, &c.Role, &c.ScopesJSON, &c.Fingerprint,
		&c.CreatedAt, &c.ExpiresAt, &c.LastUsedAt, &c.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeCredential{}, ErrNotFound
	}
	return c, err
}

func (s *Store) TouchNodeCredential(ctx context.Context, credID, ts string) error {
	if ts == "" {
		ts = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE node_credentials SET last_used_at = ? WHERE credential_id = ?`, ts, credID)
	return err
}

func (s *Store) RevokeNodeCredentials(ctx context.Context, nodeID, ts string) error {
	if ts == "" {
		ts = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE node_credentials SET revoked_at = ? WHERE node_id = ? AND revoked_at = ''`, ts, nodeID)
	return err
}

// --- node_pairing_codes ---

func (s *Store) CreatePairingCode(ctx context.Context, rec NodePairingCode) error {
	if rec.ScopesJSON == "" {
		rec.ScopesJSON = "[]"
	}
	if rec.CreatedAt == "" {
		rec.CreatedAt = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO node_pairing_codes (
			code_id, code_hash, node_id, role, scopes_json, created_by,
			created_at, expires_at, used_at, revoked_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rec.CodeID, rec.CodeHash, rec.NodeID, rec.Role, rec.ScopesJSON, rec.CreatedBy,
		rec.CreatedAt, rec.ExpiresAt, rec.UsedAt, rec.RevokedAt)
	return err
}

// ConsumePairingCodeByHash atomically marks a matching unused, unrevoked,
// unexpired pairing code as used and returns it. Concurrent calls can succeed at most once.
func (s *Store) ConsumePairingCodeByHash(ctx context.Context, codeHash, now string) (NodePairingCode, error) {
	if now == "" {
		now = nowRFC3339()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return NodePairingCode{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var rec NodePairingCode
	err = tx.QueryRowContext(ctx, `
		SELECT code_id, code_hash, node_id, role, scopes_json, created_by,
		       created_at, expires_at, used_at, revoked_at
		FROM node_pairing_codes
		WHERE code_hash = ? AND used_at = '' AND revoked_at = '' AND (expires_at = '' OR expires_at > ?)
	`, codeHash, now).Scan(&rec.CodeID, &rec.CodeHash, &rec.NodeID, &rec.Role, &rec.ScopesJSON,
		&rec.CreatedBy, &rec.CreatedAt, &rec.ExpiresAt, &rec.UsedAt, &rec.RevokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return NodePairingCode{}, ErrNotFound
	}
	if err != nil {
		return NodePairingCode{}, err
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE node_pairing_codes SET used_at = ?
		WHERE code_id = ? AND used_at = '' AND revoked_at = ''
	`, now, rec.CodeID)
	if err != nil {
		return NodePairingCode{}, err
	}
	n, _ := res.RowsAffected()
	if n != 1 {
		return NodePairingCode{}, ErrNotFound
	}
	if err := tx.Commit(); err != nil {
		return NodePairingCode{}, err
	}
	rec.UsedAt = now
	return rec, nil
}

// --- merge_tasks ---

func (s *Store) CreateMergeTask(ctx context.Context, mt MergeTask) error {
	if strings.TrimSpace(mt.MergeTaskID) == "" || strings.TrimSpace(mt.SourceTaskID) == "" || strings.TrimSpace(mt.GroupID) == "" {
		return errors.New("db: merge_task_id, source_task_id and group_id are required")
	}
	now := nowRFC3339()
	if mt.Status == "" {
		mt.Status = "queued"
	}
	if mt.ConflictFilesJSON == "" {
		mt.ConflictFilesJSON = "[]"
	}
	if mt.CreatedAt == "" {
		mt.CreatedAt = now
	}
	if mt.UpdatedAt == "" {
		mt.UpdatedAt = now
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO merge_tasks (
			merge_task_id, source_task_id, group_id, project_id, folder_name, workspace_id,
			source_task_branch, target_base_branch, task_base_commit, expected_base_tip, head_commit,
			requirement_summary, change_summary, executor_id, merge_grant_hash,
			status, merge_commit, conflict_files_json, error, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, mt.MergeTaskID, mt.SourceTaskID, mt.GroupID, mt.ProjectID, mt.FolderName, mt.WorkspaceID,
		mt.SourceTaskBranch, mt.TargetBaseBranch, mt.TaskBaseCommit, mt.ExpectedBaseTip, mt.HeadCommit,
		mt.RequirementSummary, mt.ChangeSummary, mt.ExecutorID, mt.MergeGrantHash,
		mt.Status, mt.MergeCommit, mt.ConflictFilesJSON, mt.Error, mt.CreatedAt, mt.UpdatedAt)
	return err
}

func (s *Store) GetMergeTask(ctx context.Context, mergeTaskID string) (MergeTask, error) {
	var mt MergeTask
	err := s.db.QueryRowContext(ctx, `
		SELECT merge_task_id, source_task_id, group_id, project_id, folder_name, workspace_id,
		       source_task_branch, target_base_branch, task_base_commit, expected_base_tip, head_commit,
		       requirement_summary, change_summary, executor_id, merge_grant_hash,
		       status, merge_commit, conflict_files_json, error, created_at, updated_at
		FROM merge_tasks WHERE merge_task_id = ?
	`, mergeTaskID).Scan(&mt.MergeTaskID, &mt.SourceTaskID, &mt.GroupID, &mt.ProjectID, &mt.FolderName, &mt.WorkspaceID,
		&mt.SourceTaskBranch, &mt.TargetBaseBranch, &mt.TaskBaseCommit, &mt.ExpectedBaseTip, &mt.HeadCommit,
		&mt.RequirementSummary, &mt.ChangeSummary, &mt.ExecutorID, &mt.MergeGrantHash,
		&mt.Status, &mt.MergeCommit, &mt.ConflictFilesJSON, &mt.Error, &mt.CreatedAt, &mt.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return MergeTask{}, ErrNotFound
	}
	return mt, err
}

func (s *Store) ListMergeTasksByGroup(ctx context.Context, groupID string) ([]MergeTask, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT merge_task_id, source_task_id, group_id, project_id, folder_name, workspace_id,
		       source_task_branch, target_base_branch, task_base_commit, expected_base_tip, head_commit,
		       requirement_summary, change_summary, executor_id, merge_grant_hash,
		       status, merge_commit, conflict_files_json, error, created_at, updated_at
		FROM merge_tasks WHERE group_id = ? ORDER BY created_at DESC
	`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []MergeTask
	for rows.Next() {
		var mt MergeTask
		if err := rows.Scan(&mt.MergeTaskID, &mt.SourceTaskID, &mt.GroupID, &mt.ProjectID, &mt.FolderName, &mt.WorkspaceID,
			&mt.SourceTaskBranch, &mt.TargetBaseBranch, &mt.TaskBaseCommit, &mt.ExpectedBaseTip, &mt.HeadCommit,
			&mt.RequirementSummary, &mt.ChangeSummary, &mt.ExecutorID, &mt.MergeGrantHash,
			&mt.Status, &mt.MergeCommit, &mt.ConflictFilesJSON, &mt.Error, &mt.CreatedAt, &mt.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, mt)
	}
	return out, rows.Err()
}

func (s *Store) UpdateMergeTaskGrantHash(ctx context.Context, mergeTaskID, grantHash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE merge_tasks SET merge_grant_hash = ?, updated_at = ? WHERE merge_task_id = ?`, grantHash, nowRFC3339(), mergeTaskID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ConsumeMergeTaskGrantHash atomically clears merge_grant_hash if and only if
// it currently equals expectedHash.
func (s *Store) ConsumeMergeTaskGrantHash(ctx context.Context, mergeTaskID, expectedHash string) (bool, error) {
	if strings.TrimSpace(mergeTaskID) == "" || strings.TrimSpace(expectedHash) == "" {
		return false, nil
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE merge_tasks SET merge_grant_hash = '', updated_at = ?
		WHERE merge_task_id = ? AND merge_grant_hash = ?
	`, nowRFC3339(), mergeTaskID, expectedHash)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

func (s *Store) UpdateMergeTaskResult(ctx context.Context, mergeTaskID, status, mergeCommit, conflictFilesJSON, errMsg string) error {
	if conflictFilesJSON == "" {
		conflictFilesJSON = "[]"
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE merge_tasks
		SET status = ?, merge_commit = ?, conflict_files_json = ?, error = ?, merge_grant_hash = '', updated_at = ?
		WHERE merge_task_id = ?
	`, status, mergeCommit, conflictFilesJSON, errMsg, nowRFC3339(), mergeTaskID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// --- auth_audit_logs ---

func (s *Store) AppendAuthAuditLog(ctx context.Context, entry AuthAuditLog) error {
	if entry.DetailJSON == "" {
		entry.DetailJSON = "{}"
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = nowRFC3339()
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auth_audit_logs (actor_type, actor_id, action, target, detail_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, entry.ActorType, entry.ActorID, entry.Action, entry.Target, entry.DetailJSON, entry.CreatedAt)
	return err
}

func (s *Store) ListAuthAuditLogs(ctx context.Context, limit int) ([]AuthAuditLog, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, actor_type, actor_id, action, target, detail_json, created_at
		FROM auth_audit_logs ORDER BY id DESC LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuthAuditLog
	for rows.Next() {
		var a AuthAuditLog
		if err := rows.Scan(&a.ID, &a.ActorType, &a.ActorID, &a.Action, &a.Target, &a.DetailJSON, &a.CreatedAt); err != nil {
			return nil, fmt.Errorf("db: scan audit log: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
