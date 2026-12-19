//go:build !windows

package update

import "os"

// mkPrivateDir 新建 0700 目录（目录已存在则失败，不改动它）。
func mkPrivateDir(path string) error { return os.Mkdir(path, 0o700) }
