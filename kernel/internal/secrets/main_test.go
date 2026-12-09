package secrets

import (
	"os"
	"testing"
)

// TestMain 兼作“假 security 可执行文件”：keyring_security_test.go 把本测试二进制自己当作 /usr/bin/security 运行，
// 这样 macOS 后端的命令构造、退出码映射、超时杀进程等逻辑在任何平台都能离线测试，不触碰真实钥匙串。
func TestMain(m *testing.M) {
	if mode := os.Getenv(fakeSecurityEnv); mode != "" {
		os.Exit(runFakeSecurity(mode))
	}
	os.Exit(m.Run())
}
