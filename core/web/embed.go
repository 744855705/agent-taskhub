// Package web 提供 //go:embed 内嵌的离线单页控制台。
//
// 本任务（G001-T05）只交付最小占位首页：控制台的完整 DAG 看板、企业微信绑定与
// 容灾面板由 G001-T06 替换为正式实现。占位页保持零外部资源依赖，
// 断网、无 CDN、无构建工具也能打开，并且只读展示 /api/v1/health 的实时状态。
package web

// IndexHTML 是内嵌控制台的根页面。
//
// 这里用常量而非 //go:embed 文件，是因为 G001-T05 的允许改动范围只包含本文件；
// G001-T06 落地正式前端时可直接替换为 //go:embed dist/* 而不影响 server 侧调用方。
var IndexHTML = []byte(placeholderPage)

const placeholderPage = "<!doctype html>\n" +
	"<html lang=\"zh-CN\">\n" +
	"<head>\n" +
	"<meta charset=\"utf-8\">\n" +
	"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n" +
	"<title>TaskHub 控制台</title>\n" +
	"<style>\n" +
	"body{font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;margin:0;padding:2rem;" +
	"background:#0f1115;color:#e6e8eb;}\n" +
	"h1{font-size:1.35rem;margin:0 0 .75rem;}\n" +
	"p{line-height:1.7;margin:.35rem 0;color:#a8b0bb;}\n" +
	"code{background:#1a1f27;padding:.15rem .35rem;border-radius:4px;color:#e6e8eb;}\n" +
	".card{max-width:44rem;border:1px solid #242a33;border-radius:10px;padding:1.25rem 1.5rem;" +
	"background:#141920;}\n" +
	".ok{color:#4ade80;}\n.warn{color:#fbbf24;}\n" +
	"</style>\n" +
	"</head>\n" +
	"<body>\n" +
	"<div class=\"card\">\n" +
	"<h1>TaskHub 控制台（占位页）</h1>\n" +
	"<p>服务已在 <code>127.0.0.1</code> 上运行，完整 DAG 看板、企业微信绑定与容灾面板" +
	"将在 G001-T06 内嵌交付。</p>\n" +
	"<p>守护进程状态：<span id=\"health\" class=\"warn\">检测中…</span></p>\n" +
	"<p>API 入口：<code>/api/v1/health</code>、<code>/api/v1/tasks</code>、" +
	"<code>/api/v1/events/ui</code></p>\n" +
	"</div>\n" +
	"<script>\n" +
	"fetch(\"/api/v1/health\").then(r=>r.json()).then(d=>{var el=document.getElementById(\"health\");" +
	"el.textContent=\"ok · pid \"+d.pid+\" · uptime \"+d.uptime_sec+\"s · v\"+d.version;" +
	"el.className=\"ok\";}).catch(()=>{var el=document.getElementById(\"health\");" +
	"el.textContent=\"服务不可达\";});\n" +
	"</script>\n" +
	"</body>\n" +
	"</html>\n"
