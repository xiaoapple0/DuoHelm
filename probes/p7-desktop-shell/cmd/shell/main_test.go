package main

import (
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolveCloseMode(t *testing.T) {
	for _, ok := range []string{closeHide, closeDestroy} {
		if got, err := resolveCloseMode(ok); err != nil || got != ok {
			t.Errorf("%q 应合法: %q %v", ok, got, err)
		}
	}
	for _, bad := range []string{"", "Destroy", "close", "hide "} {
		if _, err := resolveCloseMode(bad); err == nil {
			t.Errorf("%q 应被拒绝（未知写法一律报错，不静默回退到默认值）", bad)
		}
	}
}

// 默认的 --daemon-bin 必须是外壳同目录下的 mock-daemon（安装包里两者同目录）。
func TestDefaultDaemonBinIsSiblingOfExecutable(t *testing.T) {
	got := defaultDaemonBin()
	want := "mock-daemon"
	if runtime.GOOS == "windows" {
		want += ".exe"
	}
	if filepath.Base(got) != want || !filepath.IsAbs(got) {
		t.Fatalf("默认值应是绝对路径下的 %s: %q", want, got)
	}
}
