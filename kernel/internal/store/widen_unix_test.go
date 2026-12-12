//go:build !windows

package store

import (
	"os"
	"testing"
)

// widenDir 把测试自建的目录放宽到 0755（组与其他用户可读可进入），构造“已存在但过宽”的数据目录。
func widenDir(t *testing.T, dir string) {
	t.Helper()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}
