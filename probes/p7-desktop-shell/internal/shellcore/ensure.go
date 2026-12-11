package shellcore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

// Config 是 EnsureDaemon 的参数。
type Config struct {
	StateDir   string        // --state-dir：api.json、日志与事件日志所在目录
	DaemonBin  string        // --daemon-bin：要拉起的 mock-daemon
	DaemonArgs []string      // 放在 --state-dir 之前的额外参数（测试里用来让测试二进制扮演 daemon；外壳不设）
	Env        []string      // 追加到子进程环境的变量
	Ready      time.Duration // 等待新状态文件出现并可连接的时限，默认 15 秒
	Log        *EventLog
}

// Result 描述 EnsureDaemon 最终连上的内核。
type Result struct {
	State   apistate.State
	Spawned bool   // 本次由外壳拉起
	Reused  bool   // 复用了已在运行的内核
	Stale   bool   // 发现过残留的状态文件（内核已不存在）
	Method  string // Spawned 时使用的脱离手段
}

type detachMethod struct {
	name  string
	apply func(*exec.Cmd)
}

// EnsureDaemon 保证有一个可连接的模拟内核：状态文件指向的内核可连接就复用；
// 没有状态文件、或状态文件指向的端口已拒绝连接（内核已死、文件残留）就以脱离外壳生命周期的方式拉起新的。
// 其他任何失败（超时、非 200、响应不合规）都是“状态未知”，返回错误而不是拉起第二个内核。
func EnsureDaemon(ctx context.Context, cfg Config) (Result, error) {
	var res Result
	st, err := apistate.Read(cfg.StateDir)
	switch {
	case err == nil:
		if _, perr := Probe(ctx, st); perr == nil {
			cfg.Log.Emit("daemon-reuse", map[string]any{"daemon_pid": st.PID, "epoch": st.Epoch})
			return Result{State: st, Reused: true}, nil
		} else if errors.Is(perr, ErrRefused) {
			res.Stale = true
			cfg.Log.Emit("stale-state", map[string]any{"daemon_pid": st.PID, "epoch": st.Epoch})
		} else {
			cfg.Log.Emit("daemon-unknown", map[string]any{"daemon_pid": st.PID, "epoch": st.Epoch, "error": perr.Error()})
			return res, fmt.Errorf("内核状态未知（不拉起第二个）: %w", perr)
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		// 状态文件损坏：按“未知”处理，覆盖前先备份移走，不当成“没有内核”直接丢弃。
		backup := apistate.Path(cfg.StateDir) + fmt.Sprintf(".corrupt-%d", time.Now().UnixNano())
		if rerr := os.Rename(apistate.Path(cfg.StateDir), backup); rerr != nil {
			return res, fmt.Errorf("状态文件损坏且无法备份移走: %w（%v）", rerr, err)
		}
		cfg.Log.Emit("state-corrupt", map[string]any{"error": err.Error(), "backup": filepath.Base(backup)})
	}
	method, done, err := spawn(cfg)
	if err != nil {
		return res, err
	}
	res.Spawned, res.Method = true, method
	ready := cfg.Ready
	if ready <= 0 {
		ready = 15 * time.Second
	}
	deadline := time.Now().Add(ready)
	for {
		if ns, rerr := apistate.Read(cfg.StateDir); rerr == nil {
			if _, perr := Probe(ctx, ns); perr == nil {
				res.State = ns
				cfg.Log.Emit("daemon-ready", map[string]any{"daemon_pid": ns.PID, "epoch": ns.Epoch, "method": method})
				return res, nil
			}
		}
		select {
		case werr := <-done:
			return res, fmt.Errorf("拉起的内核在就绪前退出: %v", werr)
		case <-ctx.Done():
			return res, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			return res, fmt.Errorf("等待内核就绪超时（%s）", ready)
		}
	}
}

// spawn 依次尝试各脱离手段拉起子进程；Wait 在后台回收子进程（外壳存活期间内核先退出也不留僵尸）。
// 返回实际使用的手段和子进程退出通知。
func spawn(cfg Config) (string, <-chan error, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return "", nil, err
	}
	logf, err := os.OpenFile(filepath.Join(cfg.StateDir, "mock-daemon.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = logf.Close() }() // 子进程已继承自己的句柄，父进程这份可以关
	var lastErr error
	for _, m := range detachMethods() {
		cmd := exec.Command(cfg.DaemonBin, append(append([]string{}, cfg.DaemonArgs...), "--state-dir", cfg.StateDir)...)
		cmd.Env = append(os.Environ(), cfg.Env...)
		cmd.Stdout, cmd.Stderr = logf, logf // Stdin 为 nil：子进程读到的是空设备
		m.apply(cmd)
		if err := cmd.Start(); err != nil {
			lastErr = err
			cfg.Log.Emit("spawn-failed", map[string]any{"method": m.name, "error": err.Error(), "breakaway_denied": isBreakawayDenied(err)})
			if isBreakawayDenied(err) {
				continue // 当前 Job 不允许 breakaway：换下一种手段
			}
			return "", nil, err
		}
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		cfg.Log.Emit("daemon-spawn", map[string]any{"daemon_pid": cmd.Process.Pid, "method": m.name})
		return m.name, done, nil
	}
	return "", nil, fmt.Errorf("所有脱离手段都失败: %w", lastErr)
}
