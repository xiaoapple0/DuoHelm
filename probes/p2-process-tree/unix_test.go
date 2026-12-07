//go:build linux || darwin

package main

import "testing"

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
