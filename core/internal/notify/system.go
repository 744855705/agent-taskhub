package notify

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/procutil"
)

const systemNotifyTimeout = 10 * time.Second

// sendSystem 按当前操作系统投递一条桌面通知。
//
// 找不到对应命令（如无桌面环境的 Linux）时记为失败并写台账，绝不 panic。
func (e *Engine) sendSystem(ctx context.Context, ev NotificationEvent) model.NotificationDelivery {
	channel := ChannelSystem
	title := strings.TrimSpace(ev.Title)
	if title == "" {
		title = eventLabel(ev.EventType)
	}
	body := strings.TrimSpace(ev.Body)
	if body == "" {
		body = strings.TrimSpace(strings.Join([]string{ev.GroupID, ev.TaskID}, " "))
	}
	cmdCtx, cancel := context.WithTimeout(ctx, systemNotifyTimeout)
	defer cancel()

	var name string
	var args []string
	switch runtime.GOOS {
	case "linux":
		name, args = "notify-send", []string{title, body}
	case "darwin":
		script := fmt.Sprintf("display notification %s with title %s", appleScriptString(body), appleScriptString(title))
		name, args = "osascript", []string{"-e", script}
	case "windows":
		script := fmt.Sprintf(`[Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] > $null; $t=[Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02); $n=$t.GetElementsByTagName("text"); $n.Item(0).AppendChild($t.CreateTextNode(%s)) > $null; $n.Item(1).AppendChild($t.CreateTextNode(%s)) > $null; [Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier("agent-taskhub").Show([Windows.UI.Notifications.ToastNotification]::new($t))`, powerShellString(title), powerShellString(body))
		name, args = "powershell", []string{"-NoProfile", "-NonInteractive", "-Command", script}
	default:
		return failedDelivery(channel, runtime.GOOS, "unsupported_os", fmt.Sprintf("系统通知不支持的操作系统：%s", runtime.GOOS))
	}

	cmd := exec.CommandContext(cmdCtx, name, args...)
	procutil.HideWindow(cmd)
	if err := cmd.Run(); err != nil {
		if cmdCtx.Err() != nil {
			return failedDelivery(channel, name, "timeout", fmt.Sprintf("系统通知超时（%s）", systemNotifyTimeout))
		}
		return failedDelivery(channel, name, "exec_failed", err.Error())
	}
	return okDelivery(channel, name)
}

// appleScriptString 把文本转成可安全嵌入 AppleScript 的双引号字符串。
func appleScriptString(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
	return `"` + replacer.Replace(s) + `"`
}

// powerShellString 把文本转成可安全嵌入 PowerShell 的单引号字符串。
func powerShellString(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}
