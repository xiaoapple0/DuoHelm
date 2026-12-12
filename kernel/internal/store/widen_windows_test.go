//go:build windows

package store

import (
	"testing"

	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// widenDir 给测试自建的目录追加 Users 允许 ACE，构造“已存在但过宽”的数据目录。
func widenDir(t *testing.T, dir string) { winacltest.GrantUsers(t, dir) }
