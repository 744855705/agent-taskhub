package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func writeLogFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write log: %v", err)
	}
}

func readLogFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(raw)
}

func TestRotateLogIfNeededBasicAndMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	if err := RotateLogIfNeeded(path, 10, 3); err != nil {
		t.Fatalf("missing log must be a no-op: %v", err)
	}
	writeLogFile(t, path, "small")
	if err := RotateLogIfNeeded(path, 10, 3); err != nil {
		t.Fatalf("below threshold: %v", err)
	}
	if got := readLogFile(t, path); got != "small" {
		t.Fatalf("below threshold must not rotate, got %q", got)
	}
	writeLogFile(t, path, "0123456789")
	if err := RotateLogIfNeeded(path, 10, 3); err != nil {
		t.Fatalf("at threshold: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rotated log should be renamed away, stat err=%v", err)
	}
	if got := readLogFile(t, path+".1"); got != "0123456789" {
		t.Fatalf("unexpected .1 content: %q", got)
	}
}

func TestRotateLogIfNeededShiftsAndEvicts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	writeLogFile(t, path+".2", "oldest")
	writeLogFile(t, path+".1", "middle")
	writeLogFile(t, path, "current")
	if err := RotateLogIfNeeded(path, 1, 2); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	if got := readLogFile(t, path+".1"); got != "current" {
		t.Fatalf(".1 should be current, got %q", got)
	}
	if got := readLogFile(t, path+".2"); got != "middle" {
		t.Fatalf(".2 should be previous .1, got %q", got)
	}
	if _, err := os.Stat(path + ".3"); !os.IsNotExist(err) {
		t.Fatalf("backups beyond maxBackups must not exist: %v", err)
	}
}

func TestRotateLogIfNeededDeletesWhenNoBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	writeLogFile(t, path, "0123456789")
	if err := RotateLogIfNeeded(path, 1, 0); err != nil {
		t.Fatalf("rotate with zero backups: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("log should be removed when maxBackups=0, stat err=%v", err)
	}
}

func TestTailLogLines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	lines, err := TailLogLines(path, 10)
	if err != nil {
		t.Fatalf("missing log must not error: %v", err)
	}
	if len(lines) != 0 {
		t.Fatalf("missing log should return empty slice, got %v", lines)
	}
	writeLogFile(t, path, "one\ntwo\nthree\nfour\n")
	lines, err = TailLogLines(path, 2)
	if err != nil {
		t.Fatalf("tail: %v", err)
	}
	if len(lines) != 2 || lines[0] != "three" || lines[1] != "four" {
		t.Fatalf("unexpected tail: %v", lines)
	}
	all, err := TailLogLines(path, 0)
	if err != nil {
		t.Fatalf("tail default: %v", err)
	}
	if len(all) != 4 || strings.Join(all, ",") != "one,two,three,four" {
		t.Fatalf("unexpected default tail: %v", all)
	}
}

func TestRotatingWriterSequentialRotation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	w, err := NewRotatingWriter(path, 10, 2)
	if err != nil {
		t.Fatalf("new writer: %v", err)
	}
	if _, err := w.Write([]byte("12345")); err != nil {
		t.Fatalf("write 1: %v", err)
	}
	if _, err := w.Write([]byte("67890")); err != nil {
		t.Fatalf("write 2: %v", err)
	}
	if got := readLogFile(t, path+".1"); got != "1234567890" {
		t.Fatalf(".1 content = %q", got)
	}
	if _, err := w.Write([]byte("abc")); err != nil {
		t.Fatalf("write 3: %v", err)
	}
	if got := readLogFile(t, path); got != "abc" {
		t.Fatalf("active content = %q", got)
	}
	if _, err := w.Write([]byte("defghij")); err != nil {
		t.Fatalf("write 4: %v", err)
	}
	if got := readLogFile(t, path+".1"); got != "abcdefghij" {
		t.Fatalf("rotated .1 content = %q", got)
	}
	if got := readLogFile(t, path+".2"); got != "1234567890" {
		t.Fatalf("rotated .2 content = %q", got)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second close: %v", err)
	}
	if _, err := w.Write([]byte("x")); err == nil {
		t.Fatal("write after close must fail")
	}
}

func TestRotatingWriterConcurrentWrites(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	w, err := NewRotatingWriter(path, 32, 5)
	if err != nil {
		t.Fatalf("new writer: %v", err)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				if _, err := w.Write([]byte("line-from-worker-" + string(rune('a'+id)) + "\n")); err != nil {
					errCh <- err
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) == 0 {
		t.Fatal("expected rotated log files")
	}
	hasBackup := false
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "daemon.log.") {
			hasBackup = true
		}
	}
	if !hasBackup {
		t.Fatalf("concurrent writes should have triggered rotation: %v", entries)
	}
}
