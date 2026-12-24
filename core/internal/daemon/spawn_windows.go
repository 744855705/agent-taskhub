//go:build windows

package daemon

import (
	"os"
	"syscall"
	"unsafe"
)

const (
	createNewProcessGroup = 0x00000200
	detachedProcess       = 0x00000008
	stillActive           = 259
	processQueryLimited   = 0x1000
)

var (
	procOpenProcess        = kernel32DLL.NewProc("OpenProcess")
	procGetExitCodeProcess = kernel32DLL.NewProc("GetExitCodeProcess")
	procCloseHandle        = kernel32DLL.NewProc("CloseHandle")
)

// detachSysProcAttr 用 DETACHED_PROCESS | CREATE_NEW_PROCESS_GROUP 让守护进程独立于父进程组。
func detachSysProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: detachedProcess | createNewProcessGroup}
}

// terminateProcess 只对已核验过的 PID 终止进程。
func terminateProcess(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return p.Kill()
}

// ProcessAlive 用 OpenProcess + GetExitCodeProcess 判定存活，避免误摘仍在运行的观察者。
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return true
	}
	handle, _, _ := procOpenProcess.Call(uintptr(processQueryLimited), 0, uintptr(pid))
	if handle == 0 {
		return false
	}
	defer func() { _, _, _ = procCloseHandle.Call(handle) }()
	var code uint32
	r, _, _ := procGetExitCodeProcess.Call(handle, uintptr(unsafe.Pointer(&code)))
	if r == 0 {
		return true
	}
	return code == stillActive
}
