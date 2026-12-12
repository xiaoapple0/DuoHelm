//go:build windows

package main

import (
	"testing"

	"github.com/xiaoapple0/duohelm/internal/winacl"
)

// mkPrivateDir 新建仅本人可访问的目录：受保护的私有 DACL（当前用户与 SYSTEM，对子对象可继承），目录里随后创建的文件继承它。
// 不能依赖 t.TempDir() 自带的 ACL——它继承自宿主的 %TEMP%，可能带 Users 等过宽的 ACE，会被口令文件校验拒绝。
func mkPrivateDir(t testing.TB, path string) {
	t.Helper()
	if err := winacl.SetPrivateDir(path); err != nil {
		t.Fatal(err)
	}
}
