package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/config"
	"github.com/744855705/agent-taskhub/core/internal/daemon"
	"github.com/744855705/agent-taskhub/core/internal/gitwt"
	"github.com/744855705/agent-taskhub/core/internal/procutil"

	_ "modernc.org/sqlite"
)

// doctorCheck 是单条体检结果；fix_cmd 为空串表示无需修复。
type doctorCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	FixCmd string `json:"fix_cmd"`
}

// doctorSummary 汇总体检通过/警告/失败计数。
type doctorSummary struct {
	Pass int `json:"pass"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
}

// cmdDoctor 一键体检：二进制版本、守护可达与版本漂移、Token、数据库、git、执行器与配置。
func cmdDoctor(args []string) int {
	fs := newCommand("doctor")
	repo := fs.String("repo", "", "可选：检查该仓 .taskhub.yml 与 Git 状态")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	home := daemon.HomeDir()
	checks := make([]doctorCheck, 0, 9)
	checks = append(checks, checkBinaryVersion())
	healthCheck, daemonOnline := checkDaemonHealth()
	checks = append(checks, healthCheck)
	checks = append(checks, checkHomeAndTokens(home))
	checks = append(checks, checkDatabase(home))
	checks = append(checks, checkGitToolchain())
	checks = append(checks, checkGitIdentity(strings.TrimSpace(*repo)))
	checks = append(checks, checkExecutors(home, daemonOnline))
	checks = append(checks, checkConfigFile(home))
	if repoPath := strings.TrimSpace(*repo); repoPath != "" {
		checks = append(checks, checkRepoConfig(repoPath), checkRepoGit(repoPath))
	}
	summary := doctorSummary{}
	for _, check := range checks {
		switch check.Status {
		case "pass":
			summary.Pass++
		case "warn":
			summary.Warn++
		default:
			summary.Fail++
		}
	}
	return printJSON(map[string]any{
		"ok":      summary.Warn == 0 && summary.Fail == 0,
		"summary": summary,
		"checks":  checks,
	})
}

// checkBinaryVersion 汇报当前二进制版本与构建注入的 commit。
func checkBinaryVersion() doctorCheck {
	return doctorCheck{
		Name:   "binary_version",
		Status: "pass",
		Detail: fmt.Sprintf("version %s (commit %s)", daemon.Version, daemon.Commit),
	}
}

// checkDaemonHealth 探活守护进程并检测版本漂移；漂移时提示 taskhub restart。
func checkDaemonHealth() (doctorCheck, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	baseURL := daemon.BaseURL()
	info, ok := daemon.ProbeHealthInfo(ctx, baseURL)
	if !ok {
		return doctorCheck{
			Name:   "daemon_health",
			Status: "warn",
			Detail: fmt.Sprintf("daemon not reachable at %s", baseURL),
			FixCmd: "taskhub up",
		}, false
	}
	if daemon.VersionDrifted(info.Version) {
		return doctorCheck{
			Name:   "daemon_health",
			Status: "warn",
			Detail: fmt.Sprintf("daemon version %s differs from CLI %s (pid %d); run 'taskhub restart'", info.Version, daemon.Version, info.PID),
			FixCmd: "taskhub restart",
		}, true
	}
	return doctorCheck{
		Name:   "daemon_health",
		Status: "pass",
		Detail: fmt.Sprintf("daemon %s reachable at %s (pid %d)", info.Version, baseURL, info.PID),
	}, true
}

// checkHomeAndTokens 校验 home 目录、双 Token 存在且互不相同，以及 Token 文件权限。
func checkHomeAndTokens(home string) doctorCheck {
	info, err := os.Stat(home)
	if err != nil || !info.IsDir() {
		return doctorCheck{
			Name:   "home_and_tokens",
			Status: "fail",
			Detail: fmt.Sprintf("home directory %s is missing", home),
			FixCmd: "taskhub up",
		}
	}
	architect, architectErr := daemon.ReadToken(home, daemon.ArchitectTokenFile)
	executor, executorErr := daemon.ReadToken(home, daemon.ExecutorTokenFile)
	if architectErr != nil || executorErr != nil {
		return doctorCheck{
			Name:   "home_and_tokens",
			Status: "fail",
			Detail: fmt.Sprintf("read tokens: %v", firstNonNilError(architectErr, executorErr)),
			FixCmd: "taskhub up",
		}
	}
	if strings.TrimSpace(architect) == "" || strings.TrimSpace(executor) == "" {
		return doctorCheck{
			Name:   "home_and_tokens",
			Status: "fail",
			Detail: "architect.token and/or executor.token is missing",
			FixCmd: "taskhub up",
		}
	}
	if architect == executor {
		return doctorCheck{
			Name:   "home_and_tokens",
			Status: "fail",
			Detail: "architect.token and executor.token must differ",
			FixCmd: "taskhub up",
		}
	}
	if issue := tokenPermissionIssue(home); issue != "" {
		return doctorCheck{
			Name:   "home_and_tokens",
			Status: "warn",
			Detail: issue,
			FixCmd: fmt.Sprintf("chmod 600 %s %s",
				filepath.Join(home, daemon.ArchitectTokenFile), filepath.Join(home, daemon.ExecutorTokenFile)),
		}
	}
	return doctorCheck{
		Name:   "home_and_tokens",
		Status: "pass",
		Detail: "home directory and dual tokens ok",
	}
}

// tokenPermissionIssue 在类 Unix 平台检查 Token 文件是否对其他用户可读。
func tokenPermissionIssue(home string) string {
	if runtime.GOOS == "windows" {
		return ""
	}
	for _, name := range []string{daemon.ArchitectTokenFile, daemon.ExecutorTokenFile} {
		path := filepath.Join(home, name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if perm := info.Mode().Perm(); perm&0o077 != 0 {
			return fmt.Sprintf("%s permissions %o are too open (want 0600)", name, perm)
		}
	}
	return ""
}

// checkDatabase 校验 taskhub.db 存在且可打开并读取 journal_mode（WAL）。
func checkDatabase(home string) doctorCheck {
	path := filepath.Join(home, daemon.DBFileName)
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return doctorCheck{
			Name:   "database",
			Status: "fail",
			Detail: "taskhub.db not found at " + path,
			FixCmd: "taskhub up",
		}
	}
	handle, err := sql.Open("sqlite", path)
	if err != nil {
		return doctorCheck{
			Name:   "database",
			Status: "fail",
			Detail: "open taskhub.db: " + err.Error(),
			FixCmd: "taskhub backup",
		}
	}
	defer func() { _ = handle.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var mode string
	if err := handle.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return doctorCheck{
			Name:   "database",
			Status: "fail",
			Detail: "taskhub.db is not readable: " + err.Error(),
			FixCmd: "taskhub backup",
		}
	}
	if !strings.EqualFold(strings.TrimSpace(mode), "wal") {
		return doctorCheck{
			Name:   "database",
			Status: "warn",
			Detail: fmt.Sprintf("taskhub.db opened (journal_mode=%s, want wal)", mode),
			FixCmd: "taskhub up",
		}
	}
	return doctorCheck{
		Name:   "database",
		Status: "pass",
		Detail: fmt.Sprintf("taskhub.db opened (journal_mode=%s)", mode),
	}
}

// checkGitToolchain 检查 git 命令可达。
func checkGitToolchain() doctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "--version")
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return doctorCheck{
			Name:   "git_toolchain",
			Status: "fail",
			Detail: "git is not available: " + err.Error(),
			FixCmd: "install git",
		}
	}
	return doctorCheck{
		Name:   "git_toolchain",
		Status: "pass",
		Detail: strings.TrimSpace(string(out)),
	}
}

// checkGitIdentity 检查本机/目标仓库是否已配置真实 Git 提交身份（user.name 与 user.email）。
func checkGitIdentity(repoPath string) doctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	id := gitwt.DetectGitIdentity(ctx, repoPath)
	if !id.Valid() {
		var missing []string
		if strings.TrimSpace(id.Name) == "" {
			missing = append(missing, "user.name")
		}
		if strings.TrimSpace(id.Email) == "" {
			missing = append(missing, "user.email")
		}
		return doctorCheck{
			Name:   "git_identity",
			Status: "fail",
			Detail: fmt.Sprintf("missing git commit identity (%s); TaskHub refuses synthetic fallback identities", strings.Join(missing, ", ")),
			FixCmd: `git config --global user.name "<Your Name>" && git config --global user.email "<you@example.com>"`,
		}
	}
	return doctorCheck{
		Name:   "git_identity",
		Status: "pass",
		Detail: fmt.Sprintf("%s <%s> (source=%s)", id.Name, id.Email, id.Source),
	}
}

// checkExecutors 在守护在线时查询在线/离线执行器数量。
func checkExecutors(home string, daemonOnline bool) doctorCheck {
	if !daemonOnline {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: "daemon offline; executor count unavailable",
			FixCmd: "taskhub up",
		}
	}
	token, err := daemon.ReadToken(home, daemon.ArchitectTokenFile)
	if err != nil || strings.TrimSpace(token) == "" {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: "architect token missing; executor count unavailable",
			FixCmd: "taskhub up",
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var payload struct {
		Executors []struct {
			ExecutorID  string `json:"executor_id"`
			Status      string `json:"status"`
			GitIdentity *struct {
				Configured bool   `json:"configured"`
				Name       string `json:"name"`
				Email      string `json:"email"`
			} `json:"git_identity"`
		} `json:"executors"`
	}
	if err := daemon.NewClient(daemon.BaseURL(), token).Call(ctx, http.MethodGet, "/api/v1/executors", nil, &payload); err != nil {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: "query executors: " + err.Error(),
			FixCmd: "taskhub up",
		}
	}
	online := 0
	missingGit := make([]string, 0)
	for _, executor := range payload.Executors {
		if executor.Status == "online" {
			online++
			if executor.GitIdentity != nil && !executor.GitIdentity.Configured {
				missingGit = append(missingGit, executor.ExecutorID)
			}
		}
	}
	if len(missingGit) > 0 {
		return doctorCheck{
			Name:   "executors",
			Status: "warn",
			Detail: fmt.Sprintf("%d online / %d offline (missing git identity on: %s)", online, len(payload.Executors)-online, strings.Join(missingGit, ", ")),
			FixCmd: `git config --global user.name "<Your Name>" && git config --global user.email "<you@example.com>"`,
		}
	}
	return doctorCheck{
		Name:   "executors",
		Status: "pass",
		Detail: fmt.Sprintf("%d online / %d offline", online, len(payload.Executors)-online),
	}
}

// checkConfigFile 校验 ~/.taskhub/config.json 合法性（缺失按默认配置视为通过）。
func checkConfigFile(home string) doctorCheck {
	path := filepath.Join(home, config.FileName)
	cfg, err := config.LoadFile(home)
	if err != nil {
		return doctorCheck{
			Name:   "config_file",
			Status: "fail",
			Detail: fmt.Sprintf("config %s invalid: %v", path, err),
			FixCmd: "taskhub config show",
		}
	}
	return doctorCheck{
		Name:   "config_file",
		Status: "pass",
		Detail: fmt.Sprintf("config %s valid (scope_enforcement=%s)", path, cfg.ScopeEnforcement),
	}
}

// checkRepoConfig 检查可选仓库配置 .taskhub.yml 是否可解析。
func checkRepoConfig(repoPath string) doctorCheck {
	cfg, err := gitwt.LoadRepoConfig(repoPath)
	if err != nil {
		return doctorCheck{
			Name:   "repo_config",
			Status: "fail",
			Detail: "repository config invalid: " + err.Error(),
			FixCmd: "fix .taskhub.yml",
		}
	}
	detail := "no repository config (defaults)"
	if cfg != nil {
		detail = fmt.Sprintf("isolation_mode=%s, protected_paths=%d",
			firstNonEmptyDefault(cfg.IsolationMode, "worktree"), len(cfg.Guardrails.ProtectedPaths))
	}
	return doctorCheck{Name: "repo_config", Status: "pass", Detail: detail}
}

// checkRepoGit 检查可选仓库是否为可用 Git 工作树，并提示未提交改动。
func checkRepoGit(repoPath string) doctorCheck {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !gitwt.IsGitRepository(ctx, repoPath) {
		return doctorCheck{
			Name:   "repo_git",
			Status: "fail",
			Detail: "not a git repository: " + repoPath,
			FixCmd: "git init",
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", repoPath, "status", "--porcelain")
	procutil.HideWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return doctorCheck{
			Name:   "repo_git",
			Status: "warn",
			Detail: "git status failed: " + err.Error(),
			FixCmd: "git status",
		}
	}
	if strings.TrimSpace(string(out)) != "" {
		return doctorCheck{
			Name:   "repo_git",
			Status: "warn",
			Detail: "working tree has uncommitted changes",
			FixCmd: "git status",
		}
	}
	return doctorCheck{Name: "repo_git", Status: "pass", Detail: "git repository clean"}
}

// firstNonNilError 返回第一个非 nil 错误。
func firstNonNilError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// firstNonEmptyDefault 返回第一个非空字符串，否则返回回退值。
func firstNonEmptyDefault(values ...string) string {
	for i := 0; i < len(values)-1; i++ {
		if strings.TrimSpace(values[i]) != "" {
			return values[i]
		}
	}
	if len(values) == 0 {
		return ""
	}
	return values[len(values)-1]
}
