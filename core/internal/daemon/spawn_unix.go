//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

// detachSysProcAttr 用 Setsid 让守护进程自建会话，彻底脱离 CLI 的进程组与终端。
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// terminateProcess 只对已核验过的 PID 发 SIGTERM，绝不按名字杀进程。
func terminateProcess(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Signal(syscall.SIGTERM)
}

// ProcessAlive 用 kill(pid, 0) 判定进程存活：ESRCH 视为已死，EPERM 视为仍存活。
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	err := syscall.Kill(pid, 0)
	if err == nil {
		return true
	}
	return err == syscall.EPERM
}
