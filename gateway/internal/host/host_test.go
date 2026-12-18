package host

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
)

const (
	stActive  = gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE
	stFailed  = gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_FAILED
	stStopped = gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_STOPPED
)

func ctxTimeout(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// waitState 在 d 内等 Host 进入 want 状态。
func waitState(t *testing.T, h *Host, want gatewayv1.HostedPluginState, d time.Duration) {
	t.Helper()
	deadline := time.Now().Add(d)
	for {
		st, reason := h.Status()
		if st == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待状态 %v 超时（%v）：当前 %v（%s）", want, d, st, reason)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestStartServesBackendAndStopCleansUp(t *testing.T) {
	f := newFixture(t)
	h, err := Start(context.Background(), f.cfg(modeOK))
	if err != nil {
		t.Fatalf("Start: %v\n日志：\n%s", err, f.logs.String())
	}
	pid := f.markerPID("pid")

	ps := h.Plugins()
	if len(ps) != 1 || ps[0].GetName() != "plugin" || ps[0].GetPluginId() != testPluginID || ps[0].GetPluginVersion() != testPluginVersion || ps[0].GetState() != stActive {
		t.Fatalf("Plugins() = %v", ps)
	}
	conn, err := h.Conn(ctxTimeout(t, 5*time.Second))
	if err != nil {
		t.Fatalf("Conn: %v", err)
	}
	resp, err := echoOnce(ctxTimeout(t, 5*time.Second), conn, "hi")
	if err != nil || resp.GetMessage() != "hi" || int(resp.GetPid()) != pid {
		t.Fatalf("Echo = %v, %v（插件 pid %d）", resp, err, pid)
	}

	if err := h.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	requireDead(t, "插件进程", pid, 10*time.Second)
	requireEmptyDir(t, f.runtime)
	if got := h.Plugins()[0].GetState(); got != stStopped {
		t.Errorf("停止后状态 = %v，期望 Stopped", got)
	}
	if _, err := h.Conn(context.Background()); err == nil {
		t.Error("停止后 Conn 应返回错误")
	}
	if err := h.Stop(); err != nil { // 幂等
		t.Errorf("再次 Stop: %v", err)
	}
	h.Close() // 满足 CLI Backend 接口的无返回值形式，不得 panic
}

func TestStartRejectsWrongHandshake(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want string
	}{
		{modeBadID, "plugin_id 不符"},
		{modeBadVersion, "plugin_version 不符"},
		{modeBadMinor, "大版本不一致"},
		{modeMissContract, "没有报告清单声明的契约 duohelm.echo.v1"},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newFixture(t)
			h, err := Start(context.Background(), f.cfg(tc.mode))
			if err == nil {
				_ = h.Stop()
				t.Fatalf("握手身份 / 契约不符却启动成功")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("错误 = %v，应含 %q", err, tc.want)
			}
			requireDead(t, "握手被拒的插件进程", f.markerPID("pid"), 10*time.Second)
			requireEmptyDir(t, f.runtime)
		})
	}
}

func TestStartFailureModesLeaveNothingBehind(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode string
		mut  func(*Config)
		want string
	}{
		{"启动即崩溃", modeCrashAtStart, nil, "插件进程已退出"},
		// 握手时限从拉起进程时开始计时，而替身插件要先冷启动测试二进制才会写 pid 标记；
		// 时限若短于慢 CI（Windows）的冷启动耗时，宿主会在 pid 写出前就杀掉进程，requireDead 只能空等标记。
		// 5s 既给冷启动留足余量，又不至于让用例拖得过久。
		{"从不就绪（握手超时）", modeNeverReady, func(c *Config) { c.HandshakeTimeout = 5 * time.Second }, "握手超时"},
		{"Token 鉴权失败", modeBadToken, nil, "Token 鉴权失败"},
		{"首次 Health 未就绪", modeFirstNotReady, nil, "首次 Health 未就绪"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			cfg := f.cfg(tc.mode)
			if tc.mut != nil {
				tc.mut(&cfg)
			}
			h, err := Start(context.Background(), cfg)
			if err == nil {
				_ = h.Stop()
				t.Fatal("应启动失败")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("错误 = %v，应含 %q", err, tc.want)
			}
			requireDead(t, "插件进程", f.markerPID("pid"), 10*time.Second)
			requireEmptyDir(t, f.runtime)
		})
	}
}

func TestStartContextCancelled(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if h, err := Start(ctx, f.cfg(modeOK)); err == nil || !errors.Is(err, context.Canceled) {
		if h != nil {
			_ = h.Stop()
		}
		t.Fatalf("已取消的 ctx 应返回 context.Canceled，实际 %v", err)
	}
	requireEmptyDir(t, f.runtime)
}

// 握手失败的错误文本来自插件，可能回显会话 Token：必须脱敏，且日志里的插件输出也不得带出 Token。
func TestStartErrorDoesNotLeakToken(t *testing.T) {
	f := newFixture(t)
	h, err := Start(context.Background(), f.cfg(modeLeakHandshake))
	if err == nil {
		_ = h.Stop()
		t.Fatal("plugin_id 被替换为 Token 时握手应失败")
	}
	tok := f.marker("token", 15*time.Second)
	if strings.Contains(err.Error(), tok) {
		t.Errorf("错误文本带出了会话 Token：%v", err)
	}
	if !strings.Contains(err.Error(), redacted) {
		t.Errorf("错误文本应包含脱敏标记 %s：%v", redacted, err)
	}
	if strings.Contains(f.logs.String(), tok) {
		t.Error("日志带出了会话 Token")
	}
}

func TestChattyPluginOutputIsDrainedAndRedacted(t *testing.T) {
	f := newFixture(t)
	h := f.start(modeChatty)
	f.marker("chatty-done", 30*time.Second) // 插件写完全部输出：若宿主不并发消费两条管道，它会卡死在 stderr 写上
	if err := h.Stop(); err != nil {
		t.Fatal(err)
	}
	tok := f.marker("token", time.Second)
	logs := f.logs.String()
	if strings.Contains(logs, tok) {
		t.Error("插件输出里的会话 Token 没有被脱敏")
	}
	if !strings.Contains(logs, "stdout line") || !strings.Contains(logs, "stderr line") {
		t.Error("插件的 stdout / stderr 都应被转发到日志")
	}
}

func TestPluginCrashMarksFailedAndRejectsConn(t *testing.T) {
	f := newFixture(t)
	h := f.start(modeCrashWhenLive)
	waitState(t, h, stFailed, 15*time.Second)
	if _, err := h.Conn(context.Background()); err == nil {
		t.Error("插件崩溃后 Conn 应返回错误")
	}
	if got := h.Plugins()[0].GetState(); got != stFailed {
		t.Errorf("Plugins 状态 = %v，期望 Failed", got)
	}
	requireDead(t, "崩溃的插件进程", f.markerPID("pid"), 10*time.Second)
	if err := h.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	requireEmptyDir(t, f.runtime)
}

func TestConsecutiveHealthFailuresMarkFailed(t *testing.T) {
	f := newFixture(t)
	h := f.start(modeHealthFail)
	waitState(t, h, stFailed, 15*time.Second)
	_, reason := h.Status()
	if !strings.Contains(reason, "Health 连续 3 次失败") {
		t.Errorf("原因 = %q", reason)
	}
	requireDead(t, "探活失败的插件进程", f.markerPID("pid"), 10*time.Second)
}

// Shutdown RPC 返回成功但进程不退出：Stop 必须在 ShutdownTimeout 后强杀整棵树，而不是挂起。
func TestStopForceKillsWhenShutdownIgnored(t *testing.T) {
	f := newFixture(t)
	cfg := f.cfg(modeHangShutdown)
	cfg.ShutdownTimeout = 300 * time.Millisecond
	h, err := Start(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	pid := f.markerPID("pid")
	start := time.Now()
	if err := h.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("Stop 耗时 %v，不应无限等待", d)
	}
	requireDead(t, "拒绝退出的插件进程", pid, 10*time.Second)
	requireEmptyDir(t, f.runtime)
}

// 插件派生的孙进程必须随整棵进程树一起被回收。
func TestStopReapsGrandchildren(t *testing.T) {
	f := newFixture(t)
	h := f.start(modeGrandchild)
	grand := parsePID(t, f.marker("sleeper-pid", 15*time.Second))
	if !pidAlive(grand) {
		t.Fatalf("孙进程 %d 应在运行", grand)
	}
	if err := h.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	requireDead(t, "孙进程", grand, 10*time.Second)
	requireDead(t, "插件进程", f.markerPID("pid"), 10*time.Second)
}

func TestConfigValidation(t *testing.T) {
	f := newFixture(t)
	for name, mut := range map[string]func(*Config){
		"空 PluginDir": func(c *Config) { c.PluginDir = "" },
		"未知传输":        func(c *Config) { c.Transport = "pipe" },
		"负的握手时限":      func(c *Config) { c.HandshakeTimeout = -1 },
		"负的失败阈值":      func(c *Config) { c.HealthFailureThreshold = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := f.cfg(modeOK)
			mut(&cfg)
			if h, err := Start(context.Background(), cfg); err == nil {
				_ = h.Stop()
				t.Fatal("非法配置应被拒绝")
			}
		})
	}
	if _, err := Start(context.Background(), Config{}); err == nil {
		t.Error("零值配置应被拒绝")
	}
}
