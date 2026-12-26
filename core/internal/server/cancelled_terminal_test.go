package server

import (
	"net/http"
	"testing"
)

func createSingleTaskGroup(h *harness, groupID string) string {
	taskID := groupID + "-T01"
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Cancelled Terminal Filter Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{{
			"task_id":    taskID,
			"title":      "One",
			"task_dir":   ".tasks/" + groupID + "/" + taskID,
			"depends_on": []string{},
		}},
	}, http.StatusCreated)
	return taskID
}

func groupIDsFromList(t *testing.T, payload map[string]any) map[string]bool {
	t.Helper()
	raw, ok := payload["groups"].([]any)
	if !ok {
		t.Fatalf("groups field is not an array: %v", payload)
	}
	out := make(map[string]bool, len(raw))
	for _, item := range raw {
		entry, ok := item.(map[string]any)
		if !ok {
			t.Fatalf("group entry is not an object: %v", item)
		}
		id, _ := entry["group_id"].(string)
		out[id] = true
	}
	return out
}

// TestGroupsStatusFilterActiveAndAbandoned 覆盖 GET /api/v1/groups?status=active|abandoned|running 过滤。
func TestGroupsStatusFilterActiveAndAbandoned(t *testing.T) {
	h := newHarness(t)

	cancelledTask := createSingleTaskGroup(h, "G261226-910")
	h.mustDo(http.MethodPost, "/api/v1/groups/G261226-910/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+cancelledTask+"/cancel", testArchitectToken, map[string]any{
		"reason": "all attempts failed",
	}, http.StatusOK)
	group := h.mustDo(http.MethodGet, "/api/v1/groups/G261226-910", testArchitectToken, nil, http.StatusOK)
	groupBody, _ := group["group"].(map[string]any)
	if groupBody["status"] != "abandoned" {
		t.Fatalf("cancelled single-task group status = %v, want abandoned", groupBody["status"])
	}

	createSingleTaskGroup(h, "G261226-911")
	h.mustDo(http.MethodPost, "/api/v1/groups/G261226-911/start", testArchitectToken, nil, http.StatusOK)

	activeIds := groupIDsFromList(t, h.mustDo(http.MethodGet, "/api/v1/groups?status=active", testArchitectToken, nil, http.StatusOK))
	if activeIds["G261226-910"] {
		t.Fatal("abandoned group leaked into status=active")
	}
	if !activeIds["G261226-911"] {
		t.Fatal("running group missing from status=active")
	}

	runningIds := groupIDsFromList(t, h.mustDo(http.MethodGet, "/api/v1/groups?status=running", testArchitectToken, nil, http.StatusOK))
	if runningIds["G261226-910"] {
		t.Fatal("abandoned group leaked into status=running")
	}
	if !runningIds["G261226-911"] {
		t.Fatal("running group missing from status=running")
	}

	abandonedIds := groupIDsFromList(t, h.mustDo(http.MethodGet, "/api/v1/groups?status=abandoned", testArchitectToken, nil, http.StatusOK))
	if !abandonedIds["G261226-910"] {
		t.Fatal("abandoned group missing from status=abandoned")
	}
	if abandonedIds["G261226-911"] {
		t.Fatal("running group leaked into status=abandoned")
	}
}
