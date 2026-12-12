//go:build !windows

package secrets

import (
	"fmt"
	"os"
)

// checkPrivateFile 校验已打开文件的权限：对调用方已经打开的这同一个句柄 Stat（符号链接会被跟随，检查的是打开的目标），
// 不再按路径重新查找，所以不存在“检查一个对象、读取另一个对象”的间隙。
func checkPrivateFile(name string, f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return fmt.Errorf("secrets: 检查 %s 的权限: %w", name, err)
	}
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
