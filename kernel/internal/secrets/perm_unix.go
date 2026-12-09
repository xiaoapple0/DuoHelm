//go:build !windows

package secrets

import (
	"io/fs"
	"os"
)

// checkPrivateFile 校验已打开文件的权限（调用方传入的是同一个句柄的 Stat 结果）。
func checkPrivateFile(name string, fi fs.FileInfo) error {
	return checkPrivateMode(name, fi.Mode())
}

// syncDir 尽力 fsync 目录，让刚完成的重命名在断电后也可见。重命名已经生效，
// 目录 fsync 的失败（部分文件系统不支持）不改变结果，因此忽略错误。
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
