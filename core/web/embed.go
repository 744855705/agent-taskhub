// Package web 提供 //go:embed 内嵌的离线单页控制台。
//
// 所有 HTML/CSS/JS 都从本包打包进 Go 单二进制，不依赖外部 CDN、字体或前端构建工具。
package web

import "embed"

// FS 是内嵌控制台的静态资源文件系统（index.html、app.css、app.js 与 modules/*.js）。
//
//go:embed index.html app.css app.js modules/*.js
var FS embed.FS
