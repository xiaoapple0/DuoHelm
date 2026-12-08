//go:build !windows

package main

import (
	"context"
	"os"
	"syscall"
	"testing"
	"time"
)

// 向本进程发送真实的 SIGINT / SIGTERM，确认 notifyShutdown 把它们转成上下文取消。
// Windows 无法向自身进程发送真实信号，那里只能经注入的 ctx 覆盖停机路径（见 daemon_test.go）。
func TestNotifyShutdownCancelsOnRealSignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			ctx, stop := notifyShutdown(context.Background())
			defer stop()
			if err := syscall.Kill(os.Getpid(), sig); err != nil {
				t.Fatalf("发送 %v: %v", sig, err)
			}
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
				t.Fatalf("收到 %v 后 10 秒内上下文仍未取消", sig)
			}
		})
	}
}
