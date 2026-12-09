//go:build linux

package secrets

import (
	"context"
	"errors"
	"net"
	"path/filepath"
	"testing"
	"time"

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
