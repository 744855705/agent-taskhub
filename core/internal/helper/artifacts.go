package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

var (
	// ErrArtifactPathInvalid 表示路径越出留痕目录或含非法片段（..、绝对路径、符号链接逃逸）。
	ErrArtifactPathInvalid = errors.New("helper: invalid artifact path")
	// ErrArtifactNotFound 表示留痕文件或目录不存在。
	ErrArtifactNotFound = errors.New("helper: artifact not found")
)

// helperRunsRelDir 是留痕相对目录（POSIX 形式，统一存放在 TaskHub 服务端 home 下，绝不写入用户仓库 .tasks/）。
const helperRunsRelDir = "helper/runs"

// ArtifactBundle 是写入一次运行全部留痕所需的数据。
type ArtifactBundle struct {
	Request        model.HelperRunRequest
	Route          *model.HelperRoute
	Run            model.HelperRunRecord
	Callback       model.HelperCallbackPayload
	Response       model.HelperRunResponse
	ResultMarkdown string
}

// ArtifactWriter 负责将一次 Helper 运行的全量留痕落盘到服务端数据目录下的 helper/runs/<run_id>/。
type ArtifactWriter interface {
	WriteRunArtifacts(repoPath, runID string, bundle ArtifactBundle) (relDir, resultRelPath string, err error)
	ReadArtifact(repoPath, relDir, relPath string) ([]byte, error)
	CleanupOldRuns(repoPath string, maxAge time.Duration, maxKeep int)
}

// fileArtifactWriter 是 ArtifactWriter 的默认文件系统实现。
type fileArtifactWriter struct {
	rootDir string
}

// NewArtifactWriter 构造默认留痕写入器。
func NewArtifactWriter() ArtifactWriter { return fileArtifactWriter{} }

// NewArtifactWriterAt 构造固定落盘到服务端指定目录（如 ~/.taskhub）的留痕写入器，彻底不访问用户仓库路径。
func NewArtifactWriterAt(rootDir string) ArtifactWriter {
	return fileArtifactWriter{rootDir: strings.TrimSpace(rootDir)}
}

func (w fileArtifactWriter) resolveRoot(repoPath string) (string, error) {
	if w.rootDir != "" {
		if err := os.MkdirAll(w.rootDir, 0o755); err != nil {
			return "", fmt.Errorf("helper: create artifact root: %w", err)
		}
		return w.rootDir, nil
	}
	repoPath = strings.TrimSpace(repoPath)
	if repoPath == "" {
		return "", fmt.Errorf("%w: artifact root is empty", ErrArtifactPathInvalid)
	}
	return repoPath, nil
}

// artifactRelDir 返回一次运行的相对留痕目录。
func artifactRelDir(runID string) string {
	return filepath.ToSlash(filepath.Join("helper", "runs", runID))
}

// safePathComponent 只允许字母数字与 ._-，并拒绝 . / ..，防止拼接路径逃逸。
func safePathComponent(value string) bool {
	value = strings.TrimSpace(value)
	if value == "" || value == "." || value == ".." {
		return false
	}
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			continue
		}
		return false
	}
	return true
}

// WriteRunArtifacts 在受控目录内写入 request/run/result/accessed_files/commands/transcript/raw 全量留痕。
func (w fileArtifactWriter) WriteRunArtifacts(repoPath, runID string, bundle ArtifactBundle) (string, string, error) {
	root, err := w.resolveRoot(repoPath)
	if err != nil {
		return "", "", err
	}
	if !safePathComponent(runID) {
		return "", "", fmt.Errorf("%w: run_id %q is not path-safe", ErrArtifactPathInvalid, runID)
	}
	baseDir := filepath.Join(root, "helper", "runs")
	runDir := filepath.Join(baseDir, runID)
	if err := ensureNoSymlinkComponents(root, runDir); err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Join(runDir, "raw"), 0o755); err != nil {
		return "", "", fmt.Errorf("helper: create artifact dir: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(runDir, "scratch"), 0o755); err != nil {
		return "", "", fmt.Errorf("helper: create scratch dir: %w", err)
	}
	if err := verifyRunDirWithinRepo(root, runDir); err != nil {
		return "", "", err
	}
	for _, sub := range []string{"raw", "scratch"} {
		if err := verifyArtifactSubdir(runDir, sub); err != nil {
			return "", "", err
		}
	}
	route := bundle.Route
	if route == nil {
		route = &model.HelperRoute{}
	}
	requestDoc := map[string]any{
		"request": bundle.Request,
		"route":   route,
	}
	if err := writeJSONArtifact(filepath.Join(runDir, "request.json"), requestDoc); err != nil {
		return "", "", err
	}
	if err := writeJSONArtifact(filepath.Join(runDir, "run.json"), bundle.Run); err != nil {
		return "", "", err
	}
	resultBody := bundle.ResultMarkdown
	if strings.TrimSpace(resultBody) == "" {
		resultBody = formatFailureResult(&bundle.Response)
	}
	if err := writeFileArtifact(filepath.Join(runDir, "result.md"), []byte(resultBody)); err != nil {
		return "", "", err
	}
	if strings.TrimSpace(bundle.Callback.Thinking) != "" {
		if err := writeFileArtifact(filepath.Join(runDir, "thinking.md"), []byte(bundle.Callback.Thinking)); err != nil {
			return "", "", err
		}
	}
	accessed := bundle.Callback.AccessedFiles
	if accessed == nil {
		accessed = []model.HelperAccessedFile{}
	}
	if err := writeJSONArtifact(filepath.Join(runDir, "accessed_files.json"), accessed); err != nil {
		return "", "", err
	}
	commands := bundle.Callback.Commands
	if commands == nil {
		commands = []model.HelperCommandRecord{}
	}
	if err := writeJSONArtifact(filepath.Join(runDir, "commands.json"), commands); err != nil {
		return "", "", err
	}
	transcript := bundle.Callback.Transcript
	var transcriptBuf strings.Builder
	for _, event := range transcript {
		raw, err := json.Marshal(event)
		if err != nil {
			return "", "", fmt.Errorf("helper: encode transcript event: %w", err)
		}
		transcriptBuf.Write(raw)
		transcriptBuf.WriteString("\n")
	}
	if err := writeFileArtifact(filepath.Join(runDir, "transcript.jsonl"), []byte(transcriptBuf.String())); err != nil {
		return "", "", err
	}
	for _, raw := range bundle.Callback.RawArtifacts {
		if !safePathComponent(raw.ID) {
			return "", "", fmt.Errorf("%w: raw artifact id %q is not path-safe", ErrArtifactPathInvalid, raw.ID)
		}
		rawPath := filepath.Join(runDir, "raw", raw.ID+".txt")
		if err := writeFileArtifact(rawPath, []byte(raw.Content)); err != nil {
			return "", "", err
		}
	}
	relDir := artifactRelDir(runID)
	return relDir, relDir + "/result.md", nil
}

// ReadArtifact 读取留痕文件，严格限制在给定运行目录内并拒绝路径穿越与符号链接逃逸。
func (w fileArtifactWriter) ReadArtifact(repoPath, relDir, relPath string) ([]byte, error) {
	root, err := w.resolveRoot(repoPath)
	if err != nil {
		return nil, err
	}
	runID, err := parseRunIDFromRelDir(relDir)
	if err != nil {
		return nil, err
	}
	relPath = strings.TrimSpace(relPath)
	if relPath == "" {
		return nil, fmt.Errorf("%w: artifact path is required", ErrArtifactPathInvalid)
	}
	if strings.ContainsRune(relPath, 0) || strings.Contains(relPath, "\\") {
		return nil, fmt.Errorf("%w: artifact path contains illegal characters", ErrArtifactPathInvalid)
	}
	normalized := filepath.ToSlash(relPath)
	if strings.HasPrefix(normalized, "/") || filepath.IsAbs(relPath) {
		return nil, fmt.Errorf("%w: absolute artifact path is not allowed", ErrArtifactPathInvalid)
	}
	cleaned := filepath.ToSlash(filepath.Clean(relPath))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return nil, fmt.Errorf("%w: artifact path escapes run dir", ErrArtifactPathInvalid)
	}
	for _, part := range strings.Split(cleaned, "/") {
		if part == ".." {
			return nil, fmt.Errorf("%w: artifact path contains ..", ErrArtifactPathInvalid)
		}
	}
	baseDir := filepath.Join(root, "helper", "runs")
	runDir := filepath.Join(baseDir, runID)
	resolvedRun, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: run dir %s", ErrArtifactNotFound, runID)
		}
		return nil, fmt.Errorf("helper: resolve run dir: %w", err)
	}
	resolvedBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil || filepath.Dir(resolvedRun) != resolvedBase {
		return nil, fmt.Errorf("%w: run dir is outside artifact root", ErrArtifactPathInvalid)
	}
	target := filepath.Join(runDir, filepath.FromSlash(cleaned))
	resolvedTarget, err := filepath.EvalSymlinks(target)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, cleaned)
		}
		return nil, fmt.Errorf("%w: resolve artifact %s", ErrArtifactPathInvalid, cleaned)
	}
	rel, err := filepath.Rel(resolvedRun, resolvedTarget)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return nil, fmt.Errorf("%w: artifact escapes run dir", ErrArtifactPathInvalid)
	}
	info, err := os.Stat(resolvedTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, cleaned)
		}
		return nil, fmt.Errorf("helper: stat artifact %s: %w", cleaned, err)
	}
	if info.IsDir() {
		return nil, fmt.Errorf("%w: %s is a directory", ErrArtifactNotFound, cleaned)
	}
	content, err := os.ReadFile(resolvedTarget)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrArtifactNotFound, cleaned)
		}
		return nil, fmt.Errorf("helper: read artifact %s: %w", cleaned, err)
	}
	return content, nil
}

// CleanupOldRuns 清理超过 maxAge 或超出 maxKeep 的旧运行留痕目录（仅限 helper/runs 下）。
func (w fileArtifactWriter) CleanupOldRuns(repoPath string, maxAge time.Duration, maxKeep int) {
	root, err := w.resolveRoot(repoPath)
	if err != nil {
		return
	}
	baseDir := filepath.Join(root, "helper", "runs")
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		return
	}
	type runEntry struct {
		name    string
		modTime time.Time
	}
	runs := make([]runEntry, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() || !safePathComponent(entry.Name()) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		runs = append(runs, runEntry{name: entry.Name(), modTime: info.ModTime()})
	}
	sort.SliceStable(runs, func(i, j int) bool {
		if runs[i].modTime.Equal(runs[j].modTime) {
			return runs[i].name > runs[j].name
		}
		return runs[i].modTime.After(runs[j].modTime)
	})
	now := time.Now()
	for i, run := range runs {
		overKeep := maxKeep > 0 && i >= maxKeep
		overAge := maxAge > 0 && now.Sub(run.modTime) > maxAge
		if !overKeep && !overAge {
			continue
		}
		_ = os.RemoveAll(filepath.Join(baseDir, run.name))
	}
}

// parseRunIDFromRelDir 校验 relDir 必须是 .tasks/_helper/runs/<run_id> 形态。
func parseRunIDFromRelDir(relDir string) (string, error) {
	clean := filepath.ToSlash(filepath.Clean(strings.TrimSpace(relDir)))
	prefix := helperRunsRelDir + "/"
	if !strings.HasPrefix(clean, prefix) {
		return "", fmt.Errorf("%w: relDir %q is outside artifact root", ErrArtifactPathInvalid, relDir)
	}
	runID := strings.TrimPrefix(clean, prefix)
	if strings.Contains(runID, "/") || !safePathComponent(runID) {
		return "", fmt.Errorf("%w: invalid run id in relDir %q", ErrArtifactPathInvalid, relDir)
	}
	return runID, nil
}

// ensureNoSymlinkComponents 检查 repoPath 之后到 target 的每个已存在路径分量都不是符号链接。
func ensureNoSymlinkComponents(repoPath, target string) error {
	rel, err := filepath.Rel(repoPath, target)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return fmt.Errorf("%w: target %q escapes repo %q", ErrArtifactPathInvalid, target, repoPath)
	}
	current := repoPath
	for _, part := range strings.Split(filepath.ToSlash(rel), "/") {
		if part == "" || part == "." {
			continue
		}
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return fmt.Errorf("helper: inspect artifact path %s: %w", current, err)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: symlink component %s", ErrArtifactPathInvalid, current)
		}
	}
	return nil
}

// verifyRunDirWithinRepo 确认解析符号链接后的运行目录仍在仓库留痕根内。
func verifyRunDirWithinRepo(repoPath, runDir string) error {
	resolvedRepo, err := filepath.EvalSymlinks(repoPath)
	if err != nil {
		return fmt.Errorf("%w: resolve repo: %v", ErrArtifactPathInvalid, err)
	}
	resolvedRun, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return fmt.Errorf("helper: resolve run dir: %w", err)
	}
	expected := filepath.Join(resolvedRepo, "helper", "runs")
	if filepath.Dir(resolvedRun) != expected {
		return fmt.Errorf("%w: run dir %q is outside %q", ErrArtifactPathInvalid, resolvedRun, expected)
	}
	return nil
}

// verifyArtifactSubdir 拒绝预置为符号链接或逃出运行目录的子目录（raw/scratch）。
func verifyArtifactSubdir(runDir, sub string) error {
	subDir := filepath.Join(runDir, sub)
	info, err := os.Lstat(subDir)
	if err != nil {
		return fmt.Errorf("helper: inspect artifact subdir %s: %w", subDir, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%w: artifact subdir %s is a symlink", ErrArtifactPathInvalid, subDir)
	}
	resolvedRun, err := filepath.EvalSymlinks(runDir)
	if err != nil {
		return fmt.Errorf("helper: resolve run dir: %w", err)
	}
	resolvedSub, err := filepath.EvalSymlinks(subDir)
	if err != nil {
		return fmt.Errorf("helper: resolve artifact subdir: %w", err)
	}
	if filepath.Dir(resolvedSub) != resolvedRun {
		return fmt.Errorf("%w: artifact subdir %s escapes run dir", ErrArtifactPathInvalid, subDir)
	}
	return nil
}

// writeJSONArtifact 以缩进 JSON 写入留痕文件。
func writeJSONArtifact(path string, value any) error {
	raw, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("helper: encode artifact %s: %w", filepath.Base(path), err)
	}
	return writeFileArtifact(path, append(raw, '\n'))
}

// writeFileArtifact 写入单个留痕文件，先拒绝符号链接与目录目标。
func writeFileArtifact(path string, content []byte) error {
	info, err := os.Lstat(path)
	if err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%w: artifact target %s is a symlink", ErrArtifactPathInvalid, path)
		}
		if info.IsDir() {
			return fmt.Errorf("%w: artifact target %s is a directory", ErrArtifactPathInvalid, path)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("helper: inspect artifact target %s: %w", path, err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return fmt.Errorf("helper: write artifact %s: %w", path, err)
	}
	return nil
}

// formatFailureResult 在无答案时生成包含状态与错误码的 result.md 正文。
func formatFailureResult(resp *model.HelperRunResponse) string {
	if resp == nil {
		return "# Helper Result\n"
	}
	return fmt.Sprintf("# Helper Result\n\n- run_id: %s\n- status: %s\n- error_code: %s\n- error_message: %s\n",
		resp.RunID, resp.Status, resp.ErrorCode, resp.ErrorMessage)
}
