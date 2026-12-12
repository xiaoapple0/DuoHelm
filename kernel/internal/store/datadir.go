package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// prepareDataDir 校验并（必要时）创建数据目录。dataDir 必须是不含 '?' 的绝对路径。
// 不存在则创建为私有目录（POSIX 上 0700，显式 chmod 不受 umask 影响；Windows 上一步创建带受保护的仅本人 + SYSTEM DACL）；
// 已存在则必须是普通目录（不是符号链接，也不是 Windows 的目录联接），POSIX 上权限恰为 0700 且属主是 uid，
// Windows 上实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators，否则返回 [ErrDataDir]，不会自动改权限。
// Lstat 返回“不存在”以外的错误（如权限不足）表示状态未知，原样报错，不当作“不存在”去创建。
func prepareDataDir(dataDir string, uid int) error {
	return prepareDataDirWith(dataDir, uid, mkdirPrivate)
}

// prepareDataDirWith 的 mkdir 是“创建新的私有目录”的注入点：返回 nil 表示本次调用真的创建了目录；
// 返回满足 errors.Is(err, os.ErrExist) 的错误表示目录已被别人先建好——这时只做已存在目录的校验，
// 不对它设权（并发创建者建的目录可能过宽，改权限会掩盖问题）；其他错误原样失败。
func prepareDataDirWith(dataDir string, uid int, mkdir func(string) error) error {
	if !filepath.IsAbs(dataDir) {
		return fmt.Errorf("%w: %q 不是绝对路径", ErrDataDir, dataDir)
	}
	if strings.ContainsRune(dataDir, '?') {
		return fmt.Errorf("%w: 路径 %q 含 '?'（驱动按它切分 DSN）", ErrDataDir, dataDir)
	}
	dataDir = filepath.Clean(dataDir)

	_, err := os.Lstat(dataDir)
	switch {
	case err == nil:
	case errors.Is(err, os.ErrNotExist):
		if err := os.MkdirAll(filepath.Dir(dataDir), 0o700); err != nil {
			return fmt.Errorf("%w: 创建上级目录: %w", ErrDataDir, err)
		}
		err := mkdir(dataDir)
		if err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: 创建 %s: %w", ErrDataDir, dataDir, err)
		}
		// 只有本次调用真的创建了目录才收紧权限（POSIX 上显式 chmod 0700，不依赖 umask）；
		// os.ErrExist 说明是并发创建者建的目录，直接进入下面的已存在校验，不改它的权限。
		// 先确认它不是符号链接再 chmod：os.Chmod 会跟随链接。
		if err == nil {
			fi, err := os.Lstat(dataDir)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrDataDir, err)
			}
			if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) == 0 && fi.IsDir() {
				if err := chmodPrivate(dataDir); err != nil {
					return fmt.Errorf("%w: 收紧 %s 权限: %w", ErrDataDir, dataDir, err)
				}
			}
		}
	default:
		return fmt.Errorf("%w: 无法检查 %s: %w", ErrDataDir, dataDir, err)
	}

	// 创建后重新 Lstat：校验的是最终落盘的状态。
	fi, err := os.Lstat(dataDir)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDataDir, err)
	}
	// Go 1.23+ 的 Windows 上，Lstat 对 NTFS 目录联接（Junction）不置 ModeSymlink 而是置 ModeIrregular（Go 1.26.7 实测只有
	// ModeIrregular、没有 ModeDir，所以下面的 !IsDir 也会拦住它）；显式拒绝 ModeIrregular，不依赖标准库是否带 ModeDir。
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: %s 不是普通目录（符号链接、目录联接或文件）", ErrDataDir, dataDir)
	}
	if err := checkDirPerm(dataDir, fi, uid); err != nil {
		return fmt.Errorf("%w: %w", ErrDataDir, err)
	}
	return nil
}
