package daemon

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// RotateLogIfNeeded 在日志文件存在且体积达到 maxBytes 时执行一次轮转：
// 旧文件按 .1 → .2 → ... → .N 顺延重命名，超出 maxBackups 的最旧文件被删除。
func RotateLogIfNeeded(logPath string, maxBytes int64, maxBackups int) error {
	if strings.TrimSpace(logPath) == "" {
		return errors.New("daemon: empty log path")
	}
	if maxBytes <= 0 {
		return nil
	}
	info, err := os.Stat(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("daemon: stat log %q: %w", logPath, err)
	}
	if info.IsDir() {
		return fmt.Errorf("daemon: log path %q is a directory", logPath)
	}
	if info.Size() < maxBytes {
		return nil
	}
	return rotateLogFiles(logPath, maxBackups)
}

// rotateLogFiles 无条件把当前日志顺延成 .1，并保留最近 maxBackups 份历史文件。
func rotateLogFiles(logPath string, maxBackups int) error {
	if maxBackups <= 0 {
		if err := os.Remove(logPath); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("daemon: remove log %q: %w", logPath, err)
		}
		return nil
	}
	oldest := logPath + "." + strconv.Itoa(maxBackups)
	if err := os.Remove(oldest); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("daemon: remove old log %q: %w", oldest, err)
	}
	for i := maxBackups - 1; i >= 1; i-- {
		src := logPath + "." + strconv.Itoa(i)
		dst := logPath + "." + strconv.Itoa(i+1)
		if err := os.Rename(src, dst); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("daemon: rotate log %q -> %q: %w", src, dst, err)
		}
	}
	if err := os.Rename(logPath, logPath+".1"); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("daemon: rotate log %q: %w", logPath, err)
	}
	return nil
}

// TailLogLines 读取日志文件末尾 lines 行；lines <= 0 时默认 200，
// 文件不存在返回空切片且不报错。
func TailLogLines(logPath string, lines int) ([]string, error) {
	if lines <= 0 {
		lines = 200
	}
	raw, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return []string{}, nil
		}
		return nil, fmt.Errorf("daemon: read log %q: %w", logPath, err)
	}
	text := strings.TrimRight(string(raw), "\r\n")
	if strings.TrimSpace(text) == "" {
		return []string{}, nil
	}
	all := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	if len(all) > lines {
		all = all[len(all)-lines:]
	}
	return all, nil
}

// RotatingWriter 是并发安全的按体积轮转日志写入器，实现 io.Writer 与 Close。
type RotatingWriter struct {
	mu         sync.Mutex
	path       string
	maxBytes   int64
	maxBackups int
	file       *os.File
	written    int64
	closed     bool
}

// NewRotatingWriter 打开（必要时先轮转）日志文件并返回可并发写入的写入器。
func NewRotatingWriter(logPath string, maxBytes int64, maxBackups int) (*RotatingWriter, error) {
	if strings.TrimSpace(logPath) == "" {
		return nil, errors.New("daemon: empty log path")
	}
	if dir := filepath.Dir(logPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("daemon: create log dir %q: %w", dir, err)
		}
	}
	w := &RotatingWriter{path: logPath, maxBytes: maxBytes, maxBackups: maxBackups}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	return w, nil
}

// openLocked 在持有锁的前提下先按阈值轮转，再以追加方式打开文件。
func (w *RotatingWriter) openLocked() error {
	if w.maxBytes > 0 {
		if err := RotateLogIfNeeded(w.path, w.maxBytes, w.maxBackups); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, fileMode)
	if err != nil {
		return fmt.Errorf("daemon: open log %q: %w", w.path, err)
	}
	w.written = 0
	if info, statErr := f.Stat(); statErr == nil {
		w.written = info.Size()
	}
	w.file = f
	return nil
}

// Write 追加写入；写入会导致超过 maxBytes 时先轮转当前文件。
func (w *RotatingWriter) Write(p []byte) (int, error) {
	if w == nil {
		return 0, errors.New("daemon: nil rotating writer")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, os.ErrClosed
	}
	if w.file == nil {
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	if w.maxBytes > 0 && w.written > 0 && w.written+int64(len(p)) > w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
		if err := w.openLocked(); err != nil {
			return 0, err
		}
	}
	n, err := w.file.Write(p)
	w.written += int64(n)
	if err != nil {
		return n, err
	}
	if w.maxBytes > 0 && w.written >= w.maxBytes {
		if rotErr := w.rotateLocked(); rotErr != nil {
			return n, rotErr
		}
	}
	return n, nil
}

// rotateLocked 关闭当前句柄并顺延轮转，下一次写入会重新打开新文件。
func (w *RotatingWriter) rotateLocked() error {
	if w.file != nil {
		if err := w.file.Close(); err != nil {
			w.file = nil
			return fmt.Errorf("daemon: close log before rotate: %w", err)
		}
		w.file = nil
	}
	w.written = 0
	return rotateLogFiles(w.path, w.maxBackups)
}

// Close 关闭底层文件句柄，可重复调用。
func (w *RotatingWriter) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	if err != nil {
		return fmt.Errorf("daemon: close log: %w", err)
	}
	return nil
}
