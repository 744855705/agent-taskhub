package server

import (
	"net/http"
	"testing"
	"time"
)

func TestV21ExecutorModelsAndMandatoryTripleGate(t *testing.T) {
	h := newHarness(t)

	// 1. Register an executor advertising models + supported reasoning efforts.
	regResp := h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, map[string]any{
		"executor_id":  "codex",
		"display_name": "Codex Client",
		"kind":         "codex",
		"capabilities": map[string]any{
			"auto_session":   true,
			"steer":          true,
			"interrupt":      true,
			"question_modal": false,
		},
		"models": []map[string]any{
			{
				"id":                "gpt-5.3-codex",
				"provider":          "openai",
				"display_name":      "GPT-5.3 Codex",
				"reasoning_efforts": []string{"low", "medium", "high", "xhigh"},
				"default_effort":    "high",
				"is_default":        true,
			},
		},
	}, http.StatusOK)
	execObj := regResp["executor"].(map[string]any)
	modelsList := execObj["models"].([]any)
	if len(modelsList) != 1 {
		t.Fatalf("expected 1 registered model, got %v", modelsList)
	}
	listed := h.mustDo(http.MethodGet, "/api/v1/executors?online=true", testArchitectToken, nil, http.StatusOK)
	execs := listed["executors"].([]any)
	if len(execs) != 1 || len(execs[0].(map[string]any)["models"].([]any)) != 1 {
		t.Fatalf("list-executors must expose models catalog, got %v", execs)
	}

	// 2. Route A (staging): creating a staged group WITHOUT executor/model/effort MUST succeed.
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":    "G261226-100",
		"repo_path":   h.repo,
		"base_commit": h.base,
		"title":       "Staged Without Selection",
		"tasks": []map[string]any{
			{"task_id": "G261226-100-T01", "title": "Task One", "task_dir": ".tasks/G261226-100/T01"},
		},
	}, http.StatusCreated)

	// 3. Route B (execution): missing executor / model / effort MUST each fail with 400 and keep group staged.
	if code, body := h.do(http.MethodPost, "/api/v1/groups/G261226-100/start", testArchitectToken, map[string]any{}); code != http.StatusBadRequest {
		t.Fatalf("start without executor must return 400, got %d (%v)", code, body)
	}
	if code, body := h.do(http.MethodPost, "/api/v1/groups/G261226-100/start", testArchitectToken, map[string]any{
		"executor": "codex",
	}); code != http.StatusBadRequest {
		t.Fatalf("start without model must return 400, got %d (%v)", code, body)
	}
	if code, body := h.do(http.MethodPost, "/api/v1/groups/G261226-100/start", testArchitectToken, map[string]any{
		"executor": "codex",
		"model":    "gpt-5.3-codex",
	}); code != http.StatusBadRequest {
		t.Fatalf("start without reasoning_effort must return 400, got %d (%v)", code, body)
	}

	// Verify group stayed staged after all 3 rejected starts.
	gInfo := h.mustDo(http.MethodGet, "/api/v1/groups/G261226-100", testArchitectToken, nil, http.StatusOK)
	if gInfo["group"].(map[string]any)["status"] != "staged" {
		t.Fatalf("rejected starts must leave group staged, got %v", gInfo["group"])
	}

	// 4. Starting with complete 3-tuple succeeds AND carries target_model / target_reasoning_effort in launch_session.
	collector := h.openLauncherCollector(t, "/api/v1/events/launcher?executor_id=codex")
	h.mustDo(http.MethodPost, "/api/v1/groups/G261226-100/start", testArchitectToken, map[string]any{
		"executor":         "codex",
		"model":            "gpt-5.3-codex",
		"model_provider":   "openai",
		"reasoning_effort": "high",
	}, http.StatusOK)

	events := readLauncherEvents(t, collector, 1, 300*time.Millisecond)
	if len(events) != 1 || events[0].name != "launch_session" {
		t.Fatalf("expected 1 launch_session on codex channel, got %v", events)
	}
	launch := events[0].data
	if launch["target_executor"] != "codex" || launch["target_model"] != "gpt-5.3-codex" ||
		launch["target_model_provider"] != "openai" || launch["target_reasoning_effort"] != "high" {
		t.Fatalf("launch_session missing 3-tuple fields: %v", launch)
	}
}
