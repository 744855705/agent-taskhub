package gitwt

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

const (
	// postCreateOutputLimit caps the captured post_create_cmd output stored in
	// BootstrapReport.PostCreateOut.
	postCreateOutputLimit = 16 * 1024

	// defaultPostCreateTimeout is the fallback timeout for post_create_cmd.
	defaultPostCreateTimeout = 120 * time.Second

	// postCreateWaitDelay bounds how long Wait keeps waiting for inherited
	// stdout/stderr pipes after the command was killed on timeout or cancel.
	postCreateWaitDelay = 500 * time.Millisecond
)

// BootstrapReport describes what BootstrapWorktree applied to a worktree.
type BootstrapReport struct {
	CopiedFiles    []string `json:"copied_files"`
	SymlinkedPaths []string `json:"symlinked_paths"`
	SubmodulesInit bool     `json:"submodules_init"`
	PostCreateRan  bool     `json:"post_create_ran"`
	PostCreateOut  string   `json:"post_create_out,omitempty"`
	Warnings       []string `json:"warnings"`
}

// BootstrapWorktree applies the repository's worktree bootstrap hooks
// (copy_files, symlink_paths, init_submodules, post_create_cmd) to an existing
// worktree. It is idempotent: files and symlinks already present in the
// worktree are skipped instead of overwritten.
func (m *Manager) BootstrapWorktree(ctx context.Context, repoPath, worktreePath string) (*BootstrapReport, error) {
	if err := checkContext(ctx); err != nil {
		return nil, err
	}
	repoAbs, err := absolutePath(repoPath, "repository path")
	if err != nil {
		return nil, err
	}
	wtAbs, err := absolutePath(worktreePath, "worktree path")
	if err != nil {
		return nil, err
	}
	if err := requireDirectory(repoAbs, "repository path"); err != nil {
		return nil, err
	}
	if err := requireDirectory(wtAbs, "worktree path"); err != nil {
		return nil, err
	}
	return m.bootstrapWorktree(ctx, repoAbs, wtAbs)
}

func requireDirectory(dir, what string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("%w: %s %q is not accessible: %v", ErrInvalidRepository, what, dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %s %q is not a directory", ErrInvalidRepository, what, dir)
	}
	return nil
}

// bootstrapWorktree is the mutex-free implementation used both by the exported
// BootstrapWorktree and by CreateWorktree while it already holds the repository
// lock.
func (m *Manager) bootstrapWorktree(ctx context.Context, repoAbs, wtAbs string) (*BootstrapReport, error) {
	report := &BootstrapReport{
		CopiedFiles:    []string{},
		SymlinkedPaths: []string{},
		Warnings:       []string{},
	}
	cfg, err := loadRepoConfigPreferRepo(repoAbs, wtAbs)
	if err != nil {
		return nil, err
	}
	// Validate every configured path before touching the worktree so a bad
	// entry cannot leave a half-bootstrapped directory behind.
	copyPaths := make([]string, 0, len(cfg.Worktree.CopyFiles))
	for _, raw := range cfg.Worktree.CopyFiles {
		cleaned, err := safeRelativePath(repoAbs, raw, "copy_files")
		if err != nil {
			return nil, err
		}
		copyPaths = append(copyPaths, cleaned)
	}
	linkPaths := make([]string, 0, len(cfg.Worktree.SymlinkPaths))
	for _, raw := range cfg.Worktree.SymlinkPaths {
		cleaned, err := safeRelativePath(repoAbs, raw, "symlink_paths")
		if err != nil {
			return nil, err
		}
		// Validate against the worktree side as well: repo and worktree may live
		// under different bases.
		if _, err := safeRelativePath(wtAbs, raw, "symlink_paths"); err != nil {
			return nil, err
		}
		linkPaths = append(linkPaths, cleaned)
	}
	for _, cleaned := range copyPaths {
		if _, err := safeRelativePath(wtAbs, cleaned, "copy_files"); err != nil {
			return nil, err
		}
	}

	for _, rel := range copyPaths {
		if err := checkContext(ctx); err != nil {
			return report, err
		}
		copied, warning, err := copyBootstrapEntry(repoAbs, wtAbs, rel)
		if err != nil {
			return report, err
		}
		if warning != "" {
			report.Warnings = append(report.Warnings, warning)
		}
		if copied {
			report.CopiedFiles = append(report.CopiedFiles, filepath.ToSlash(rel))
		}
	}
	for _, rel := range linkPaths {
		if err := checkContext(ctx); err != nil {
			return report, err
		}
		linked, warning, err := symlinkBootstrapEntry(repoAbs, wtAbs, rel)
		if err != nil {
			return report, err
		}
		if warning != "" {
			report.Warnings = append(report.Warnings, warning)
		}
		if linked {
			report.SymlinkedPaths = append(report.SymlinkedPaths, filepath.ToSlash(rel))
		}
	}
	if cfg.Worktree.InitSubmodules {
		if err := checkContext(ctx); err != nil {
			return report, err
		}
		initialized, err := initBootstrapSubmodules(ctx, repoAbs, wtAbs)
		if err != nil {
			return report, err
		}
		report.SubmodulesInit = initialized
	}
	if strings.TrimSpace(cfg.Worktree.PostCreateCmd) != "" {
		if err := checkContext(ctx); err != nil {
			return report, err
		}
		ran, out, err := runPostCreateCommand(ctx, wtAbs, cfg.Worktree)
		report.PostCreateOut = out
		if err != nil {
			return report, err
		}
		report.PostCreateRan = ran
	}
	return report, nil
}

// copyBootstrapEntry copies one configured source path from the main repository
// into the worktree. It reports copied=false with a warning when the source is
// missing, and skips silently when the destination already exists.
func copyBootstrapEntry(repoAbs, wtAbs, rel string) (bool, string, error) {
	src := filepath.Join(repoAbs, filepath.FromSlash(rel))
	dst := filepath.Join(wtAbs, filepath.FromSlash(rel))
	srcInfo, err := os.Lstat(src)
	if err != nil {
		if os.IsNotExist(err) {
			return false, fmt.Sprintf("copy_files: source %q does not exist in repository", rel), nil
		}
		return false, "", fmt.Errorf("gitwt: inspect copy_files source %q: %w", src, err)
	}
	targetInfo := srcInfo
	if srcInfo.Mode()&os.ModeSymlink != 0 {
		resolved, statErr := os.Stat(src)
		if statErr != nil {
			return false, fmt.Sprintf("copy_files: source %q cannot be read: %v", rel, statErr), nil
		}
		targetInfo = resolved
	}
	if _, statErr := os.Lstat(dst); statErr == nil {
		return false, "", nil
	} else if !os.IsNotExist(statErr) {
		return false, "", fmt.Errorf("gitwt: inspect copy_files destination %q: %w", dst, statErr)
	}
	if targetInfo.IsDir() {
		if err := copyBootstrapDir(src, dst, map[string]bool{}); err != nil {
			return false, "", err
		}
		return true, "", nil
	}
	if !targetInfo.Mode().IsRegular() {
		return false, fmt.Sprintf("copy_files: source %q is neither a regular file nor a directory", rel), nil
	}
	if err := copyBootstrapFile(src, dst, targetInfo.Mode().Perm()); err != nil {
		return false, "", err
	}
	return true, "", nil
}

func copyBootstrapFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("gitwt: open copy_files source %q: %w", src, err)
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("gitwt: create directory for copy_files destination %q: %w", dst, err)
	}
	if mode.Perm() == 0 {
		mode = 0o644
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode.Perm())
	if err != nil {
		return fmt.Errorf("gitwt: create copy_files destination %q: %w", dst, err)
	}
	if _, copyErr := io.Copy(out, in); copyErr != nil {
		out.Close()
		return fmt.Errorf("gitwt: copy %q to %q: %w", src, dst, copyErr)
	}
	if closeErr := out.Close(); closeErr != nil {
		return fmt.Errorf("gitwt: close copy_files destination %q: %w", dst, closeErr)
	}
	return nil
}

func copyBootstrapDir(src, dst string, visited map[string]bool) error {
	info, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("gitwt: inspect copy_files directory %q: %w", src, err)
	}
	real, realErr := filepath.EvalSymlinks(src)
	if realErr != nil {
		real = filepath.Clean(src)
	}
	if visited[real] {
		return nil
	}
	visited[real] = true
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0o755
	}
	if err := os.MkdirAll(dst, mode|0o700); err != nil {
		return fmt.Errorf("gitwt: create copy_files directory %q: %w", dst, err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return fmt.Errorf("gitwt: read copy_files directory %q: %w", src, err)
	}
	for _, entry := range entries {
		childSrc := filepath.Join(src, entry.Name())
		childDst := filepath.Join(dst, entry.Name())
		childInfo, statErr := os.Stat(childSrc)
		if statErr != nil {
			return fmt.Errorf("gitwt: inspect copy_files entry %q: %w", childSrc, statErr)
		}
		switch {
		case childInfo.IsDir():
			if err := copyBootstrapDir(childSrc, childDst, visited); err != nil {
				return err
			}
		case childInfo.Mode().IsRegular():
			if err := copyBootstrapFile(childSrc, childDst, childInfo.Mode().Perm()); err != nil {
				return err
			}
		}
	}
	return nil
}

// symlinkBootstrapEntry links the worktree path to the absolute source path in
// the main repository. Symlink failures (for example missing privileges on
// Windows) are reported as warnings so they never abort worktree creation.
func symlinkBootstrapEntry(repoAbs, wtAbs, rel string) (bool, string, error) {
	src := filepath.Join(repoAbs, filepath.FromSlash(rel))
	dst := filepath.Join(wtAbs, filepath.FromSlash(rel))
	if _, err := os.Lstat(src); err != nil {
		if os.IsNotExist(err) {
			return false, fmt.Sprintf("symlink_paths: source %q does not exist in repository", rel), nil
		}
		return false, "", fmt.Errorf("gitwt: inspect symlink_paths source %q: %w", src, err)
	}
	if _, err := os.Lstat(dst); err == nil {
		return false, "", nil
	} else if !os.IsNotExist(err) {
		return false, "", fmt.Errorf("gitwt: inspect symlink_paths destination %q: %w", dst, err)
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return false, "", fmt.Errorf("gitwt: create directory for symlink_paths destination %q: %w", dst, err)
	}
	if err := os.Symlink(src, dst); err != nil {
		return false, fmt.Sprintf("symlink_paths: cannot create symlink %q: %v", rel, err), nil
	}
	return true, "", nil
}

func initBootstrapSubmodules(ctx context.Context, repoAbs, wtAbs string) (bool, error) {
	if !hasGitmodules(wtAbs) && !hasGitmodules(repoAbs) {
		return false, nil
	}
	res := execGit(ctx, wtAbs, "submodule", "update", "--init", "--recursive")
	if !res.ok() {
		return false, res.failure("submodule update --init --recursive", wtAbs)
	}
	return true, nil
}

func hasGitmodules(dir string) bool {
	info, err := os.Stat(filepath.Join(dir, ".gitmodules"))
	return err == nil && !info.IsDir()
}

// runPostCreateCommand executes post_create_cmd inside the worktree with a
// bounded timeout and returns the captured output truncated to 16KB.
func runPostCreateCommand(ctx context.Context, wtAbs string, cfg WorktreeConfig) (bool, string, error) {
	command := strings.TrimSpace(cfg.PostCreateCmd)
	if command == "" {
		return false, "", nil
	}
	timeoutSec := cfg.PostCreateTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultPostCreateTimeoutSec
	}
	timeout := time.Duration(timeoutSec) * time.Second
	parent := ctx
	if parent == nil {
		parent = context.Background()
	}
	runCtx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(runCtx, "cmd", "/C", command)
	} else {
		cmd = exec.CommandContext(runCtx, "sh", "-c", command)
	}
	procutil.HideWindow(cmd)
	cmd.Dir = wtAbs
	cmd.WaitDelay = postCreateWaitDelay
	var output strings.Builder
	cmd.Stdout = &output
	cmd.Stderr = &output
	runErr := cmd.Run()
	out := truncateCommandOutput(output.String(), postCreateOutputLimit)
	if runCtx.Err() == context.DeadlineExceeded {
		return false, out, fmt.Errorf("gitwt: post_create_cmd timed out after %s in %q", timeout, wtAbs)
	}
	if runErr != nil {
		if parent.Err() != nil {
			return false, out, fmt.Errorf("gitwt: post_create_cmd cancelled in %q: %w", wtAbs, parent.Err())
		}
		return false, out, fmt.Errorf("gitwt: post_create_cmd failed in %q: %v: %s", wtAbs, runErr, strings.TrimSpace(out))
	}
	return true, out, nil
}

// truncateCommandOutput keeps at most max bytes, avoiding a split UTF-8 rune.
func truncateCommandOutput(text string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(text) <= max {
		return text
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return text[:cut]
}
