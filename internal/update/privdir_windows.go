//go:build windows

package update

import "github.com/xiaoapple0/duohelm/internal/winacl"

// mkPrivateDir 新建仅本人与 SYSTEM 可访问的目录（目录已存在则失败，不改动它）。
func mkPrivateDir(path string) error { return winacl.SetPrivateDir(path) }
