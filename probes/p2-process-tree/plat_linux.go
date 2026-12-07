//go:build linux

package main

import (
	"os"
	"strconv"
	"strings"
)

// isZombie 读 /proc/<pid>/stat：第二个字段（括号包起来的进程名）之后的第一个字母是进程状态。
func isZombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return false
	}
	return s[i+2] == 'Z'
}
