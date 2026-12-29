package dag

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// 失败指纹的噪声剥离规则：时间戳、行号数字等每次可能变化的内容不参与指纹计算，
// 保证同一根因在重新运行后仍能命中同一指纹。
var (
	failureISOTimePattern    = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}[tT ]\d{2}:\d{2}(?::\d{2})?(?:\.\d+)?(?:Z|[+-]\d{2}:?\d{2})?\b`)
	failureClockPattern      = regexp.MustCompile(`\b\d{1,2}:\d{2}(?::\d{2})?\b`)
	failureLineWordPattern   = regexp.MustCompile(`\bline\s+\d+\b`)
	failureLineNumberPattern = regexp.MustCompile(`:\d+\b`)
	failureWhitespacePattern = regexp.MustCompile(`\s+`)
)

// ComputeFailureFingerprint 把失败类型与原因规范化为 16 位十六进制 SHA-256 指纹。
//
// 规范化规则：忽略大小写、折叠多余空白、剥离常见时间戳与行号数字噪声；
// 原因规范化后为空则返回空串（调用方据此保持原有按次数熔断语义）。
func ComputeFailureFingerprint(kind, reason string) string {
	normalizedReason := normalizeFailureText(reason)
	if normalizedReason == "" {
		return ""
	}
	combined := normalizedReason
	if normalizedKind := normalizeFailureText(kind); normalizedKind != "" {
		combined = normalizedKind + "|" + normalizedReason
	}
	sum := sha256.Sum256([]byte(combined))
	return hex.EncodeToString(sum[:])[:16]
}

// normalizeFailureText 执行指纹前的统一规范化。
func normalizeFailureText(raw string) string {
	text := strings.ToLower(strings.TrimSpace(raw))
	text = failureISOTimePattern.ReplaceAllString(text, " ")
	text = failureClockPattern.ReplaceAllString(text, " ")
	text = failureLineWordPattern.ReplaceAllString(text, " ")
	text = failureLineNumberPattern.ReplaceAllString(text, " ")
	text = failureWhitespacePattern.ReplaceAllString(text, " ")
	return strings.TrimSpace(text)
}

// recordFailureFingerprint 更新任务的失败指纹连续命中状态。
//
// 返回 true 表示同一非空指纹已连续命中至少 2 次，调用方应立即转 escalated。
// 指纹为空（原因为空或仅含噪声）时仅重置计数为 1，不触发提前熔断。
func recordFailureFingerprint(t *model.Task, kind, reason string) bool {
	fingerprint := ComputeFailureFingerprint(kind, reason)
	if fingerprint != "" && fingerprint == t.LastFailureFingerprint {
		t.SameFailureStreak++
	} else {
		t.LastFailureFingerprint = fingerprint
		t.SameFailureStreak = 1
	}
	return t.SameFailureStreak >= 2
}

// clearFailureFingerprint 在任务正向推进后清除失败指纹状态，重新开始连续计数。
func clearFailureFingerprint(t *model.Task) {
	t.LastFailureFingerprint = ""
	t.SameFailureStreak = 0
}
