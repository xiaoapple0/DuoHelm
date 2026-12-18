// Package web 是零构建前端（原生 HTML / CSS / ES 模块）的嵌入包，桌面外壳与后续的网页远程管理共用同一份前端源码。
//
// 本包只依赖标准库 embed 与 io/fs，保持纯 Go、无 CGO（CGO_ENABLED=0 可构建）。
package web

import (
	"embed"
	"io/fs"
)

// files 只嵌入运行时需要的文件，嵌入清单逐个列出文件名，不用目录通配：embed.FS 无法排除文件，
// 目录通配会把 *.test.mjs 与 *.d.ts 一并打进二进制。新增运行文件时必须在这里追加；embed_test.go 会核对
// 磁盘上的运行文件与嵌入清单一致，漏列会失败。
//
//go:embed index.html styles.css app.js lib/connect.js lib/remote.js lib/ui.js pages/common.js pages/plugins.js pages/tasks.js pages/audit.js pages/remote.js
var files embed.FS

// Files 返回前端静态资源的文件系统，根目录就是 web/ 本身（例如 "lib/connect.js"）。
func Files() fs.FS {
	return files
}
