package main

import (
	"testing"

	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// linkPluginDir 让 link 指向插件目录 target。Windows 用目录联接：建符号链接需要特权，联接不需要。
func linkPluginDir(t *testing.T, link, target string) {
	t.Helper()
	winacltest.MakeJunction(t, link, target)
}
