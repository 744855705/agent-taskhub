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
