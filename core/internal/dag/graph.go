package dag

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// nextGroupID 按现有最大 G<NNN> 推算下一个组号；仓库内尚无任务组时返回 G001。
//
// 编号只认严格三位以上的 G 前缀：G001 → 1；解析失败的历史脏值直接跳过，
// 避免一条异常记录把整个编号序列带偏。
func nextGroupID(existing []string) string {
	max := 0
	for _, id := range existing {
		n, ok := parseGroupSeq(id)
		if !ok {
			continue
		}
		if n > max {
			max = n
		}
	}
	return formatGroupID(max + 1)
}

// parseGroupSeq 解析 G<NNN> 形式的组号，返回其整数部分。
func parseGroupSeq(id string) (int, bool) {
	trimmed := strings.TrimSpace(id)
	if len(trimmed) < 2 || trimmed[0] != 'G' {
		return 0, false
	}
	digits := trimmed[1:]
	for _, r := range digits {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.Atoi(digits)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// formatGroupID 把组序号左补零成三位：1 → G001，1000 → G1000。
func formatGroupID(n int) string {
	digits := strconv.Itoa(n)
	for len(digits) < 3 {
		digits = "0" + digits
	}
	return "G" + digits
}

// validateDAG 校验依赖引用合法性并用 Kahn 算法检测任意长度的环。
//
// 返回的 order 是拓扑序（仅用于确定性写入与调试），错误一律是哨兵错误，便于上层 errors.Is 判定。
func validateDAG(tasks []CreateTaskInput) ([]string, error) {
	if len(tasks) == 0 {
		return nil, fmt.Errorf("%w: group must contain at least one task", model.ErrInvalidTransition)
	}
	ids := make(map[string]struct{}, len(tasks))
	for _, t := range tasks {
		if strings.TrimSpace(t.TaskID) == "" {
			return nil, fmt.Errorf("%w: task id must not be empty", model.ErrInvalidTransition)
		}
		if _, dup := ids[t.TaskID]; dup {
			return nil, fmt.Errorf("%w: task %s", model.ErrDuplicateID, t.TaskID)
		}
		ids[t.TaskID] = struct{}{}
	}

	// 邻接表与入度表：edge from → to 表示 to 依赖 from。
	indegree := make(map[string]int, len(tasks))
	succ := make(map[string][]string, len(tasks))
	for _, t := range tasks {
		indegree[t.TaskID] += 0
		seen := make(map[string]struct{}, len(t.DependsOn))
		for _, dep := range t.DependsOn {
			dep = strings.TrimSpace(dep)
			if dep == "" {
				return nil, fmt.Errorf("%w: task %s has empty dependency", model.ErrUnknownDependency, t.TaskID)
			}
			if _, ok := ids[dep]; !ok {
				return nil, fmt.Errorf("%w: task %s depends on unknown %s", model.ErrUnknownDependency, t.TaskID, dep)
			}
			if _, dup := seen[dep]; dup {
				// 重复声明同一前置不应抬高入度，否则会产生假环。
				continue
			}
			seen[dep] = struct{}{}
			indegree[t.TaskID]++
			succ[dep] = append(succ[dep], t.TaskID)
		}
	}

	// Kahn：按输入顺序初始化队列，保证正常 DAG 的拓扑序稳定可复现。
	queue := make([]string, 0, len(tasks))
	for _, t := range tasks {
		if indegree[t.TaskID] == 0 {
			queue = append(queue, t.TaskID)
		}
	}
	order := make([]string, 0, len(tasks))
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		order = append(order, cur)
		for _, next := range succ[cur] {
			indegree[next]--
			if indegree[next] == 0 {
				queue = append(queue, next)
			}
		}
	}
	if len(order) != len(tasks) {
		// 未被拓扑序覆盖的节点必然落在某个环上（自环、2 元环、N 元环同判）。
		return nil, fmt.Errorf("%w: %d of %d tasks are in a cycle", model.ErrCycleDetected, len(tasks)-len(order), len(tasks))
	}
	return order, nil
}
