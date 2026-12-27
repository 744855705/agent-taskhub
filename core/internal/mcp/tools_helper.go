package mcp

import (
	"context"
	"encoding/json"
	"fmt"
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

// v2.2 Helper 工具集：仅 Architect 可见，逐一映射到 /api/v1/helper/* 控制面。

// helperRunToolArgs 汇总四类 Helper 调用的可选参数；各工具 schema 只暴露自身专属字段。
type helperRunToolArgs struct {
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

// helperInspectTool 构造 helper_inspect 工具。
func (s *Server) helperInspectTool() tool {
	return tool{
		Name:        "helper_inspect",
		Description: "【Architect 特权】让 Helper 以只读模式检查指定仓库并定位代码事实，返回紧凑结果与全量留痕。",
		InputSchema: jsonObject(map[string]any{
			"prompt":              strProp("必填：一次性的明确检查问题或任务说明"),
			"repo_path":           strProp("必填：仓库绝对路径"),
			"worktree_path":       strProp("可选：任务 worktree 绝对路径"),
			"focus_paths":         arrayProp("可选：重点查看的仓库相对路径列表"),
			"include_git_history": boolProp("可选：是否包含只读 git 历史信息"),
			"group_id":            strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":             strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":         numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "inspect", args)
		},
	}
}

// helperReviewTool 构造 helper_review 工具。
func (s *Server) helperReviewTool() tool {
	return tool{
		Name:        "helper_review",
		Description: "【Architect 特权】让 Helper 以只读模式复核代码/改动，返回紧凑结果与全量留痕。",
		InputSchema: jsonObject(map[string]any{
			"prompt":        strProp("必填：一次性的明确复核问题或任务说明"),
			"repo_path":     strProp("必填：仓库绝对路径"),
			"worktree_path": strProp("可选：任务 worktree 绝对路径"),
			"base_ref":      strProp("可选：复核基线 ref（如 main）"),
			"spec_paths":    arrayProp("可选：规格/设计文档路径列表"),
			"focus_paths":   arrayProp("可选：重点查看的仓库相对路径列表"),
			"group_id":      strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":       strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":   numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "review", args)
		},
	}
}

// helperTestTool 构造 helper_test 工具。
func (s *Server) helperTestTool() tool {
	return tool{
		Name:        "helper_test",
		Description: "【Architect 特权】让 Helper 以 test 模式运行测试/回归（前后 git 防污染检测），返回紧凑结果与全量留痕。",
		InputSchema: jsonObject(map[string]any{
			"prompt":        strProp("必填：一次性的明确测试/回归任务说明"),
			"repo_path":     strProp("必填：仓库绝对路径"),
			"worktree_path": strProp("可选：任务 worktree 绝对路径"),
			"spec_paths":    arrayProp("可选：规格/测试说明路径列表"),
			"test_commands": arrayProp("可选：建议运行的测试命令列表"),
			"focus_paths":   arrayProp("可选：重点查看的仓库相对路径列表"),
			"group_id":      strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":       strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":   numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "test", args)
		},
	}
}

// helperTriageTool 构造 helper_triage 工具。
func (s *Server) helperTriageTool() tool {
	return tool{
		Name:        "helper_triage",
		Description: "【Architect 特权】让 Helper 对报错/日志做分诊；allow_repro=true 时可进入 test 模式复现。",
		InputSchema: jsonObject(map[string]any{
			"prompt":        strProp("必填：一次性的明确分诊问题说明"),
			"repo_path":     strProp("必填：仓库绝对路径"),
			"worktree_path": strProp("可选：任务 worktree 绝对路径"),
			"log_paths":     arrayProp("可选：日志文件路径列表"),
			"allow_repro":   boolProp("可选：是否允许复现（默认 true）"),
			"focus_paths":   arrayProp("可选：重点查看的仓库相对路径列表"),
			"group_id":      strProp("可选：任务组 ID（仅索引关联）"),
			"task_id":       strProp("可选：任务 ID（仅索引关联）"),
			"timeout_sec":   numProp("可选：本次调用超时（秒，默认 1800，上限 3600）"),
		}, "prompt", "repo_path"),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			return s.callHelperRun(ctx, "triage", args)
		},
	}
}

// callHelperRun 校验必填参数并调用 POST /api/v1/helper/runs。
func (s *Server) callHelperRun(ctx context.Context, kind string, args json.RawMessage) (any, error) {
	var in helperRunToolArgs
	if err := decodeArgs(args, &in); err != nil {
		return nil, err
	}
	if err := s.requiredString("prompt", in.Prompt); err != nil {
		return nil, err
	}
	if err := s.requiredString("repo_path", in.RepoPath); err != nil {
		return nil, err
	}
	body := map[string]any{
		"kind":      kind,
		"prompt":    strings.TrimSpace(in.Prompt),
		"repo_path": strings.TrimSpace(in.RepoPath),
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

// helperConfigureTool 构造 helper_configure 工具：无参查询路由，传参更新路由。
func (s *Server) helperConfigureTool() tool {
	return tool{
		Name:        "helper_configure",
		Description: "【Architect 特权】不传参数时查询当前 Helper 路由；传参时校验并更新执行器/模型/推理强度路由。",
		InputSchema: jsonObject(map[string]any{
			"executor":         strProp("可选：目标执行器 ID（须在线且声明 helper 能力）"),
			"model":            strProp("可选：目标模型 ID"),
			"model_provider":   strProp("可选：模型提供方 ID"),
			"reasoning_effort": strProp("可选：推理强度档位（如 low/medium/high 或 default）"),
		}),
		handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in struct {
				Executor        string `json:"executor"`
				Model           string `json:"model"`
				ModelProvider   string `json:"model_provider"`
				ReasoningEffort string `json:"reasoning_effort"`
			}
			if err := decodeArgs(args, &in); err != nil {
				return nil, err
			}
			executor := strings.TrimSpace(in.Executor)
			modelID := strings.TrimSpace(in.Model)
			provider := strings.TrimSpace(in.ModelProvider)
			effort := strings.TrimSpace(in.ReasoningEffort)
			if executor == "" && modelID == "" && provider == "" && effort == "" {
				return s.call(ctx, "GET", "/api/v1/helper/route", nil)
			}
			if executor == "" || modelID == "" || effort == "" {
				return nil, fmt.Errorf("executor, model and reasoning_effort are required to configure helper route")
			}
			body := map[string]any{
				"executor_id":      executor,
				"model_id":         modelID,
				"reasoning_effort": effort,
			}
			if provider != "" {
				body["provider"] = provider
			}
			return s.call(ctx, "PUT", "/api/v1/helper/route", body)
		},
	}
}
