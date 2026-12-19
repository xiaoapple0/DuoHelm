package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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

// stubManifest 是探针放进插件目录的“卡片”：没有 .venv 与入口模块，插件启动即进入 failed，不依赖 Python；
// 它在 ListPlugins 里就是一张卡片，用来核对 readonly 看得到插件、却启停不了它。
const stubManifest = `[plugin]
id = "cn.duohelm.probe.stub"
name = "P10 探针占位插件"
version = "0.1.0"
kind = "infrastructure"
tier = 2
contracts = ["duohelm.plugin.v1 ^1.0"]
runtime = "python"
entrypoint = "no_such_module"
requires-python = ">=3.11"

[platform]
native = ["windows", "macos", "linux"]
gateway = false

[permissions]
network = []
secrets = []
config = []
`

// stubPlugin 是占位插件的目录名（ListPlugins 里的 name）。
const stubPlugin = "probe-stub"

// startDaemon 以 env 为环境启动 `duohelm daemon`，日志写 dir/daemon.log。数据目录交给 daemon 自己创建
// （Windows 上它会设置私有 ACL；预先建好的目录会因继承了过宽的 ACL 被拒绝），插件目录里放一个占位插件。
func startDaemon(bin, dir string, env []string) (*daemon, string, error) {
	return startDaemonWith(bin, dir, env, nil, "daemon.log")
}

// startDaemonWith 同 [startDaemon]，另追加 extra 参数（密钥库开关），日志写 dir/logName（同一目录多次启动时各用各的日志名）。
func startDaemonWith(bin, dir string, env, extra []string, logName string) (*daemon, string, error) {
	dataDir := filepath.Join(dir, "data")
	pluginsDir := filepath.Join(dir, "plugins")
	runtimeDir := filepath.Join(dir, "run")
	stubDir := filepath.Join(pluginsDir, stubPlugin)
	for _, d := range []string{stubDir, runtimeDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, "", err
		}
	}
	if err := os.WriteFile(filepath.Join(stubDir, "duohelm.toml"), []byte(stubManifest), 0o600); err != nil {
		return nil, "", err
	}
	logPath := filepath.Join(dir, logName)
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, "", err
	}
	cmd := exec.Command(bin, append([]string{"daemon", "--plugins-dir", pluginsDir, "--runtime-dir", runtimeDir, "--data-dir", dataDir}, extra...)...)
	cmd.Env = env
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

func (d *daemon) exited() bool {
	select {
	case <-d.done:
		return true
	default:
		return false
	}
}

// logTail 返回 daemon 日志的末尾，诊断用（daemon 日志不含配对令牌、Cookie 与口令）。
func (d *daemon) logTail(n int) string {
	b, err := os.ReadFile(d.logPath)
	if err != nil {
		return "（读取日志失败: " + err.Error() + "）"
	}
	return tail(string(b), n)
}

// waitReady 轮询 ready 直到返回 true；daemon 提前退出或超时返回错误。
func (d *daemon) waitReady(ctx context.Context, timeout time.Duration, ready func() bool) error {
	deadline := time.Now().Add(timeout)
	for {
		if d.exited() {
			return fmt.Errorf("daemon 提前退出（%v）；日志：%s", d.waitErr, d.logTail(600))
		}
		if ready() {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon %s 内没有就绪；日志：%s", timeout, d.logTail(600))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// stop 发送 SIGTERM 并等待有序停机，返回退出码。Windows 不能发送 SIGTERM：直接强杀并返回 errNoSigterm，
// 调用方据此记 INFO（“有序停机”在该平台没有被验证），而不是当作失败；超时则强杀并返回错误。
func (d *daemon) stop(timeout time.Duration) (int, error) {
	defer func() { _ = d.log.Close() }()
	if d.exited() {
		return d.exitCode(), errors.New("daemon 在被停止之前已经退出")
	}
	if runtime.GOOS == "windows" {
		_ = d.cmd.Process.Kill()
		<-d.done
		return d.exitCode(), errNoSigterm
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

var errNoSigterm = errors.New("本平台不能向进程发送 SIGTERM，已强杀")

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
