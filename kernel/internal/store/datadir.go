package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// prepareDataDir 校验并（必要时）创建数据目录。dataDir 必须是不含 '?' 的绝对路径。
// 不存在则创建为 0700（显式 chmod，不受 umask 影响）；已存在则必须是普通目录（不是符号链接），
// POSIX 上权限恰为 0700 且属主是 uid，否则返回 [ErrDataDir]，不会自动改权限。
// Lstat 返回“不存在”以外的错误（如权限不足）表示状态未知，原样报错，不当作“不存在”去创建。
func prepareDataDir(dataDir string, uid int) error {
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
		if err := os.Mkdir(dataDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("%w: 创建 %s: %w", ErrDataDir, dataDir, err)
		}
		// 刚创建的目录收紧到 0700（不依赖 umask）；若是并发创建者建的已存在目录，下面的校验会兜底。
		// 先确认它不是符号链接再 chmod：os.Chmod 会跟随链接。
		fi, err := os.Lstat(dataDir)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrDataDir, err)
		}
		if fi.Mode()&os.ModeSymlink == 0 && fi.IsDir() {
			if err := chmodPrivate(dataDir); err != nil {
				return fmt.Errorf("%w: 收紧 %s 权限: %w", ErrDataDir, dataDir, err)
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
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: %s 不是普通目录（符号链接或文件）", ErrDataDir, dataDir)
	}
	if err := checkDirPerm(dataDir, fi, uid); err != nil {
		return fmt.Errorf("%w: %w", ErrDataDir, err)
	}
	return nil
}
