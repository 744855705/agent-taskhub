//go:build windows

package daemon

import (
	"fmt"
	"os"
	"syscall"
	"time"
	"unsafe"
)

const (
	lockfileFailImmediately = 0x00000001
	lockfileExclusiveLock   = 0x00000002
	errorLockViolation      = 33
	lockPollInterval        = 50 * time.Millisecond
)

var (
	kernel32DLL      = syscall.NewLazyDLL("kernel32.dll")
	procLockFileEx   = kernel32DLL.NewProc("LockFileEx")
	procUnlockFileEx = kernel32DLL.NewProc("UnlockFileEx")
)

// fileLock 是 Windows 上基于 LockFileEx 的排他锁句柄。
type fileLock struct {
	file     *os.File
	overlapp syscall.Overlapped
}

// acquireLock 在 timeout 内反复尝试 LockFileEx，语义对齐 Unix 的 LOCK_EX|LOCK_NB。
func acquireLock(path string, timeout time.Duration) (*fileLock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, fileMode)
	if err != nil {
		return nil, fmt.Errorf("daemon: open lock %q: %w", path, err)
	}
	lock := &fileLock{file: file}
	deadline := time.Now().Add(timeout)
	for {
		if err := lock.tryLock(); err == nil {
			return lock, nil
		} else if !isLockViolation(err) {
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

// tryLock 对 1 字节区间加独占锁，失败立即返回（非阻塞）。
func (l *fileLock) tryLock() error {
	r, _, callErr := procLockFileEx.Call(
		uintptr(l.file.Fd()),
		uintptr(lockfileExclusiveLock|lockfileFailImmediately),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&l.overlapp)),
	)
	if r == 0 {
		return callErr
	}
	return nil
}

// Release 解锁并关闭句柄；可重复调用。
func (l *fileLock) Release() error {
	if l == nil || l.file == nil {
		return nil
	}
	_, _, _ = procUnlockFileEx.Call(
		uintptr(l.file.Fd()),
		0,
		1,
		0,
		uintptr(unsafe.Pointer(&l.overlapp)),
	)
	err := l.file.Close()
	l.file = nil
	return err
}

// isLockViolation 识别「锁已被他人持有」这一可重试错误。
func isLockViolation(err error) bool {
	if err == nil {
		return false
	}
	if errno, ok := err.(syscall.Errno); ok {
		return errno == errorLockViolation
	}
	return false
}
