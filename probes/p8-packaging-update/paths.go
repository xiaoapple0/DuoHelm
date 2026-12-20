package main

import (
	"path/filepath"
	"runtime"
	"strings"
)

// canonPath 把路径规整成可比较的形式：先 Clean，再尽量解析符号链接（macOS 的 /var、/tmp 指向 /private/...，
// Windows 的 8.3 短路径会展开成长路径）；目标不存在或无法解析时退回 Clean 结果，不报错。
// Windows 与 macOS 的默认文件系统不区分大小写，这两个平台上再统一转小写。
func canonPath(p string) string {
	p = filepath.Clean(strings.TrimSpace(p))
	if r, err := filepath.EvalSymlinks(p); err == nil {
		p = r
	}
	if runtime.GOOS == "windows" || runtime.GOOS == "darwin" {
		p = strings.ToLower(p)
	}
	return p
}

// pathWithin 判断 child 是否等于 base 或位于 base 目录之内。
// 两侧都先经 canonPath 规整，并按路径分段判定（不是字符串前缀）：/a/python-other 不属于 /a/python。
func pathWithin(base, child string) bool {
	b, c := canonPath(base), canonPath(child)
	if b == "" || c == "" || b == "." || c == "." {
		return false
	}
	rel, err := filepath.Rel(b, c)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}
