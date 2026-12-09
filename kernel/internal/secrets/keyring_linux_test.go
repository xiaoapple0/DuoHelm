//go:build linux

package secrets

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 这些用例走真实的 Linux 后端代码，但总线地址由环境变量指向沙箱里的假地址 / 假监听，
// 绝不连接真实的会话总线或 Secret Service（DBUS_SESSION_BUS_ADDRESS 优先于任何回退路径）。

func openLinuxWithBus(t *testing.T, addr string, timeout time.Duration) (time.Duration, error) {
	t.Helper()
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", addr)
	start := time.Now()
	_, err := openKeyring(context.Background(), keyringDeps{timeout: timeout, newBackend: newPlatformKeyring})
	return time.Since(start), err
}

// 总线地址指向不存在的 socket：快速返回 ErrUnavailable，而不是等满超时。
func TestLinuxBusUnreachableFailsFast(t *testing.T) {
	sb := testsandbox.New(t)
	el, err := openLinuxWithBus(t, "unix:path="+filepath.Join(sb.Root, "no-bus"), 30*time.Second)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("期望 ErrUnavailable，实际 %v", err)
	}
	if el > 5*time.Second {
		t.Errorf("连不上总线应快速返回，实际耗时 %s", el)
	}
}

func TestLinuxBusAddressGarbage(t *testing.T) {
	testsandbox.New(t)
	if _, err := openLinuxWithBus(t, "this-is-not-an-address", 30*time.Second); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("期望 ErrUnavailable，实际 %v", err)
	}
}

// 总线 socket 能连上但对端永远不回应（认证 / Hello 卡住）：在超时内返回 ErrUnavailable。
func TestLinuxBusHangsTimesOut(t *testing.T) {
	sb := testsandbox.New(t)
	path := filepath.Join(sb.Root, "bus")
	if len(path) > 100 {
		t.Skipf("沙箱路径 %d 字节，超过 unix socket 路径上限，无法构造假总线", len(path))
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { // 接受连接后一直不应答，直到测试结束
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close() //nolint:errcheck // 测试用假对端
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})

	const timeout = 300 * time.Millisecond
	el, err := openLinuxWithBus(t, "unix:path="+path, timeout)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("期望 ErrUnavailable，实际 %v", err)
	}
	if el < timeout/2 || el > 10*time.Second {
		t.Errorf("耗时 %s 不合理（超时 %s）", el, timeout)
	}
}

// "autolaunch:" 按未设置处理（不把它交给 dbus.Dial，也不起 dbus-launch）：回退到 $XDG_RUNTIME_DIR/bus。
// XDG_RUNTIME_DIR 指向沙箱，且它排在 /run/user/<uid>/bus 之前，所以只会找到沙箱里的假 socket，不碰真实总线。
func TestSessionBusAddressTreatsAutolaunchAsUnset(t *testing.T) {
	sb := testsandbox.New(t)
	path := filepath.Join(sb.Root, "bus")
	if len(path) > 100 {
		t.Skipf("沙箱路径 %d 字节，超过 unix socket 路径上限", len(path))
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "autolaunch:")
	t.Setenv("XDG_RUNTIME_DIR", sb.Root)
	got, err := sessionBusAddress()
	if err != nil || got != "unix:path="+path {
		t.Errorf("sessionBusAddress = %q, %v；autolaunch: 应被忽略并回退到 $XDG_RUNTIME_DIR/bus", got, err)
	}
}

func TestSessionBusAddressPrefersEnv(t *testing.T) {
	testsandbox.New(t)
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/bus")
	got, err := sessionBusAddress()
	if err != nil || got != "unix:path=/nonexistent/bus" {
		t.Errorf("sessionBusAddress = %q, %v", got, err)
	}
}

// Prompt 等待的各个分支（awaitCompleted 只依赖信号通道，用普通 channel 即可验证，不需要总线）。
func TestAwaitCompleted(t *testing.T) {
	const prompt = dbus.ObjectPath("/org/freedesktop/secrets/prompt/u1")
	completed := func(path dbus.ObjectPath, dismissed bool) *dbus.Signal {
		return &dbus.Signal{Path: path, Name: ssPrompt + ".Completed", Body: []any{dismissed, dbus.MakeVariant("")}}
	}
	await := func(ctx context.Context, ch chan *dbus.Signal) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- awaitCompleted(ctx, ch, prompt) }()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("awaitCompleted 没有返回")
			return nil
		}
	}

	t.Run("完成", func(t *testing.T) {
		ch := make(chan *dbus.Signal, 4)
		ch <- completed("/other/prompt", false) // 别的 Prompt 的信号被跳过
		ch <- &dbus.Signal{Path: prompt, Name: "org.example.Other"}
		ch <- completed(prompt, false)
		if err := await(context.Background(), ch); err != nil {
			t.Errorf("期望 nil，实际 %v", err)
		}
	})
	t.Run("被取消", func(t *testing.T) {
		ch := make(chan *dbus.Signal, 1)
		ch <- completed(prompt, true)
		if err := await(context.Background(), ch); err == nil {
			t.Error("dismissed 应返回错误")
		}
	})
	// 回归点：连接断开时 godbus 会关闭信号通道，曾经直接解引用 nil 信号而 panic（整个内核进程崩溃）。
	t.Run("通道被关闭", func(t *testing.T) {
		ch := make(chan *dbus.Signal)
		close(ch)
		err := await(context.Background(), ch)
		if err == nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			t.Errorf("通道关闭应返回“连接已断开”类错误，实际 %v", err)
		}
	})
	t.Run("收到 nil 信号", func(t *testing.T) {
		ch := make(chan *dbus.Signal, 1)
		ch <- nil
		if err := await(context.Background(), ch); err == nil {
			t.Error("nil 信号应返回错误，不得 panic")
		}
	})
	t.Run("ctx 已到期且通道同时被关闭", func(t *testing.T) {
		// 本包在 ctx 到期时会关闭连接（通道随之关闭）：两个分支同时就绪，select 随机选，结果都必须是 ctx 错误。
		for i := 0; i < 50; i++ {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			ch := make(chan *dbus.Signal)
			close(ch)
			if err := await(ctx, ch); !errors.Is(err, context.Canceled) {
				t.Fatalf("第 %d 次：期望 context.Canceled，实际 %v", i, err)
			}
		}
	})
	t.Run("ctx 到期", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		if err := await(ctx, make(chan *dbus.Signal)); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("期望 DeadlineExceeded，实际 %v", err)
		}
	})
}
