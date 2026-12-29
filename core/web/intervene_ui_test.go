package web

import (
	"strings"
	"testing"
)

// TestInterveneUIAssets 静态校验：
//   - 任务组列表/详情与任务详情页均具备分级介入入口；
//   - 覆盖全部 5 档 action 与 /intervene API 调用；
//   - 未新增独立顶栏介入 Tab；
//   - 离线资源零外部 CDN。
func TestInterveneUIAssets(t *testing.T) {
	appJS, err := FS.ReadFile("app.js")
	if err != nil {
		t.Fatalf("read app.js: %v", err)
	}
	indexHTML, err := FS.ReadFile("index.html")
	if err != nil {
		t.Fatalf("read index.html: %v", err)
	}
	appCSS, err := FS.ReadFile("app.css")
	if err != nil {
		t.Fatalf("read app.css: %v", err)
	}
	js := string(appJS)
	html := string(indexHTML)
	css := string(appCSS)
	combined := js + "\n" + html + "\n" + css

	for _, want := range []string{
		"/intervene",
		`data-intervene-action="`,
		`key: "resume"`,
		`key: "reset"`,
		`key: "reassign"`,
		`key: "hard_block"`,
		`key: "cancel"`,
		"去处理介入",
		"需要介入",
		"group-recovery-strip",
		"diagnosis-banner",
		"二次确认",
	} {
		if !strings.Contains(combined, want) {
			t.Fatalf("web console missing %q (intervene entry requirement)", want)
		}
	}
	if strings.Contains(strings.ToLower(combined), "https://cdn") {
		t.Fatalf("web console must not reference external CDN")
	}
	if strings.Contains(html, `data-tab="intervene"`) {
		t.Fatalf("must not add a new top-level intervene tab")
	}
	if strings.Contains(html, `data-tab="reset-session"`) {
		t.Fatalf("must not add a new top-level reset-session tab")
	}
}
