package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// formatOverride 是本轮 CLI 进程的全局 --format 覆盖值；run 每轮都会重置。
var formatOverride string

// extractFormatFlag 从任意位置抽取全局 --format，默认 json，保证既有纯 JSON 输出 100% 兼容。
func extractFormatFlag(args []string) ([]string, string, error) {
	cleaned := make([]string, 0, len(args))
	format := ""
	for i := 0; i < len(args); i++ {
		current := args[i]
		switch {
		case current == "--format":
			if i+1 >= len(args) {
				return nil, "", errors.New("--format requires a value")
			}
			format = args[i+1]
			i++
		case strings.HasPrefix(current, "--format="):
			format = strings.TrimPrefix(current, "--format=")
		default:
			cleaned = append(cleaned, current)
		}
	}
	format = strings.ToLower(strings.TrimSpace(format))
	if format == "" {
		format = "json"
	}
	switch format {
	case "json", "pretty", "table":
	default:
		return nil, "", fmt.Errorf("invalid --format %q (want json|pretty|table)", format)
	}
	return cleaned, format, nil
}

// effectiveFormat 返回当前输出格式，默认 json。
func effectiveFormat() string {
	if format := strings.ToLower(strings.TrimSpace(formatOverride)); format != "" {
		return format
	}
	return "json"
}

// printFormatted 输出 pretty/table 人类可读文本。
func printFormatted(value any, format string) int {
	if format == "table" {
		if rendered, ok := renderTable(value); ok {
			_, err := fmt.Fprint(os.Stdout, rendered)
			if err != nil {
				return fail(fmt.Errorf("write output: %w", err))
			}
			return exitOK
		}
	}
	_, err := fmt.Fprint(os.Stdout, renderPretty(value))
	if err != nil {
		return fail(fmt.Errorf("write output: %w", err))
	}
	return exitOK
}

// normalizeForFormat 把任意结构（含 struct / 类型化切片）转成 JSON 同构的 map/slice 树，
// 使 pretty 与 table 渲染只需处理 map[string]any / []any / 标量。
func normalizeForFormat(value any) any {
	raw, err := json.Marshal(value)
	if err != nil {
		return value
	}
	var normalized any
	if err := json.Unmarshal(raw, &normalized); err != nil {
		return value
	}
	return normalized
}

// preferredKeyOrder 决定输出里常见字段的优先展示顺序，其余字段按字母序补齐。
var preferredKeyOrder = []string{
	"ok", "group_id", "task_id", "executor_id", "run_id", "name", "title",
	"kind", "status", "online", "detail", "fix_cmd", "repo_path",
	"integration_branch", "base_commit", "owner_architect", "created_at", "updated_at",
}

// orderedKeys 返回确定的键顺序：优先字段在前，其余按字母序。
func orderedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	seen := make(map[string]bool, len(m))
	for _, k := range preferredKeyOrder {
		if _, exists := m[k]; exists {
			keys = append(keys, k)
			seen[k] = true
		}
	}
	rest := make([]string, 0, len(m))
	for k := range m {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// isComposite 判断值是否需要展开为嵌套区块。
func isComposite(value any) bool {
	switch value.(type) {
	case map[string]any, []any:
		return true
	}
	return false
}

// scalarString 把标量转成稳定可读文本；整数值的 float64 不带小数点。
func scalarString(value any) string {
	switch v := value.(type) {
	case nil:
		return "null"
	case string:
		return v
	case bool:
		return strconv.FormatBool(v)
	case float64:
		if v == float64(int64(v)) {
			return strconv.FormatInt(int64(v), 10)
		}
		return strconv.FormatFloat(v, 'f', -1, 64)
	case map[string]any, []any:
		raw, err := json.Marshal(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(raw)
	default:
		return fmt.Sprint(v)
	}
}

// renderPretty 输出键值/区块形式的简洁人类可读文本。
func renderPretty(value any) string {
	var b strings.Builder
	writePrettyValue(&b, normalizeForFormat(value), 0)
	if b.Len() == 0 {
		b.WriteString("\n")
	} else if !strings.HasSuffix(b.String(), "\n") {
		b.WriteString("\n")
	}
	return b.String()
}

func writePrettyValue(b *strings.Builder, value any, indent int) {
	pad := strings.Repeat("  ", indent)
	switch v := value.(type) {
	case map[string]any:
		for _, key := range orderedKeys(v) {
			child := v[key]
			if isComposite(child) {
				b.WriteString(pad + key + ":\n")
				writePrettyValue(b, child, indent+1)
			} else {
				b.WriteString(pad + key + ": " + scalarString(child) + "\n")
			}
		}
	case []any:
		if len(v) == 0 {
			b.WriteString(pad + "(none)\n")
			return
		}
		for _, item := range v {
			row, isRow := item.(map[string]any)
			if !isRow {
				b.WriteString(pad + "- " + scalarString(item) + "\n")
				continue
			}
			keys := orderedKeys(row)
			if len(keys) == 0 {
				b.WriteString(pad + "-\n")
				continue
			}
			for i, key := range keys {
				child := row[key]
				prefix := pad + "  "
				if i == 0 {
					prefix = pad + "- "
				}
				if isComposite(child) {
					b.WriteString(prefix + key + ":\n")
					writePrettyValue(b, child, indent+2)
				} else {
					b.WriteString(prefix + key + ": " + scalarString(child) + "\n")
				}
			}
		}
	default:
		b.WriteString(pad + scalarString(value) + "\n")
	}
}

// tableListKeys 是列表类响应中可渲染为 ASCII 表格的切片字段优先级。
var tableListKeys = []string{
	"checks", "groups", "executors", "runs", "deliveries", "tasks",
	"items", "issues", "questions", "pending_actions", "warnings",
}

// tableKnownHeaders 为常见列表字段提供稳定列序；未列出的字段会按发现顺序补齐。
var tableKnownHeaders = map[string][]string{
	"checks":    {"name", "status", "detail", "fix_cmd"},
	"groups":    {"group_id", "title", "status", "repo_path", "integration_branch"},
	"executors": {"executor_id", "display_name", "kind", "status"},
	"runs":      {"run_id", "kind", "status", "repo_path", "created_at"},
}

// renderTable 尝试把列表类响应渲染成对齐 ASCII 表格；非列表结构返回 false 交由 pretty 回退。
func renderTable(value any) (string, bool) {
	normalized := normalizeForFormat(value)
	payload, ok := normalized.(map[string]any)
	if !ok {
		return "", false
	}
	listKey := ""
	var rows []any
	for _, key := range tableListKeys {
		raw, exists := payload[key]
		if !exists {
			continue
		}
		if slice, isSlice := raw.([]any); isSlice {
			listKey = key
			rows = slice
			break
		}
	}
	if listKey == "" {
		return "", false
	}

	headers := tableHeadersFor(listKey, rows)
	if len(headers) == 0 {
		return "", false
	}
	if len(rows) == 0 {
		return formatTable(headers, nil) + "(0 rows)\n", true
	}
	matrix := make([][]string, 0, len(rows))
	for _, row := range rows {
		if rowMap, isRow := row.(map[string]any); isRow {
			cells := make([]string, len(headers))
			for i, header := range headers {
				cells[i] = scalarString(rowMap[header])
			}
			matrix = append(matrix, cells)
			continue
		}
		cells := make([]string, len(headers))
		cells[0] = scalarString(row)
		matrix = append(matrix, cells)
	}

	var b strings.Builder
	for _, key := range orderedKeys(payload) {
		if key == listKey {
			continue
		}
		child := payload[key]
		if isComposite(child) {
			continue
		}
		b.WriteString(key + ": " + scalarString(child) + "\n")
	}
	b.WriteString(formatTable(headers, matrix))
	return b.String(), true
}

// tableHeadersFor 计算表格列：已知列在前（仅保留实际出现的字段），其余按字母序补齐。
func tableHeadersFor(listKey string, rows []any) []string {
	discovered := make(map[string]bool)
	for _, row := range rows {
		if rowMap, isRow := row.(map[string]any); isRow {
			for key := range rowMap {
				discovered[key] = true
			}
		}
	}
	known := tableKnownHeaders[listKey]
	if len(rows) == 0 {
		return append([]string{}, known...)
	}
	headers := make([]string, 0, len(discovered))
	seen := make(map[string]bool, len(discovered))
	for _, header := range known {
		if discovered[header] {
			headers = append(headers, header)
			seen[header] = true
		}
	}
	rest := make([]string, 0)
	for key := range discovered {
		if !seen[key] {
			rest = append(rest, key)
		}
	}
	sort.Strings(rest)
	headers = append(headers, rest...)
	return headers
}

// formatTable 渲染对齐 ASCII 表格。
func formatTable(headers []string, rows [][]string) string {
	widths := make([]int, len(headers))
	for i, header := range headers {
		widths[i] = utf8.RuneCountInString(header)
	}
	for _, row := range rows {
		for i := range headers {
			if i >= len(row) {
				continue
			}
			if width := utf8.RuneCountInString(row[i]); width > widths[i] {
				widths[i] = width
			}
		}
	}
	var b strings.Builder
	writeRow := func(cells []string) {
		for i := range headers {
			cell := ""
			if i < len(cells) {
				cell = cells[i]
			}
			b.WriteString(cell)
			if i < len(headers)-1 {
				padding := widths[i] - utf8.RuneCountInString(cell) + 2
				if padding < 2 {
					padding = 2
				}
				b.WriteString(strings.Repeat(" ", padding))
			}
		}
		b.WriteString("\n")
	}
	writeRow(headers)
	separator := make([]string, len(headers))
	for i := range headers {
		separator[i] = strings.Repeat("-", widths[i])
	}
	writeRow(separator)
	for _, row := range rows {
		writeRow(row)
	}
	return b.String()
}
