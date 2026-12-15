package pluginipc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// maxReadyFileSize 是就绪文件的大小上限：里面只有一个端点，超出说明被替换或损坏，按不合法处理而不是读入内存。
	maxReadyFileSize = 4 << 10
	defaultPollEvery = 20 * time.Millisecond
)

// ReadyWait 是 [WaitReadyFile] 的可选参数，零值可用。
type ReadyWait struct {
	// Interval 是轮询间隔，<= 0 表示 20ms。
	Interval time.Duration
	// Exited 非 nil 时，它被关闭表示插件进程已退出：再读最后一次就绪文件（避免“写完即退出”的竞态），
	// 仍没有则返回 [ErrPluginExited]。用通道而不是依赖 proctree，保持两个包互不依赖。
	Exited <-chan struct{}
}

// WaitReadyFile 轮询读取就绪文件并返回其中的端点文本（只去掉末尾一个换行），直到 ctx 结束。
//
// 读取语义（fail closed）：
//   - 文件不存在表示尚未就绪，继续轮询；
//   - Windows 上插件刚 os.replace 完或杀毒软件扫描时会有短暂的共享锁冲突（ERROR_SHARING_VIOLATION 等），有界重试直到 ctx 结束；
//   - 路径是符号链接、目录、FIFO 等非普通文件，或文件为空、超过 4 KiB，立即返回 [ErrInvalidReadyFile]
//     （不打开 FIFO，避免阻塞；插件按约定先写临时文件再原子重命名，所以不会读到空文件）；
//   - 其他读取错误视为“未知”，原样返回，不当作未就绪。
//
// 返回的端点尚未校验，调用方必须经 [ValidateEndpoint] 校验后才能拨号（[Session.Dial] 已封装）。
func WaitReadyFile(ctx context.Context, path string, w ReadyWait) (string, error) {
	return waitReadyFile(ctx, path, w, readReadyFile)
}

// waitReadyFile 是 [WaitReadyFile] 的实现；read 可注入，供测试在不依赖操作系统文件锁行为的前提下
// 确定性地构造“读取遇到短暂冲突”的场景。
func waitReadyFile(ctx context.Context, path string, w ReadyWait, read func(string) (string, error)) (string, error) {
	interval := w.Interval
	if interval <= 0 {
		interval = defaultPollEvery
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()

	var lastTransient error
	for {
		ep, err := read(path)
		switch {
		case err == nil:
			return ep, nil
		case errors.Is(err, fs.ErrNotExist):
		case isTransientReadError(err):
			lastTransient = err
		default:
			return "", err
		}
		select {
		case <-w.Exited:
			if ep, err := read(path); err == nil {
				return ep, nil
			}
			return "", ErrPluginExited
		case <-ctx.Done():
			if lastTransient != nil {
				return "", fmt.Errorf("pluginipc: 等待就绪文件: %w（最后一次读取错误: %v）", ctx.Err(), lastTransient)
			}
			return "", fmt.Errorf("pluginipc: 等待就绪文件: %w", ctx.Err())
		case <-tick.C:
		}
	}
}

// readReadyFile 读取一次就绪文件。
func readReadyFile(path string) (string, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !li.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s 不是普通文件（模式 %v）", ErrInvalidReadyFile, path, li.Mode())
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	// 防止 Lstat 与 Open 之间被换成别的文件。
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		return "", fmt.Errorf("%w: %s 在读取过程中被替换", ErrInvalidReadyFile, path)
	}
	b, err := io.ReadAll(io.LimitReader(f, maxReadyFileSize+1))
	if err != nil {
		return "", err
	}
	if len(b) > maxReadyFileSize {
		return "", fmt.Errorf("%w: %s 超过 %d 字节", ErrInvalidReadyFile, path, maxReadyFileSize)
	}
	ep := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	if ep == "" {
		return "", fmt.Errorf("%w: %s 为空", ErrInvalidReadyFile, path)
	}
	return ep, nil
}

// WriteReadyFile 是插件侧的对应实现（Go 编写的插件与测试使用）：先在同目录写临时文件（POSIX 权限 0600），
// 再原子重命名到 path，读取方不会看到半截或空文件。path 按约定尚不存在（已存在时会被原子替换）。
func WriteReadyFile(path, endpoint string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	fail := func(err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := chmodSocket(name); err != nil { // 0600；Windows 上为空操作
		return fail(err)
	}
	if _, err := io.WriteString(tmp, endpoint); err != nil {
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}
