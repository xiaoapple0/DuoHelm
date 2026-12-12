// Package web 把零构建前端（index.html + 原生 ES 模块）打进外壳二进制。
package web

import "embed"

// Files 的根目录就是 web/ 本身：外壳以它作为窗口的静态资源。
//
//go:embed index.html app.js connect.js watch.js check.html check.js crosscheck.js
var Files embed.FS
