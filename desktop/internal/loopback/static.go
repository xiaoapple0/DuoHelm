package loopback

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
)

// serveStatic 只提供 files 里的普通文件：根路径映射到 index.html，目录与不存在的路径都是 404，
// 非 GET / HEAD 是 405；不做目录列表，也不信任请求路径里的 .. 段（先清理再校验）。
func serveStatic(w http.ResponseWriter, r *http.Request, files fs.FS) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	info, err := fs.Stat(files, name)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	// 页面随前端升级而变，且文件没有修改时间：禁止缓存，避免外壳升级后加载到旧脚本。
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeFileFS(w, r, files, name)
}
