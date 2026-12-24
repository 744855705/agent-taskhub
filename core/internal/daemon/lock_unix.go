//go:build !windows

package daemon

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// lockPollInterval 是抢锁重试间隔：足够密以免拖慢自拉起，又不至于空转烧 CPU。
const lockPollInterval = 50 * time.Millisecond

// fileLock 是 Unix 上基于 flock 的排他锁句柄。
type fileLock struct {
	file *os.File
}

// acquireLock 在 timeout 内以 LOCK_EX|LOCK_NB 抢占 flock，防 Web/Desktop 双端并发双起。
func acquireLock(path string, timeout time.Duration) (*fileLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, fileMode)
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %q: %w", path, err)
	}
	deadline := time.Now().Add(timeout)
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &fileLock{file: file}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EINTR) {
			_ = file.Close()
			return nil, fmt.Errorf("daemon: lock %q: %w", path, err)
		}
		if time.Now().After(deadline) {
			_ = file.Close()
			return nil, fmt.Errorf("daemon: lock %q busy after %s", path, timeout)
		}
		time.Sleep(lockPollInterval)
	}
}

// Release 释放 flock 并关闭句柄；可重复调用。
func (l *fileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	unlockErr := syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	closeErr := l.file.Close()
	l.file = nil
	if unlockErr != nil {
		return fmt.Errorf("daemon: unlock: %w", unlockErr)
	}
	return closeErr
}
