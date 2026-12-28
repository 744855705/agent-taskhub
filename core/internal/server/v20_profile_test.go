package server

import (
	"context"
	"net/http"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestV20ExecutorProfileRegistrationListAndIsolation 覆盖 profile 注册裁剪、列表返回、空值省略与多执行器隔离。
func TestV20ExecutorProfileRegistrationListAndIsolation(t *testing.T) {
	h := newHarness(t)

	web := h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "dsh-web",
		"display_name": "DSH Web",
		"kind":         "dsh",
		"profile":      "  web  ",
		"models": []map[string]any{
			{"id": "model-web", "provider": "p-web", "display_name": "Web Model"},
		},
	}, http.StatusOK)
	webRecord, _ := web["executor"].(map[string]any)
	if webRecord["profile"] != "web" {
		t.Fatalf("dsh-web profile = %v want web", webRecord["profile"])
	}

	desktop := h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "dsh-desktop",
		"display_name": "DSH Desktop",
		"kind":         "dsh",
		"profile":      "desktop",
		"models": []map[string]any{
			{"id": "model-desk", "provider": "p-desk", "display_name": "Desktop Model"},
		},
	}, http.StatusOK)
	desktopRecord, _ := desktop["executor"].(map[string]any)
	if desktopRecord["profile"] != "desktop" {
		t.Fatalf("dsh-desktop profile = %v want desktop", desktopRecord["profile"])
	}

	codex := h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "codex",
		"display_name": "Codex Client",
		"kind":         "codex",
		"profile":      "   ",
	}, http.StatusOK)
	codexRecord, _ := codex["executor"].(map[string]any)
	if _, ok := codexRecord["profile"]; ok {
		t.Fatalf("empty profile must be omitted: %v", codexRecord["profile"])
	}

	// 列表与在线过滤均返回已落库 profile，空值保持省略。
	for _, path := range []string{"/api/v1/executors", "/api/v1/executors?online=true"} {
		body := h.mustDo(http.MethodGet, path, testArchitectToken, nil, http.StatusOK)
		list, _ := body["executors"].([]any)
		byID := map[string]map[string]any{}
		for _, raw := range list {
			record, _ := raw.(map[string]any)
			id, _ := record["executor_id"].(string)
			byID[id] = record
		}
		if byID["dsh-web"]["profile"] != "web" || byID["dsh-desktop"]["profile"] != "desktop" {
			t.Fatalf("%s profiles = web:%v desktop:%v", path, byID["dsh-web"]["profile"], byID["dsh-desktop"]["profile"])
		}
		if _, ok := byID["codex"]["profile"]; ok {
			t.Fatalf("%s codex profile must be omitted: %v", path, byID["codex"])
		}
	}

	// 重复注册 dsh-web 只更新自身，不影响 dsh-desktop 的记录与模型列表。
	h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "dsh-web",
		"display_name": "DSH Web",
		"kind":         "dsh",
		"profile":      " web ",
		"models": []map[string]any{
			{"id": "model-web-v2", "provider": "p-web"},
		},
	}, http.StatusOK)
	all := h.mustDo(http.MethodGet, "/api/v1/executors", testArchitectToken, nil, http.StatusOK)
	list, _ := all["executors"].([]any)
	byID := map[string]map[string]any{}
	for _, raw := range list {
		record, _ := raw.(map[string]any)
		id, _ := record["executor_id"].(string)
		byID[id] = record
	}
	webModels, _ := byID["dsh-web"]["models"].([]any)
	if len(webModels) != 1 || webModels[0].(map[string]any)["id"] != "model-web-v2" {
		t.Fatalf("dsh-web models after re-register = %v", byID["dsh-web"]["models"])
	}
	desktopModels, _ := byID["dsh-desktop"]["models"].([]any)
	if byID["dsh-desktop"]["profile"] != "desktop" || len(desktopModels) != 1 || desktopModels[0].(map[string]any)["id"] != "model-desk" {
		t.Fatalf("dsh-desktop overwritten by dsh-web re-register: %v", byID["dsh-desktop"])
	}
}

// TestV20ExecutorRegistryTrimsProfile 覆盖注册中心对 profile 的空白裁剪。
func TestV20ExecutorRegistryTrimsProfile(t *testing.T) {
	h := newHarness(t)
	record, err := h.server.executors.Register(context.Background(), model.ExecutorRecord{
		ExecutorID:  "dsh-direct",
		DisplayName: "Direct",
		Kind:        "dsh",
		Profile:     "  staging  ",
	})
	if err != nil {
		t.Fatalf("register executor: %v", err)
	}
	if record.Profile != "staging" {
		t.Fatalf("profile = %q want staging", record.Profile)
	}
}
