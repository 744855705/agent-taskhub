package notify

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

// shellHookEnvKeys 是注入给 shell_hook 脚本的环境变量名。
const (
	envEvent   = "TASKHUB_EVENT"
	envGroupID = "TASKHUB_GROUP_ID"
	envTaskID  = "TASKHUB_TASK_ID"
)

// shellProgram 按操作系统选择执行壳：Unix 用 sh -c，Windows 优先 pwsh 再退回 cmd /C。
func shellProgram(command string) (string, []string) {
	if runtime.GOOS != "windows" {
		return "sh", []string{"-c", command}
	}
	if _, err := exec.LookPath("pwsh"); err == nil {
		return "pwsh", []string{"-NoProfile", "-NonInteractive", "-Command", command}
	}
	return "cmd", []string{"/C", command}
}

// runShellHook 执行一条自定义钩子脚本，并注入任务环境变量；超时即终止子进程。
func (e *Engine) runShellHook(ctx context.Context, hook ShellHookConfig, ev NotificationEvent) model.NotificationDelivery {
	channel := ChannelShellHook
	command := strings.TrimSpace(hook.Command)
	if command == "" {
		return failedDelivery(channel, "", "empty_command", "shell_hook 未配置 command")
	}
	timeout := time.Duration(hook.TimeoutSec) * time.Second
	if timeout <= 0 {
		timeout = defaultShellHookTimeoutSec * time.Second
	}
	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	name, args := shellProgram(command)
	cmd := exec.CommandContext(cmdCtx, name, args...)
	procutil.HideWindow(cmd)
	cmd.Env = append(os.Environ(),
		envEvent+"="+ev.EventType,
		envGroupID+"="+ev.GroupID,
		envTaskID+"="+ev.TaskID,
	)
	if err := cmd.Run(); err != nil {
		if errors.Is(cmdCtx.Err(), context.DeadlineExceeded) {
			return failedDelivery(channel, hookLabel(hook), "timeout", fmt.Sprintf("shell_hook 超时终止（%s）", timeout))
		}
		return failedDelivery(channel, hookLabel(hook), "exec_failed", err.Error())
	}
	return okDelivery(channel, hookLabel(hook))
}

// hookLabel 生成台账里的钩子标识：优先事件名，其次命令首词（不含完整命令，避免泄密）。
func hookLabel(hook ShellHookConfig) string {
	if event := strings.TrimSpace(hook.Event); event != "" {
		return event
	}
	fields := strings.Fields(hook.Command)
	if len(fields) == 0 {
		return "hook"
	}
	return fields[0]
}
