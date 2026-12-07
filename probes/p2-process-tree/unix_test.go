//go:build linux || darwin

package main

import (
	"syscall"
	"testing"
)

func TestParseArm(t *testing.T) {
	if v, err := parseArm("A4242"); err != nil || v != 4242 {
		t.Fatalf("v=%d err=%v", v, err)
	}
	// pgid ≤ 1 绝不能武装：kill(-1, SIGKILL) 会杀死当前用户的所有进程，0 是调用者自己的组。
	for _, bad := range []string{"A1", "A0", "A-1", "A-4242", "A", "Axyz", "A 12", ""} {
		if v, err := parseArm(bad); err == nil {
			t.Errorf("%q 应被拒绝，却解析出 %d", bad, v)
		}
	}
}

// pid ≤ 1 的进程引用绝不能向外发信号：kill(0, SIGKILL) 会杀死 harness 自己所在的整个进程组，kill(-1, ...) 影响全部进程。
// 这里用记录器替换 sendSignal，真实发信号的后果过于严重，不能靠真发来测。
func TestProcRefNeverSignalsInvalidPID(t *testing.T) {
	var sent []int
	old := sendSignal
	sendSignal = func(pid int, _ syscall.Signal) error { sent = append(sent, pid); return nil }
	defer func() { sendSignal = old }()

	for _, pid := range []int{0, 1, -1, -4242} {
		r := procRef{pid: pid}
		r.kill()
		r.stop()
		if r.alive() {
			t.Errorf("pid=%d 不应被判为存活", pid)
		}
	}
	if len(sent) != 0 {
		t.Fatalf("无效 pid 不得发信号，实际发给了：%v", sent)
	}
	r := procRef{pid: 4242}
	r.kill()
	r.stop()
	if len(sent) != 2 || sent[0] != 4242 || sent[1] != 4242 {
		t.Fatalf("有效 pid 应各发一次信号，实际：%v", sent)
	}
}
