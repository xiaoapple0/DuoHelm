package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// LockFileName 是数据目录下单实例锁文件的固定文件名。
const LockFileName = "duohelm.lock"

// ErrLocked 表示数据目录已被另一个 duohelm 进程（或同一进程里的另一个 [Store]）打开。
// 只有“确认锁被别人持有”才返回它；取锁时遇到的其他错误（文件系统不支持文件锁、权限等）
// 表示状态未知，原样报错，不冒充“已被占用”，也不当作“没人占用”继续打开。
var ErrLocked = errors.New("store: 数据目录已被另一个 duohelm 进程使用")

// dirLock 是数据目录上持有的排他文件锁。锁绑定在打开的文件句柄上：release 关闭句柄，
// 进程退出（含被强杀、崩溃）时由操作系统关闭句柄并释放，不依赖锁文件是否存在或其中的内容。
type dirLock struct {
	f *os.File
}

// acquireDirLock 在 <dataDir>/duohelm.lock 上取排他、非阻塞的操作系统文件锁，取不到立即返回，不等待。
// dataDir 必须已经过 [prepareDataDir] 校验。锁文件在释放后保留，不删除：
// 删除会与“另一进程刚打开旧文件、尚未加锁”的窗口竞态，使两个进程各锁一个不同的文件。
func acquireDirLock(dataDir string) (*dirLock, error) {
	path := filepath.Join(dataDir, LockFileName)

	// 锁文件必须是普通文件：符号链接会让锁落在目录之外的文件上，与数据目录“拒绝符号链接”同口径。
	switch fi, err := os.Lstat(path); {
	case err == nil:
		if !fi.Mode().IsRegular() {
			return nil, fmt.Errorf("%w: 锁文件 %s 不是普通文件", ErrDataDir, path)
		}
	case errors.Is(err, os.ErrNotExist):
	default:
		return nil, fmt.Errorf("%w: 无法检查锁文件 %s: %w", ErrDataDir, path, err)
	}

	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("store: 打开锁文件 %s: %w", path, err)
	}
	if err := lockFile(f); err != nil {
		closeErr := f.Close()
		if errors.Is(err, errWouldBlock) {
			return nil, errors.Join(fmt.Errorf("%w（锁文件 %s）", ErrLocked, path), closeErr)
		}
		return nil, errors.Join(fmt.Errorf("store: 锁定 %s: %w", path, err), closeErr)
	}
	return &dirLock{f: f}, nil
}

// release 释放锁并关闭锁文件，可重复调用。
func (l *dirLock) release() error {
	if l == nil || l.f == nil {
		return nil
	}
	f := l.f
	l.f = nil
	return errors.Join(unlockFile(f), f.Close())
}

// errWouldBlock 是各平台“锁被别人持有”的统一标记，由 lockFile 返回。
var errWouldBlock = errors.New("lock held by another owner")
