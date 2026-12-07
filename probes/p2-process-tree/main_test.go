package main

import (
	"os"
	"testing"
)

// TestMain 让测试二进制自己充当 kernel / plugin / 孙进程 / watchdog：被拉起的子进程带着 P2_ROLE 重入，
// 直接执行角色逻辑；这样测试里不需要启动 `go` 子进程，也不需要额外的编译产物。
func TestMain(m *testing.M) {
	if role := os.Getenv(envRole); role != "" {
		os.Exit(runRole(role))
	}
	os.Exit(m.Run())
}
