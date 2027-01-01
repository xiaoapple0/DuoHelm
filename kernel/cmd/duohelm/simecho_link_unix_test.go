//go:build !windows

package main

import (
	"os"
	"testing"
)

// linkPluginDir 让 link 指向插件目录 target。
func linkPluginDir(t *testing.T, link, target string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("建立插件目录链接: %v", err)
	}
}
