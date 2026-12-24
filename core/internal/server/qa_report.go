package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// 托管问答块在 delivery_report.md 中的固定锚点注释块。
//
// 与问题账本块各自独立替换：作者正文、issues 锚点块与 qa 锚点块必须三方共存，
// 任何一次同步都只能替换自己锚点之间的内容，绝不重写整份文件。
const (
	qaAnchorStart  = "<!-- taskhub:qa:start -->"
	qaAnchorEnd    = "<!-- taskhub:qa:end -->"
	qaSectionTitle = "## 托管问答记录"
	qaTableHeader  = "| 问题 ID | 来源 | 状态 | 问题 | 回答 |"
	qaTableDivider = "|---|---|---|---|---|"
)

// syncTaskReportQuestions 按任务当前数据库状态重写主仓 delivery_report.md 的问答锚点块。
func (s *Server) syncTaskReportQuestions(ctx context.Context, taskID string) (string, error) {
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	group, err := s.engine.GetGroup(ctx, task.GroupID)
	if err != nil {
		return "", err
	}
	questions, err := s.engine.ListQuestions(ctx, taskID, "")
	if err != nil {
		return "", err
	}
	return s.syncReportQuestions(group, task, questions)
}

// syncReportQuestions 原子地把托管问答账本写进主仓 delivery_report.md 的 qa 锚点块。
func (s *Server) syncReportQuestions(group *model.Group, task *model.Task, questions []model.TaskQuestion) (string, error) {
	if group == nil || task == nil {
		return "", errors.New("sync qa report: nil group or task")
	}
	if strings.TrimSpace(group.RepoPath) == "" {
		return "", errors.New("sync qa report: group has no repository path")
	}
	if strings.TrimSpace(task.TaskDir) == "" {
		return "", errors.New("sync qa report: task has no task directory")
	}
	root, err := filepath.Abs(group.RepoPath)
	if err != nil {
		return "", fmt.Errorf("resolve repository path: %w", err)
	}
	root = filepath.Clean(root)
	target := filepath.Clean(filepath.Join(root, task.TaskDir, deliveryReportFileName))
	if !pathWithin(root, target) {
		return "", errors.New("sync qa report: report path escapes repository")
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return "", fmt.Errorf("resolve report path: %w", err)
	}
	relSlash := filepath.ToSlash(rel)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return relSlash, fmt.Errorf("create report directory: %w", err)
	}
	block := qaMarkdownBlock(questions)
	content, err := os.ReadFile(target)
	switch {
	case err == nil:
		updated, mergeErr := mergeQABlock(string(content), block)
		if mergeErr != nil {
			return relSlash, mergeErr
		}
		content = []byte(updated)
	case errors.Is(err, os.ErrNotExist):
		content = []byte(qaReportSkeleton(group, task, block))
	default:
		return relSlash, fmt.Errorf("read report: %w", err)
	}
	if err := writeFileAtomic(target, content); err != nil {
		return relSlash, err
	}
	return relSlash, nil
}

// mergeQABlock 把新的问答锚点块并入既有文件内容，只替换自己锚点范围。
func mergeQABlock(existing, block string) (string, error) {
	start := strings.Index(existing, qaAnchorStart)
	end := strings.Index(existing, qaAnchorEnd)
	if start >= 0 && end > start {
		var b strings.Builder
		b.WriteString(existing[:start])
		b.WriteString(block)
		b.WriteString(existing[end+len(qaAnchorEnd):])
		return b.String(), nil
	}
	trimmed := strings.TrimRight(existing, "\n")
	var b strings.Builder
	b.WriteString(trimmed)
	if trimmed != "" {
		b.WriteString("\n\n")
	}
	b.WriteString(qaSectionTitle + "\n\n")
	b.WriteString(block)
	b.WriteString("\n")
	return b.String(), nil
}

// qaReportSkeleton 生成交付报告尚不存在时的问答骨架。
func qaReportSkeleton(group *model.Group, task *model.Task, block string) string {
	var b strings.Builder
	b.WriteString("# 交付报告：" + task.TaskID + "\n\n")
	b.WriteString("- **Group ID**: `" + group.GroupID + "`\n")
	b.WriteString("- **Task ID**: `" + task.TaskID + "`\n")
	b.WriteString("- **Effective Base Commit**: `" + effectiveBaseCommit(group, task) + "`\n\n")
	b.WriteString(qaSectionTitle + "\n\n")
	b.WriteString(block)
	b.WriteString("\n")
	return b.String()
}

// qaMarkdownBlock 渲染问答锚点块内的整张托管问答表。
func qaMarkdownBlock(questions []model.TaskQuestion) string {
	var b strings.Builder
	b.WriteString(qaAnchorStart + "\n")
	b.WriteString(qaTableHeader + "\n")
	b.WriteString(qaTableDivider + "\n")
	for _, q := range questions {
		answer := firstNonEmpty(q.AnswerText, q.AnswersJSON, "待回答")
		b.WriteString("| " + strings.Join([]string{
			escapeMarkdownCell(q.QuestionID),
			escapeMarkdownCell(q.Source),
			escapeMarkdownCell(q.Status),
			escapeMarkdownCell(questionSummary(q.QuestionsJSON)),
			escapeMarkdownCell(answer),
		}, " | ") + " |\n")
	}
	b.WriteString(qaAnchorEnd)
	return b.String()
}

// questionSummary 把 questions_json 压缩成一行可读摘要（解析失败回退原文）。
func questionSummary(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "-"
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(trimmed), &items); err != nil || len(items) == 0 {
		return trimmed
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		text, _ := item["question"].(string)
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if id, ok := item["id"].(string); ok && strings.TrimSpace(id) != "" {
			parts = append(parts, strings.TrimSpace(id)+": "+text)
		} else {
			parts = append(parts, text)
		}
	}
	if len(parts) == 0 {
		return trimmed
	}
	return strings.Join(parts, "; ")
}
