package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// daemon 是被探针拉起的 duohelm daemon 进程。
type daemon struct {
	cmd     *exec.Cmd
	log     *os.File
	logPath string
	done    chan struct{} // 进程退出后关闭
	waitErr error         // done 关闭后有效
}

// startDaemon 以当前用户启动 `duohelm daemon --plugins-dir <空目录>`，日志写 logPath；数据目录与会话私有目录都在 dir 之下。
func startDaemon(bin, dir string) (*daemon, string, error) {
	dataDir := filepath.Join(dir, "data")
	pluginsDir := filepath.Join(dir, "plugins")
	runtimeDir := filepath.Join(dir, "run")
	for _, d := range []string{dataDir, pluginsDir, runtimeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, "", err
		}
	}
	logPath := filepath.Join(dir, "daemon.log")
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, "", err
	}
	cmd := exec.Command(bin, "daemon", "--plugins-dir", pluginsDir, "--runtime-dir", runtimeDir, "--data-dir", dataDir)
	cmd.Stdout, cmd.Stderr = lf, lf
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return nil, "", fmt.Errorf("启动 daemon: %w", err)
	}
	d := &daemon{cmd: cmd, log: lf, logPath: logPath, done: make(chan struct{})}
	go func() {
		d.waitErr = cmd.Wait()
		close(d.done)
	}()
	return d, dataDir, nil
}

func (d *daemon) pid() int { return d.cmd.Process.Pid }

func (d *daemon) exited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// logTail 返回 daemon 日志的末尾，诊断用。
func (d *daemon) logTail(n int) string {
	b, err := os.ReadFile(d.logPath)
	if err != nil {
		return "（读取日志失败: " + err.Error() + "）"
	}
	return tail(string(b), n)
}

// waitReady 轮询 ready 直到返回 true；daemon 提前退出或超时返回错误。
func (d *daemon) waitReady(ctx context.Context, timeout time.Duration, ready func() bool) (time.Duration, error) {
	start := time.Now()
	deadline := start.Add(timeout)
	for {
		if d.exited() {
			return 0, fmt.Errorf("daemon 提前退出（%v）；日志：%s", d.waitErr, d.logTail(600))
		}
		if ready() {
			return time.Since(start), nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("daemon %s 内没有就绪；日志：%s", timeout, d.logTail(600))
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// stop 发送 SIGTERM 并等待有序停机。返回退出码（正常退出为 0）；超时则强杀并返回错误。
// 平台不支持发送 SIGTERM（Windows）时直接强杀，并在错误里说明——此时“有序停机”没有被验证。
func (d *daemon) stop(timeout time.Duration) (int, error) {
	defer func() { _ = d.log.Close() }()
	if d.exited() {
		return d.exitCode(), errors.New("daemon 在被停止之前已经退出")
	}
	if err := d.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		_ = d.cmd.Process.Kill()
		<-d.done
		return d.exitCode(), fmt.Errorf("无法发送 SIGTERM（%v），已强杀", err)
	}
	select {
	case <-d.done:
		return d.exitCode(), nil
	case <-time.After(timeout):
		_ = d.cmd.Process.Kill()
		<-d.done
		return d.exitCode(), fmt.Errorf("SIGTERM 后 %s 内没有退出，已强杀", timeout)
	}
}

func (d *daemon) exitCode() int {
	if d.cmd.ProcessState == nil {
		return -1
	}
	return d.cmd.ProcessState.ExitCode()
}

// kill 无条件强杀（清理用，幂等）。
func (d *daemon) kill() {
	if !d.exited() {
		_ = d.cmd.Process.Kill()
		<-d.done
	}
	_ = d.log.Close()
}

var procKB = regexp.MustCompile(`(?m)^(\w+):\s+(\d+)\s+kB\s*$`)

// procStatusKB 从 /proc/<pid>/status 的内容里取出 key（如 VmRSS、VmHWM）的值，单位 kB。
func procStatusKB(status, key string) (int64, error) {
	for _, m := range procKB.FindAllStringSubmatch(status, -1) {
		if m[1] == key {
			return strconv.ParseInt(m[2], 10, 64)
		}
	}
	return 0, fmt.Errorf("status 里没有 %s", key)
}

// sharedObjects 从 /proc/<pid>/maps 的内容里找出映射了的共享库文件（路径含 .so 的绝对路径）。静态链接的 Go 进程应当一个也没有。
func sharedObjects(maps string) []string {
	seen := map[string]bool{}
	var out []string
	for _, ln := range strings.Split(maps, "\n") {
		f := strings.Fields(ln)
		if len(f) < 6 {
			continue
		}
		p := strings.Join(f[5:], " ")
		isSO := strings.HasSuffix(p, ".so") || strings.Contains(p, ".so.")
		if !strings.HasPrefix(p, "/") || !isSO || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}
