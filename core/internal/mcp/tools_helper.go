package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

const (
	helperDefaultTimeoutSec = 1800
	helperMaxTimeoutSec     = 3600
	helperClientBuffer      = 30 * time.Second
)

func helperClientTimeout(timeoutSec int) time.Duration {
	effective := timeoutSec
	if effective <= 0 {
		effective = helperDefaultTimeoutSec
	} else if effective > helperMaxTimeoutSec {
		effective = helperMaxTimeoutSec
	}
	return time.Duration(effective)*time.Second + helperClientBuffer
}

// Helper 工具集：仅 Architect 可见，无全局/默认路由配置。
// 每次调用前必须先向用户确认目标执行器、模型与推理强度，并显式通过 TaskHub API 传入。

type helperRunToolArgs struct {
	Executor          string   `json:"executor"`
	Model             string   `json:"model"`
	ModelProvider     string   `json:"model_provider"`
	ReasoningEffort   string   `json:"reasoning_effort"`
	Prompt            string   `json:"prompt"`
	RepoPath          string   `json:"repo_path"`
	WorktreePath      string   `json:"worktree_path"`
	FocusPaths        []string `json:"focus_paths"`
	GroupID           string   `json:"group_id"`
	TaskID            string   `json:"task_id"`
	TimeoutSec        int      `json:"timeout_sec"`
	IncludeGitHistory bool     `json:"include_git_history"`
	BaseRef           string   `json:"base_ref"`
	SpecPaths         []string `json:"spec_paths"`
	TestCommands      []string `json:"test_commands"`
	LogPaths          []string `json:"log_paths"`
	AllowRepro        *bool    `json:"allow_repro"`
}

func boolProp(description string) map[string]any {
	return map[string]any{"type": "boolean", "description": description}
}

func (s *Server) helperInspectTool() tool {
	return tool{
		Name:        "helper_inspect",
		Description: "【Architect 特权】经 TaskHub 派发只读 Helper 检查仓库与代码事实；无默认配置，调用前必须询问用户并显式传入 executor/model/reasoning_effort。",
		InputSchema: jsonObject(map[string]any{
			"executor":            strProp("必填：本次调用的目标执行器 ID（须在线且已授权，支持 helper 能力）"),
			"model":               strProp("必填：本次调用的目标模型 ID"),
			"model_provider":      strProp("可选：模型提供方 ID"),
			"reasoning_effort":    strProp("必填：本次调用的推理强度档位（如 low/medium/high）"),
			"prompt":              strProp("必填：一次性的明确检查问题或任务说明"),
			"repo_path":           strProp("必填：仓库路径或项目标识"),
			"worktree_path":       strProp("可选：任务 worktree 路径"),
			"focus_paths":         arrayProp("可选：重点查看的仓库相对路径列表"),
			"include_git_history": boolProp("可选：是否包含只读 git 历史信息"),
			"group_id":            strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":             strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":         numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "executor", "model", "reasoning_effort", "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "inspect", args)
		},
	}
}

func (s *Server) helperReviewTool() tool {
	return tool{
		Name:        "helper_review",
		Description: "【Architect 特权】经 TaskHub 派发只读 Helper 复核代码/改动；无默认配置，调用前必须询问用户并显式传入 executor/model/reasoning_effort。",
		InputSchema: jsonObject(map[string]any{
			"executor":         strProp("必填：本次调用的目标执行器 ID（须在线且已授权，支持 helper 能力）"),
			"model":            strProp("必填：本次调用的目标模型 ID"),
			"model_provider":   strProp("可选：模型提供方 ID"),
			"reasoning_effort": strProp("必填：本次调用的推理强度档位（如 low/medium/high）"),
			"prompt":           strProp("必填：一次性的明确复核问题或任务说明"),
			"repo_path":        strProp("必填：仓库路径或项目标识"),
			"worktree_path":    strProp("可选：任务 worktree 路径"),
			"base_ref":         strProp("可选：复核基线 ref（如 main）"),
			"spec_paths":       arrayProp("可选：规格/设计文档路径列表"),
			"focus_paths":      arrayProp("可选：重点查看的仓库相对路径列表"),
			"group_id":         strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":          strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":      numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "executor", "model", "reasoning_effort", "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "review", args)
		},
	}
}

func (s *Server) helperTestTool() tool {
	return tool{
		Name:        "helper_test",
		Description: "【Architect 特权】经 TaskHub 派发 Helper 运行测试/回归；无默认配置，调用前必须询问用户并显式传入 executor/model/reasoning_effort。",
		InputSchema: jsonObject(map[string]any{
			"executor":         strProp("必填：本次调用的目标执行器 ID（须在线且已授权，支持 helper 能力）"),
			"model":            strProp("必填：本次调用的目标模型 ID"),
			"model_provider":   strProp("可选：模型提供方 ID"),
			"reasoning_effort": strProp("必填：本次调用的推理强度档位（如 low/medium/high）"),
			"prompt":           strProp("必填：一次性的明确测试/回归任务说明"),
			"repo_path":        strProp("必填：仓库路径或项目标识"),
			"worktree_path":    strProp("可选：任务 worktree 路径"),
			"spec_paths":       arrayProp("可选：规格/测试说明路径列表"),
			"test_commands":    arrayProp("可选：建议运行的测试命令列表"),
			"focus_paths":      arrayProp("可选：重点查看的仓库相对路径列表"),
			"group_id":         strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":          strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":      numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "executor", "model", "reasoning_effort", "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "test", args)
		},
	}
}

func (s *Server) helperTriageTool() tool {
	return tool{
		Name:        "helper_triage",
		Description: "【Architect 特权】经 TaskHub 派发 Helper 对报错/日志做分诊；无默认配置，调用前必须询问用户并显式传入 executor/model/reasoning_effort。",
		InputSchema: jsonObject(map[string]any{
			"executor":         strProp("必填：本次调用的目标执行器 ID（须在线且已授权，支持 helper 能力）"),
			"model":            strProp("必填：本次调用的目标模型 ID"),
			"model_provider":   strProp("可选：模型提供方 ID"),
			"reasoning_effort": strProp("必填：本次调用的推理强度档位（如 low/medium/high）"),
			"prompt":           strProp("必填：一次性的明确分诊问题说明"),
			"repo_path":        strProp("必填：仓库路径或项目标识"),
			"worktree_path":    strProp("可选：任务 worktree 路径"),
			"log_paths":        arrayProp("可选：日志文件路径列表"),
			"allow_repro":      boolProp("可选：是否允许复现（默认 true）"),
			"focus_paths":      arrayProp("可选：重点查看的仓库相对路径列表"),
			"group_id":         strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":          strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":      numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "executor", "model", "reasoning_effort", "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "triage", args)
		},
	}
}

// callHelperRun 校验必填参数（含执行器三元组）并经 TaskHub 调用 POST /api/v1/helper/runs。
func (s *Server) callHelperRun(ctx context.Context, kind string, args json.RawMessage) (any, error) {
	var in helperRunToolArgs
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if err := s.requiredString("executor", in.Executor); err != nil {
		return nil, err
	}
	if err := s.requiredString("model", in.Model); err != nil {
		return nil, err
	}
	if err := s.requiredString("reasoning_effort", in.ReasoningEffort); err != nil {
		return nil, err
	}
	if err := s.requiredString("prompt", in.Prompt); err != nil {
		return nil, err
	}
	if err := s.requiredString("repo_path", in.RepoPath); err != nil {
		return nil, err
	}
	body := map[string]any{
		"executor_id":      strings.TrimSpace(in.Executor),
		"model_id":         strings.TrimSpace(in.Model),
		"reasoning_effort": strings.TrimSpace(in.ReasoningEffort),
		"kind":             kind,
		"prompt":           strings.TrimSpace(in.Prompt),
		"repo_path":        strings.TrimSpace(in.RepoPath),
	}
	if v := strings.TrimSpace(in.ModelProvider); v != "" {
		body["provider"] = v
	}
	if v := strings.TrimSpace(in.WorktreePath); v != "" {
		body["worktree_path"] = v
	}
	if len(in.FocusPaths) > 0 {
		body["focus_paths"] = in.FocusPaths
	}
	if v := strings.TrimSpace(in.GroupID); v != "" {
		body["group_id"] = v
	}
	if v := strings.TrimSpace(in.TaskID); v != "" {
		body["task_id"] = v
	}
	if in.TimeoutSec > 0 {
		body["timeout_sec"] = in.TimeoutSec
	}
	switch kind {
	case "inspect":
		if in.IncludeGitHistory {
			body["include_git_history"] = true
		}
	case "review":
		if v := strings.TrimSpace(in.BaseRef); v != "" {
			body["base_ref"] = v
		}
		if len(in.SpecPaths) > 0 {
			body["spec_paths"] = in.SpecPaths
		}
	case "test":
		if len(in.SpecPaths) > 0 {
			body["spec_paths"] = in.SpecPaths
		}
		if len(in.TestCommands) > 0 {
			body["test_commands"] = in.TestCommands
		}
	case "triage":
		if len(in.LogPaths) > 0 {
			body["log_paths"] = in.LogPaths
		}
		if in.AllowRepro != nil {
			body["allow_repro"] = *in.AllowRepro
		}
	}
	return s.callWithTimeout(ctx, "POST", "/api/v1/helper/runs", body, helperClientTimeout(in.TimeoutSec))
}
