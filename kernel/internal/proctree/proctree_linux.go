//go:build linux

package proctree

import (
	"os"
	"strconv"
	"strings"
)

// procStat 读取 /proc/<pid>/stat，返回进程状态字母与进程组 ID。
// 格式是 `pid (comm) state ppid pgrp ...`，comm 里可以有空格与括号，所以从最后一个 ')' 之后解析。
func procStat(pid int) (state byte, pgrp int, ok bool) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return 0, 0, false
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	if i < 0 {
		return 0, 0, false
	}
	f := strings.Fields(s[i+1:])
	if len(f) < 3 || len(f[0]) != 1 {
		return 0, 0, false
	}
	pg, err := strconv.Atoi(f[2])
	if err != nil {
		return 0, 0, false
	}
	return f[0][0], pg, true
}

// isZombie：进程已退出但尚未被回收（状态 Z）。读取失败按“不是僵尸”处理（调用方据此判定仍存活，偏保守）。
func isZombie(pid int) bool {
	state, _, ok := procStat(pid)
	return ok && state == 'Z'
}

// groupOnlyZombies 扫描 /proc：进程组 pgid 里至少有一个成员且全部是僵尸时返回 true。
// 一个成员都没扫到（无法判定，例如 /proc 不可读或 hidepid）返回 false，即偏保守地认为仍有成员。
func groupOnlyZombies(pgid int) bool {
	ents, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	found := false
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		state, pg, ok := procStat(pid)
		if !ok || pg != pgid { // 读取失败多半是进程恰好退出
			continue
		}
		if state != 'Z' {
			return false
		}
		found = true
	}
	return found
}
