//go:build windows

package main

import "github.com/xiaoapple0/duohelm/internal/winacl"

// mkPrivateDir 新建仅本人可访问的目录（受保护的私有 DACL，对子对象可继承）。不能依赖 %TEMP% 自带的 ACL：
// 它可能带 Users 等过宽的 ACE，会被口令文件校验拒绝。
func mkPrivateDir(path string) error { return winacl.SetPrivateDir(path) }
