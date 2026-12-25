package server

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestV13GroupNotesImmutableTitleFilterAndDeleteStaged(t *testing.T) {
	h := newHarness(t)

	groupDir := filepath.Join(h.repo, ".tasks", "G261225-001-demo")
	if err := os.MkdirAll(filepath.Join(groupDir, "T01"), 0o755); err != nil {
		t.Fatalf("mkdir group dir: %v", err)
	}
	designRel := ".tasks/G261225-001-demo/DESIGN.md"
	designContent := "# 总需求与设计定稿\n\n## 背景与痛点\n需要在一页内完整看懂原始需求与前因后果。\n\n## 最终要达成的目标\n独立详情页直接呈现原始设计文档与代码脉络。\n\n## 影响面评估\n仅涉及控制台接口与前端页面。\n"
	if err := os.WriteFile(filepath.Join(h.repo, designRel), []byte(designContent), 0o644); err != nil {
		t.Fatalf("write DESIGN.md: %v", err)
	}

	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":        "G261225-001",
		"repo_path":       h.repo,
		"base_commit":     h.base,
		"title":           "Locked Original Title",
		"notes":           "human draft note",
		"purpose":         "验证任务组详情页的目的展示",
		"goal":            "让用户一眼看清组目标与备注",
		"impact_scope":    "仅影响本地控制台与 SQLite 元数据",
		"design_doc_path": designRel,
		"manifest_path":   ".tasks/G261225-001-demo/MANIFEST.md",
		"tasks": []map[string]any{
			{
				"task_id":      "G261225-001-T01",
				"title":        "First",
				"notes":        "task note",
				"purpose":      "子任务目的",
				"goal":         "子任务目标",
				"impact_scope": "单文件改动",
				"task_dir":     ".tasks/G261225-001-demo/T01",
			},
			{
				"task_id":    "G261225-001-T02",
				"title":      "Second",
				"task_dir":   ".tasks/G261225-001-demo/T02",
				"depends_on": []string{"G261225-001-T01"},
			},
		},
	}, http.StatusCreated)

	// Group detail includes overview, original design_doc, stats, git_summary, timeline.
	gDetail := h.mustDo(http.MethodGet, "/api/v1/groups/G261225-001/detail", testArchitectToken, nil, http.StatusOK)
	gOv, _ := gDetail["overview"].(map[string]any)
	if gOv["purpose"] != "验证任务组详情页的目的展示" || gOv["goal"] != "让用户一眼看清组目标与备注" || gOv["impact_scope"] != "仅影响本地控制台与 SQLite 元数据" {
		t.Fatalf("unexpected group detail overview: %v", gOv)
	}
	gDesign, _ := gDetail["design_doc"].(map[string]any)
	if gDesign["exists"] != true || !strings.Contains(gDesign["content"].(string), "总需求与设计定稿") {
		t.Fatalf("expected group detail design_doc, got: %v", gDesign)
	}
	gStats, _ := gDetail["stats"].(map[string]any)
	if gStats["total_tasks"] != float64(2) {
		t.Fatalf("expected stats.total_tasks=2, got: %v", gStats)
	}

	// Task detail includes parent group's original design_doc + upstream/downstream causality links.
	tDetail := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-001-T01/detail", testArchitectToken, nil, http.StatusOK)
	tOv, _ := tDetail["overview"].(map[string]any)
	if tOv["purpose"] != "子任务目的" || tOv["goal"] != "子任务目标" || tOv["impact_scope"] != "单文件改动" {
		t.Fatalf("unexpected task detail overview: %v", tOv)
	}
	tDesign, _ := tDetail["design_doc"].(map[string]any)
	if tDesign["exists"] != true || !strings.Contains(tDesign["content"].(string), "需要在一页内完整看懂原始需求与前因后果") {
		t.Fatalf("expected task detail to include group design_doc, got: %v", tDesign)
	}
	down, _ := tDetail["downstream_tasks"].([]any)
	if len(down) != 1 || down[0].(map[string]any)["task_id"] != "G261225-001-T02" {
		t.Fatalf("expected downstream_tasks=[T02], got: %v", down)
	}
	t2Detail := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-001-T02/detail", testArchitectToken, nil, http.StatusOK)
	up, _ := t2Detail["upstream_tasks"].([]any)
	if len(up) != 1 || up[0].(map[string]any)["task_id"] != "G261225-001-T01" {
		t.Fatalf("expected upstream_tasks=[T01], got: %v", up)
	}

	// Task notes: executor forbidden (403), mutating title rejected (400), architect notes update succeeds.
	if c, _ := h.do(http.MethodPatch, "/api/v1/tasks/G261225-001-T01/notes", testExecutorToken, map[string]any{"notes": "no"}); c != http.StatusForbidden {
		t.Fatalf("executor patch task notes = %d, want 403", c)
	}
	if c, _ := h.do(http.MethodPatch, "/api/v1/tasks/G261225-001-T01/notes", testArchitectToken, map[string]any{"title": "hack", "notes": "ok"}); c != http.StatusBadRequest {
		t.Fatalf("mutating task title = %d, want 400", c)
	}
	tUpdated := h.mustDo(http.MethodPatch, "/api/v1/tasks/G261225-001-T01/notes", testArchitectToken, map[string]any{"notes": "updated task note"}, http.StatusOK)
	tObj, _ := tUpdated["task"].(map[string]any)
	if tObj["notes"] != "updated task note" || tObj["title"] != "First" {
		t.Fatalf("unexpected updated task: %v", tObj)
	}

	listed := h.mustDo(http.MethodGet, "/api/v1/groups?status=staged", testArchitectToken, nil, http.StatusOK)
	groups, _ := listed["groups"].([]any)
	if len(groups) != 1 {
		t.Fatalf("expected 1 staged group, got %d", len(groups))
	}

	info := h.mustDo(http.MethodGet, "/api/v1/groups/G261225-001", testArchitectToken, nil, http.StatusOK)
	grp, _ := info["group"].(map[string]any)
	if grp["notes"] != "human draft note" || grp["manifest_path"] != ".tasks/G261225-001-demo/MANIFEST.md" || grp["design_doc_path"] != designRel {
		t.Fatalf("unexpected group info: %v", grp)
	}

	// Executor must receive 403 on notes update & staged deletion.
	code, _ := h.do(http.MethodPatch, "/api/v1/groups/G261225-001/notes", testExecutorToken, map[string]any{"notes": "hack"})
	if code != http.StatusForbidden {
		t.Fatalf("executor patch notes = %d, want 403", code)
	}
	code, _ = h.do(http.MethodDelete, "/api/v1/groups/G261225-001", testExecutorToken, nil)
	if code != http.StatusForbidden {
		t.Fatalf("executor delete group = %d, want 403", code)
	}

	// Mutating title via notes endpoint must be rejected with 400.
	code, _ = h.do(http.MethodPatch, "/api/v1/groups/G261225-001/notes", testArchitectToken, map[string]any{
		"title": "Mutated Title",
		"notes": "note",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("mutating title via notes endpoint = %d, want 400", code)
	}

	updated := h.mustDo(http.MethodPatch, "/api/v1/groups/G261225-001/notes", testArchitectToken, map[string]any{
		"notes": "approved for evening run",
	}, http.StatusOK)
	ugrp, _ := updated["group"].(map[string]any)
	if ugrp["notes"] != "approved for evening run" || ugrp["title"] != "Locked Original Title" {
		t.Fatalf("unexpected updated group: %v", ugrp)
	}

	h.mustDo(http.MethodDelete, "/api/v1/groups/G261225-001", testArchitectToken, nil, http.StatusOK)
	code, _ = h.do(http.MethodGet, "/api/v1/groups/G261225-001", testArchitectToken, nil)
	if code != http.StatusNotFound {
		t.Fatalf("deleted group get = %d, want 404", code)
	}
}
