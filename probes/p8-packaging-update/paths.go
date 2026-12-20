package main

import (
	"path/filepath"
	"runtime"
	"strings"
)

// resolveWith 用 eval（生产环境是 filepath.EvalSymlinks）解析 p 里的符号链接。
// 路径本身不存在时，向上找到最近一个能解析的祖先目录，解析它再把不存在的尾部拼回：
// 否则符号链接目录（macOS 的 /var → /private/var）下不存在的路径会保持未解析，
// 与同一目录下已存在、已被解析的路径口径不一致。一路都解析不了时原样返回 p。
func resolveWith(p string, eval func(string) (string, error)) string {
	var tail []string
	for cur := p; ; {
		if r, err := eval(cur); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				r = filepath.Join(r, tail[i])
			}
			return r
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

// canonPath 把路径规整成可比较的形式：先 Clean，再解析符号链接（macOS 的 /var、/tmp 指向 /private/...，
// Windows 的 8.3 短路径会展开成长路径），路径不存在的部分见 resolveWith；无法解析时退回 Clean 结果，不报错。
// Windows 与 macOS 的默认文件系统不区分大小写，这两个平台上再统一转小写。
func canonPath(p string) string {
	p = resolveWith(filepath.Clean(strings.TrimSpace(p)), filepath.EvalSymlinks)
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
