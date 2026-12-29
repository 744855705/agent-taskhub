package main

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/config"
	"github.com/744855705/agent-taskhub/core/internal/daemon"
)

// ---- v0.1.1 运维命令：logs / prune / backup / config / finish-group ----

// cmdLogs 查看守护进程日志：默认走 GET /api/v1/ops/logs，服务不可达或 --local 时直读本地文件。
func cmdLogs(args []string) int {
	fs := newCommand("logs")
	lines := fs.Int("n", 200, "读取末尾行数（默认 200，上限 2000）")
	local := fs.Bool("local", false, "直接读取本地 <home>/daemon.log")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	count := *lines
	if count <= 0 {
		count = 200
	}
	if count > 2000 {
		count = 2000
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	if !*local {
		ctx, cancel := withTimeout()
		defer cancel()
		var out map[string]any
		path := fmt.Sprintf("/api/v1/ops/logs?lines=%d", count)
		if callErr := e.client(roleArchitect).Call(ctx, http.MethodGet, path, nil, &out); callErr == nil {
			return printJSON(out)
		}
	}
	logPath := filepath.Join(e.home, daemon.LogFileName)
	localLines, err := daemon.TailLogLines(logPath, count)
	if err != nil {
		return fail(err)
	}
	if localLines == nil {
		localLines = []string{}
	}
	return printJSON(map[string]any{"ok": true, "path": logPath, "lines": localLines})
}

// cmdPrune 清理过期数据；--older-than 支持天（30d）与小时（720h）等时长写法。
func cmdPrune(args []string) int {
	fs := newCommand("prune")
	olderThan := fs.String("older-than", "30d", "清理早于该时长的数据（如 30d、720h）")
	dryRun := fs.Bool("dry-run", false, "只演练不删除")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	duration, err := parseHumanDuration(*olderThan)
	if err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/ops/prune", map[string]any{
		"older_than_days": duration.Hours() / 24,
		"dry_run":         *dryRun,
	})
}

// parseHumanDuration 解析天/小时等时长：支持 "30d" 与 time.ParseDuration 的全部单位。
func parseHumanDuration(raw string) (time.Duration, error) {
	text := strings.ToLower(strings.TrimSpace(raw))
	if text == "" {
		return 0, errors.New("duration must not be empty")
	}
	if strings.HasSuffix(text, "d") {
		value, err := strconv.ParseFloat(strings.TrimSuffix(text, "d"), 64)
		if err != nil || value <= 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		return time.Duration(value * float64(24*time.Hour)), nil
	}
	duration, err := time.ParseDuration(text)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("invalid duration %q", raw)
	}
	return duration, nil
}

// cmdBackup 触发在线热备份。
func cmdBackup(args []string) int {
	fs := newCommand("backup")
	out := fs.String("out", "", "备份输出路径（留空使用默认 <home>/backups/taskhub-<timestamp>.db）")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/ops/backup", map[string]any{
		"dest_path": strings.TrimSpace(*out),
	})
}

// cmdConfig 查看或修改统一配置：show 输出当前配置，set 校验后热更新或离线写盘。
func cmdConfig(args []string) int {
	fs := newCommand("config")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	action := "show"
	if len(pos) > 0 {
		action = strings.ToLower(strings.TrimSpace(pos[0]))
	}
	switch action {
	case "show":
		if len(pos) > 1 {
			return fail(errors.New("usage: taskhub config [show | set <key> <value>]"))
		}
		return showConfig()
	case "set":
		if len(pos) != 3 {
			return fail(errors.New("usage: taskhub config set <key> <value>"))
		}
		return setConfig(pos[1], pos[2])
	default:
		return fail(fmt.Errorf("unknown config action %q (want show or set)", action))
	}
}

// showConfig 输出磁盘上的统一配置（与 GET /api/v1/config 同形）。
func showConfig() int {
	home := daemon.HomeDir()
	cfg, err := config.LoadFile(home)
	if err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":     true,
		"path":   filepath.Join(home, config.FileName),
		"config": cfg,
	})
}

// setConfig 经 config.SetByKey 校验后写入：服务在线走 PUT 热更新，离线直接写盘。
func setConfig(key, value string) int {
	home := daemon.HomeDir()
	cfg, err := config.LoadFile(home)
	if err != nil {
		return fail(err)
	}
	if err := config.SetByKey(&cfg, key, value); err != nil {
		return fail(err)
	}
	cfg.Normalize()
	if err := cfg.Validate(); err != nil {
		return fail(err)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := withTimeout()
	defer cancel()
	if daemon.ProbeHealth(ctx, e.baseURL) {
		var out map[string]any
		if callErr := e.client(roleArchitect).Call(ctx, http.MethodPut, "/api/v1/config", cfg, &out); callErr != nil {
			return fail(callErr)
		}
		return printJSON(out)
	}
	if err := config.Save(home, cfg); err != nil {
		return fail(err)
	}
	return printJSON(map[string]any{
		"ok":     true,
		"path":   filepath.Join(home, config.FileName),
		"config": cfg,
	})
}

// cmdFinishGroup 将已 done 任务组的集成枝合入目标分支并收口。
func cmdFinishGroup(args []string) int {
	fs := newCommand("finish-group")
	target := fs.String("target", "", "目标分支（留空取主仓当前检出分支）")
	strategy := fs.String("strategy", "merge", "合并策略：merge|squash|ff-only")
	deleteBranch := fs.Bool("delete-branch", false, "合入成功后删除集成分支")
	message := fs.String("message", "", "合并提交信息")
	gitUserName := fs.String("git-user-name", "", "可选：临时 Git 提交用户名")
	gitUserEmail := fs.String("git-user-email", "", "可选：临时 Git 提交邮箱")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub finish-group <GroupID> [--target <branch>] [--strategy merge|squash|ff-only] [--delete-branch] [--git-user-name <name> --git-user-email <email>]"); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"target_branch":  strings.TrimSpace(*target),
		"strategy":       strings.ToLower(strings.TrimSpace(*strategy)),
		"delete_branch":  *deleteBranch,
		"commit_message": strings.TrimSpace(*message),
	}
	if trimmed := strings.TrimSpace(*gitUserName); trimmed != "" {
		payload["git_user_name"] = trimmed
	}
	if trimmed := strings.TrimSpace(*gitUserEmail); trimmed != "" {
		payload["git_user_email"] = trimmed
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/groups/"+escapePath(pos[0])+"/finish", payload)
}
