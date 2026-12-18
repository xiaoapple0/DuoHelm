//go:build !windows

package remote

import (
	"fmt"
	"os"
	"syscall"
)

// makePrivateDir 新建仅本人可访问的目录（0700）。父目录必须已存在；path 已存在时返回满足 os.ErrExist 的错误。
// 显式 Chmod 是为了不依赖 umask（umask 只会收紧，但这里不假设调用方的 umask）。
func makePrivateDir(path string) error {
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	return os.Chmod(path, 0o700)
}

// checkPrivateDir 要求 path 是仅本人可访问的普通目录：不是符号链接，没有任何组或其他用户的权限位，属主是当前有效用户。
// 不自动修改权限。
func checkPrivateDir(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.IsDir() || fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return fmt.Errorf("%s 不是普通目录（可能是符号链接）", path)
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s 权限 %#o 比 0700 宽（不会自动修改，请手动 chmod 700）", path, perm)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s 的属主不是当前用户", path)
	}
	return nil
}

// restrictFile 显式把新建的临时文件收紧到 0600，不依赖 umask 与 CreateTemp 的默认行为。
func restrictFile(f *os.File) error { return f.Chmod(0o600) }

// checkKeyFile 要求已打开的私钥文件没有任何组或其他用户的权限位（权限比 0600 宽即拒绝）。不自动修改权限。
func checkKeyFile(_ *os.File, fi os.FileInfo, name string) error {
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("%s 权限 %#o 比 0600 宽（不会自动修改，请手动 chmod 600）", name, perm)
	}
	return nil
}

// syncDir 尽力 fsync 目录，让重命名落盘；失败不影响写入结果（文件内容已经 fsync）。
func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}
