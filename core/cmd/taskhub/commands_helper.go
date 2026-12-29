package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	helperDefaultTimeoutSec = 1800
	helperMaxTimeoutSec     = 3600
	helperClientBuffer      = 30 * time.Second
)

// helperClientTimeout 返回略大于 Broker 执行超时的客户端超时，避免早于服务端执行超时掐断连接。
func helperClientTimeout(timeoutSec int) time.Duration {
	effective := timeoutSec
	if effective <= 0 {
		effective = helperDefaultTimeoutSec
	} else if effective > helperMaxTimeoutSec {
		effective = helperMaxTimeoutSec
	}
	return time.Duration(effective)*time.Second + helperClientBuffer
}

// cmdHelper 分发 taskhub helper 子命令群（无默认路由配置，每次调用必须显式传入 --executor/--model/--effort）。
func cmdHelper(args []string) int {
	if len(args) == 0 {
		return fail(errors.New("usage: taskhub helper <inspect|review|test|triage|list|show> ..."))
	}
	sub := strings.ToLower(strings.TrimSpace(args[0]))
	rest := args[1:]
	switch sub {
	case "inspect", "review", "test", "triage":
		return cmdHelperRun(sub, rest)
	case "list":
		return cmdHelperList(rest)
	case "show":
		return cmdHelperShow(rest)
	default:
		return fail(fmt.Errorf("unknown helper subcommand %q", sub))
	}
}

// cmdHelperRun 构造并提交一次 Helper 调用（inspect/review/test/triage）。
func cmdHelperRun(kind string, args []string) int {
	req, err := parseHelperRunArgs(kind, args)
	if err != nil {
		return fail(err)
	}
	return callAndPrintWithTimeout(roleArchitect, http.MethodPost, "/api/v1/helper/runs", req, helperClientTimeout(req.TimeoutSec))
}

// parseHelperRunArgs 解析 helper run 子命令参数并组装请求体（强制显式指定执行器三元组）。
func parseHelperRunArgs(kind string, args []string) (model.HelperRunRequest, error) {
	fs := newCommand("helper " + kind)
	executor := fs.String("executor", "", "必填：目标执行器 ID（须在线且支持 helper 能力）")
	modelID := fs.String("model", "", "必填：目标模型 ID")
	provider := fs.String("provider", "", "可选：模型提供方 ID")
	effort := fs.String("effort", "", "必填：推理强度档位")
	repo := fs.String("repo", "", "仓库路径或项目标识")
	prompt := fs.String("prompt", "", "一次性的明确任务说明")
	worktree := fs.String("worktree", "", "任务 worktree 绝对路径")
	group := fs.String("group", "", "任务组 ID（仅索引关联）")
	task := fs.String("task", "", "任务 ID（仅索引关联）")
	timeout := fs.Int("timeout", 0, "本次调用超时（秒，默认 1800，上限 3600）")
	focus := fs.String("focus-paths", "", "重点路径 CSV")
	var includeGitHistory *bool
	var baseRef, specPaths, testCommands, logPaths *string
	var allowReproBool *bool
	switch kind {
	case "inspect":
		includeGitHistory = fs.Bool("include-git-history", false, "包含只读 git 历史")
	case "review":
		baseRef = fs.String("base-ref", "", "复核基线 ref")
		specPaths = fs.String("spec-paths", "", "规格/设计文档路径 CSV")
	case "test":
		specPaths = fs.String("spec-paths", "", "规格/测试说明路径 CSV")
		testCommands = fs.String("test-commands", "", "建议运行的测试命令 CSV")
	case "triage":
		logPaths = fs.String("log-paths", "", "日志路径 CSV")
		allowReproBool = fs.Bool("allow-repro", true, "是否允许复现（默认 true）")
	}
	pos, err := parseArgs(fs, args)
	if err != nil {
		return model.HelperRunRequest{}, err
	}
	if len(pos) > 0 {
		return model.HelperRunRequest{}, fmt.Errorf("unexpected positional arguments: %v", pos)
	}
	if err := mustString("executor", *executor); err != nil {
		return model.HelperRunRequest{}, err
	}
	if err := mustString("model", *modelID); err != nil {
		return model.HelperRunRequest{}, err
	}
	if err := mustString("effort", *effort); err != nil {
		return model.HelperRunRequest{}, err
	}
	if err := mustString("repo", *repo); err != nil {
		return model.HelperRunRequest{}, err
	}
	if err := mustString("prompt", *prompt); err != nil {
		return model.HelperRunRequest{}, err
	}
	req := model.HelperRunRequest{
		ExecutorID:      strings.TrimSpace(*executor),
		ModelID:         strings.TrimSpace(*modelID),
		Provider:        strings.TrimSpace(*provider),
		ReasoningEffort: strings.TrimSpace(*effort),
		Kind:            kind,
		Prompt:          strings.TrimSpace(*prompt),
		RepoPath:        strings.TrimSpace(*repo),
		WorktreePath:    strings.TrimSpace(*worktree),
		FocusPaths:      splitCSV(*focus),
		GroupID:         strings.TrimSpace(*group),
		TaskID:          strings.TrimSpace(*task),
		TimeoutSec:      *timeout,
	}
	switch kind {
	case "inspect":
		req.IncludeGitHistory = includeGitHistory != nil && *includeGitHistory
	case "review":
		if baseRef != nil {
			req.BaseRef = strings.TrimSpace(*baseRef)
		}
		if specPaths != nil {
			req.SpecPaths = splitCSV(*specPaths)
		}
	case "test":
		if specPaths != nil {
			req.SpecPaths = splitCSV(*specPaths)
		}
		if testCommands != nil {
			req.TestCommands = splitCSV(*testCommands)
		}
	case "triage":
		if logPaths != nil {
			req.LogPaths = splitCSV(*logPaths)
		}
		if allowReproBool != nil {
			value := *allowReproBool
			req.AllowRepro = &value
		}
	}
	return req, nil
}

// cmdHelperList 按仓库/类型/任务组过滤 Helper 运行记录。
func cmdHelperList(args []string) int {
	fs := newCommand("helper list")
	repo := fs.String("repo", "", "按仓库路径过滤")
	kind := fs.String("kind", "", "按类型过滤：inspect|review|test|triage")
	group := fs.String("group", "", "按任务组 ID 过滤")
	limit := fs.Int("limit", 20, "返回条数上限")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if len(pos) > 0 {
		return fail(fmt.Errorf("unexpected positional arguments: %v", pos))
	}
	path, err := buildHelperListPath(*repo, *kind, *group, *limit)
	if err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodGet, path, nil)
}

// buildHelperListPath 组装 list 查询串并校验 kind/limit。
func buildHelperListPath(repo, kind, group string, limit int) (string, error) {
	query := url.Values{}
	if trimmed := strings.TrimSpace(repo); trimmed != "" {
		query.Set("repo", trimmed)
	}
	if trimmed := strings.ToLower(strings.TrimSpace(kind)); trimmed != "" {
		if !model.IsValidHelperKind(trimmed) {
			return "", errors.New("kind must be inspect, review, test or triage")
		}
		query.Set("kind", trimmed)
	}
	if trimmed := strings.TrimSpace(group); trimmed != "" {
		query.Set("group", trimmed)
	}
	if limit <= 0 {
		return "", errors.New("limit must be a positive integer")
	}
	query.Set("limit", strconv.Itoa(limit))
	return "/api/v1/helper/runs?" + query.Encode(), nil
}

// cmdHelperShow 查看单次 Helper 运行的完整记录。
func cmdHelperShow(args []string) int {
	fs := newCommand("helper show")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub helper show <run_id>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodGet, "/api/v1/helper/runs/"+escapePath(pos[0]), nil)
}
