package web

import (
	"strings"
	"testing"
)

// TestConsoleProfileBadgeAndDropdownMarkers 验证执行器 profile 徽标、筛选/路由下拉标签与离线红线。
func TestConsoleProfileBadgeAndDropdownMarkers(t *testing.T) {
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	script := string(js)
	for _, marker := range []string{
		"record.profile",
		`class="executor-profile-badge" data-executor-profile="${escapeHtml(profile)}"`,
		"profile: ${escapeHtml(profile)}",
		"executorDisplayLabel",
		"[profile:",
		"executorOptionLabel",
		"renderHelperRouteForm",
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing profile marker %s", marker)
		}
	}
	if strings.Contains(script, "console.") {
		t.Fatalf("app.js must not contain console.*")
	}
	html, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	css, err := FS.ReadFile("app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	for name, content := range map[string]string{
		"index.html": string(html),
		"app.js":     script,
		"app.css":    string(css),
	} {
		lower := strings.ToLower(content)
		if strings.Contains(lower, "http://") || strings.Contains(lower, "https://") {
			t.Fatalf("%s must not contain external HTTP reference", name)
		}
	}
}

// TestConsoleExecutorStatusTabsMarkers 验证执行器在线/离线列表通过标题旁的 tab 切换。
func TestConsoleExecutorStatusTabsMarkers(t *testing.T) {
	js, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	script := string(js)
	for _, marker := range []string{
		`executorStatusTab: "online"`,
		`<h3>🛰️ 执行器在线状态</h3>`,
		`class="executor-title-row"`,
		`class="executor-status-tabs"`,
		`data-executor-status-tab="online"`,
		`data-executor-status-tab="unauthorized"`,
		`data-executor-status-tab="offline"`,
		`var unauthorizedList = list.filter`,
		`var onlineList = list.filter`,
		`var offlineList = list.filter`,
		`data-executor-approve-node=`,
		`暂无在线执行器`,
		`暂无未授权执行器`,
		`暂无离线执行器`,
		`button[data-executor-status-tab]`,
	} {
		if !strings.Contains(script, marker) {
			t.Fatalf("app.js missing executor status tab marker %s", marker)
		}
	}
	if strings.Contains(script, "console.") {
		t.Fatalf("app.js must not contain console.*")
	}
	css, err := FS.ReadFile("app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	cssText := string(css)
	for _, marker := range []string{".executor-title-row", ".executor-status-tabs", ".executor-status-tab"} {
		if !strings.Contains(cssText, marker) {
			t.Fatalf("app.css missing executor status tab style %s", marker)
		}
	}
	lowerCSS := strings.ToLower(cssText)
	if strings.Contains(lowerCSS, "http://") || strings.Contains(lowerCSS, "https://") {
		t.Fatalf("app.css must not contain external HTTP reference")
	}
}
