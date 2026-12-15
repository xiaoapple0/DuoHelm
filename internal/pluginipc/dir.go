package pluginipc

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	socketName    = "s.sock"
	readyName     = "ready"
	dirNamePrefix = "dh-"
	// MkdirTemp 的随机后缀最多 10 位十进制数；估算候选目录能否放下 socket 路径时按最坏情况计。
	maxMkdirTempSuffix = 10
	dirEntropyBytes    = 6
)

// PrivateDir 是内核为一次插件启动创建的私有目录（POSIX 上 0700，属主为当前用户；Windows 上受保护的 DACL，
// 只有当前用户与 SYSTEM 可访问，对子对象可继承）：里面只放 UDS socket 与就绪文件，退出时必须 [PrivateDir.Close] 整体删除。
type PrivateDir struct {
	path string

	mu     sync.Mutex
	closed bool
}

type dirOptions struct {
	tempDir       func() string                                // 默认 os.TempDir
	posixFallback string                                       // 默认 posixFallbackDir（Windows 为空）
	maxSocketPath int                                          // 默认 MaxUDSPathLen
	getuid        func() int                                   // 默认 currentUID
	mkdirTemp     func(parent, pattern string) (string, error) // 默认 mkdirTemp（POSIX os.MkdirTemp；Windows 一步建出带私有 DACL 的目录）；测试注入以模拟创建后被换成符号链接
}

func (o dirOptions) withDefaults() dirOptions {
	if o.tempDir == nil {
		o.tempDir = os.TempDir
	}
	if o.posixFallback == "" {
		o.posixFallback = posixFallbackDir
	}
	if o.maxSocketPath == 0 {
		o.maxSocketPath = MaxUDSPathLen
	}
	if o.getuid == nil {
		o.getuid = currentUID
	}
	if o.mkdirTemp == nil {
		o.mkdirTemp = mkdirTemp
	}
	return o
}

// NewPrivateDir 在 base 下创建私有目录。base 为空表示用系统临时目录。
//
// UDS 传输下，socket 路径（目录 + s.sock）必须不超过 [MaxUDSPathLen] 字节：base 放不下时（例如 macOS 的 t.TempDir()）
// 依次回退到 os.TempDir()、POSIX 的 /tmp，用 os.MkdirTemp（O_EXCL 创建、带高熵随机名）建出私有短目录；
// 候选全部放不下返回 [ErrSocketPathTooLong]。只有“路径过长”才触发回退，base 不存在等其他错误原样返回，不会被掩盖。
// TCP 传输不创建 socket，不回退。
//
// 创建后用 os.Lstat 校验目录不是符号链接 / 目录联接、是目录；POSIX 上还校验权限恰为 0700 且属主是当前用户，
// Windows 上创建时就一步带上受保护的私有 DACL，并校验实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators
// （不跟随重解析点，见 internal/winacl）。校验失败会删除刚建的目录并返回 [ErrUnsafeDir]。
func NewPrivateDir(base string, t Transport) (*PrivateDir, error) {
	return newPrivateDir(base, t, dirOptions{})
}

func newPrivateDir(base string, t Transport, opt dirOptions) (*PrivateDir, error) {
	opt = opt.withDefaults()
	if _, err := t.network(); err != nil {
		return nil, err
	}
	if t == TransportTCP {
		if base == "" {
			base = opt.tempDir()
		}
		abs, err := absDir(base)
		if err != nil {
			return nil, err
		}
		return makePrivateDir(abs, opt)
	}

	// 候选按需求值：前一个放得下就不会碰后面的。
	candidates := []func() string{func() string { return base }, opt.tempDir}
	if opt.posixFallback != "" {
		candidates = append(candidates, func() string { return opt.posixFallback })
	}
	var tooLong []error
	for _, next := range candidates {
		c := next()
		if c == "" {
			continue
		}
		c, err := absDir(c)
		if err != nil {
			return nil, err
		}
		// 创建前按最坏情况估算：目录名 = 前缀 + 随机十六进制 + "-" + MkdirTemp 随机数。
		worst := worstSocketLen(c)
		if worst > opt.maxSocketPath {
			tooLong = append(tooLong, fmt.Errorf("候选目录 %q 过长（socket 路径最坏 %d 字节，上限 %d）", c, worst, opt.maxSocketPath))
			continue
		}
		d, err := makePrivateDir(c, opt)
		if err != nil {
			return nil, err
		}
		if sock := d.SocketPath(); len(sock) > opt.maxSocketPath {
			_ = d.Close()
			return nil, fmt.Errorf("%w: %d 字节（上限 %d）", ErrSocketPathTooLong, len(sock), opt.maxSocketPath)
		}
		return d, nil
	}
	return nil, fmt.Errorf("%w: %w", ErrSocketPathTooLong, errors.Join(tooLong...))
}

// absDir 把目录规范化为绝对路径：内核与插件子进程的工作目录可以不同，就绪文件与 socket 路径必须在两边含义一致，
// UDS 的长度估算也必须基于真实的绝对路径。无法解析时返回错误，不退回相对路径。
func absDir(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("pluginipc: 无法把 %q 规范化为绝对路径: %w", p, err)
	}
	return abs, nil
}

// worstSocketLen 是在 parent 下建私有目录后 socket 路径的最坏长度：目录名 = 前缀 + 随机十六进制 + "-" + MkdirTemp 随机数。
func worstSocketLen(parent string) int {
	return len(filepath.Join(parent, dirNamePrefix)) + 2*dirEntropyBytes + 1 + maxMkdirTempSuffix + 1 + len(socketName)
}

// makePrivateDir 在 parent 下创建并校验私有目录。
func makePrivateDir(parent string, opt dirOptions) (*PrivateDir, error) {
	var entropy [dirEntropyBytes]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, fmt.Errorf("pluginipc: 生成目录随机名失败: %w", err)
	}
	path, err := opt.mkdirTemp(parent, dirNamePrefix+hex.EncodeToString(entropy[:])+"-*")
	if err != nil {
		return nil, fmt.Errorf("pluginipc: 创建私有目录: %w", err)
	}
	// 先确认刚建的条目确实是目录而不是符号链接，再收紧权限：os.Chmod 会跟随符号链接，
	// 不先检查就可能把别人的目录改成 0700。
	if err := lstatPlainDir(path); err != nil {
		_ = os.Remove(path)
		return nil, err
	}
	if err := chmodPrivate(path); err != nil {
		_ = os.Remove(path)
		return nil, fmt.Errorf("pluginipc: 收紧私有目录权限: %w", err)
	}
	if err := verifyPrivateDir(path, opt.getuid()); err != nil {
		// os.Remove 不递归：校验失败的目录（可能是被换成了别的东西）只尝试摘掉这一个条目。
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, rmErr)
		}
		return nil, err
	}
	return &PrivateDir{path: path}, nil
}

// verifyPrivateDir 用 Lstat 校验：不是符号链接、是目录；POSIX 上权限恰为 0700 且属主等于 uid，Windows 上 DACL 仅本人可访问（uid 不参与）。
func verifyPrivateDir(path string, uid int) error {
	fi, err := lstatDir(path)
	if err != nil {
		return err
	}
	return checkPerm(path, fi, uid)
}

func lstatPlainDir(path string) error {
	_, err := lstatDir(path)
	return err
}

func lstatDir(path string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsafeDir, err)
	}
	// Go 1.23+ 的 Windows 上，Lstat 对 NTFS 目录联接（Junction）不置 ModeSymlink 而是置 ModeIrregular（Go 1.26.7 实测只有
	// ModeIrregular、没有 ModeDir，所以下面的 !IsDir 也会拦住它）；显式拒绝 ModeIrregular，不依赖标准库是否带 ModeDir。
	if fi.Mode()&(os.ModeSymlink|os.ModeIrregular) != 0 || !fi.IsDir() {
		return nil, fmt.Errorf("%w: %s 不是普通目录（可能是符号链接或目录联接）", ErrUnsafeDir, path)
	}
	return fi, nil
}

// Path 是目录路径。
func (d *PrivateDir) Path() string { return d.path }

// SocketPath 是目录内分配给 UDS 的 socket 路径。
func (d *PrivateDir) SocketPath() string { return filepath.Join(d.path, socketName) }

// ReadyFilePath 是目录内尚不存在的就绪文件路径。
func (d *PrivateDir) ReadyFilePath() string { return filepath.Join(d.path, readyName) }

// Close 整体删除私有目录（含服务端强杀后残留的 socket、就绪文件与临时文件），可重复调用。
// Windows 上刚退出的进程可能仍短暂持有文件，删除失败会有界重试；最终仍失败则返回错误，调用方不得把它当成“已清理”。
func (d *PrivateDir) Close() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil
	}
	var err error
	for range 20 {
		// RemoveAll 对顶层符号链接只摘掉链接本身，不会跟随删除目标。
		if err = os.RemoveAll(d.path); err == nil {
			d.closed = true
			return nil
		}
		time.Sleep(25 * time.Millisecond)
	}
	return fmt.Errorf("pluginipc: 清理私有目录 %s: %w", d.path, err)
}
