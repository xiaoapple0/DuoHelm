//go:build darwin

package proctree

import "golang.org/x/sys/unix"

// szomb 是 sys/proc.h 里的 SZOMB：进程已退出但尚未被回收。
const szomb = 5

// isZombie 经 sysctl kern.proc.pid 读取进程状态。读取失败按“不是僵尸”处理（偏保守）。
func isZombie(pid int) bool {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return false
	}
	return kp.Proc.P_stat == szomb
}

// groupOnlyZombies 经 sysctl kern.proc.pgrp 列出进程组 pgid 的成员：至少有一个成员且全部是僵尸时返回 true。
// 读取失败或一个成员都没列出（无法判定）返回 false，即偏保守地认为仍有成员。
func groupOnlyZombies(pgid int) bool {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return false
	}
	found := false
	for i := range procs {
		if int(procs[i].Eproc.Pgid) != pgid { // 防御：只看确实属于该进程组的条目
			continue
		}
		if procs[i].Proc.P_stat != szomb {
			return false
		}
		found = true
	}
	return found
}
