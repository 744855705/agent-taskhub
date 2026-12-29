package server

import (
	"net/http"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestExecutorGitIdentityUpfrontValidation 验证控制面在 start-group 前置拦截未配置 Git 身份的执行器，
// 并在传入临时 git_user_name/git_user_email 时放行并写入 group 级临时覆盖。
func TestExecutorGitIdentityUpfrontValidation(t *testing.T) {
	h := newHarness(t)

	// 1. 注册一个上报 git_identity.configured=false 的执行器（模拟未配 git 身份的远端/新机执行器）。
	regOut := h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "remote-no-git",
		"display_name": "Remote No-Git Executor",
		"kind":         "remote",
		"capabilities": map[string]bool{"auto_session": true, "steer": true},
		"git_identity": map[string]any{
			"configured": false,
		},
	}, http.StatusOK)
	execMap, _ := regOut["executor"].(map[string]any)
	gitIDMap, _ := execMap["git_identity"].(map[string]any)
	if gitIDMap == nil || gitIDMap["configured"] != false {
		t.Fatalf("expected git_identity.configured=false, got %v", execMap)
	}

	// 2. 创建 staged 任务组。
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":           "G-GIT-ID-1",
		"repo_path":          h.repo,
		"base_commit":        "HEAD",
		"integration_branch": "taskhub/G-GIT-ID-1",
		"title":              "Git Identity Precheck",
		"tasks": []map[string]any{
			{
				"task_id":  "G-GIT-ID-1-T01",
				"title":    "Task 1",
				"task_dir": ".tasks/G-GIT-ID-1/T01",
			},
		},
	}, http.StatusCreated)

	// 3. 无临时身份覆盖启动：必须被前置拦截返回 400 missing_git_identity。
	errResp := h.mustDo(http.MethodPost, "/api/v1/groups/G-GIT-ID-1/start", testArchitectToken, map[string]any{
		"executor":         "remote-no-git",
		"model":            "test-model",
		"reasoning_effort": "high",
	}, http.StatusBadRequest)
	errObj, _ := errResp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != "missing_git_identity" {
		t.Fatalf("expected missing_git_identity error, got %v", errResp)
	}

	// 4. 传入临时 git_user_name + git_user_email：前置校验放行并成功启动。
	h.mustDo(http.MethodPost, "/api/v1/groups/G-GIT-ID-1/start", testArchitectToken, map[string]any{
		"executor":         "remote-no-git",
		"model":            "test-model",
		"reasoning_effort": "high",
		"git_user_name":    "Temp Author",
		"git_user_email":   "temp@example.com",
	}, http.StatusOK)

	ov := h.server.groupGitOverride("G-GIT-ID-1")
	if !ov.Valid() || ov.Name != "Temp Author" || ov.Email != "temp@example.com" {
		t.Fatalf("expected group git override stored, got %+v", ov)
	}

	// 5. 本地仓库无任何 git 身份且无执行器身份时，同样在 start-group 前置拦截。
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "empty.gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("TASKHUB_GIT_USER_NAME", "")
	t.Setenv("TASKHUB_GIT_USER_EMAIL", "")
	bareRepo := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"-c", "user.name=Init", "-c", "user.email=init@example.com", "commit", "--allow-empty", "-m", "init"},
	} {
		cmd := exec.Command("git", args...)
		cmd.Dir = bareRepo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":           "G-GIT-ID-2",
		"repo_path":          bareRepo,
		"base_commit":        "HEAD",
		"integration_branch": "taskhub/G-GIT-ID-2",
		"title":              "Local No Identity",
		"tasks": []map[string]any{
			{
				"task_id":  "G-GIT-ID-2-T01",
				"title":    "Task 1",
				"task_dir": ".tasks/G-GIT-ID-2/T01",
			},
		},
	}, http.StatusCreated)
	localErr := h.mustDo(http.MethodPost, "/api/v1/groups/G-GIT-ID-2/start", testArchitectToken, map[string]any{
		"executor":         "unregistered-exec",
		"model":            "m1",
		"reasoning_effort": "low",
	}, http.StatusBadRequest)
	localErrObj, _ := localErr["error"].(map[string]any)
	if localErrObj == nil || localErrObj["code"] != "missing_git_identity" {
		t.Fatalf("expected missing_git_identity on local repo without git config, got %v", localErr)
	}
}
