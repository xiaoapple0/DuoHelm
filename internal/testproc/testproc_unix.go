//go:build !windows

package testproc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// checkStart：父进程退出后内核立即改写子进程的父 PID，不会留下过期关系；ps 的启动时间只有秒级精度，只用于诊断。
const checkStart = false

func ps(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C")
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("testproc: 读取进程表失败: %w", errors.Join(ctx.Err(), err))
	}
	return string(out), nil
}

// query 读取 selector 选中的进程。进程名与命令行都可能含空格，分两次读取后按 PID 合并。
func query(marker string, selector ...string) ([]Info, error) {
	out, err := ps(append(selector, "-ww", "-o", "pid=", "-o", "ppid=", "-o", "stat=", "-o", "lstart=", "-o", "command=")...)
	if err != nil {
		return nil, err
	}
	table, err := parsePosixTable(out, marker)
	if err != nil {
		return nil, err
	}
	out, err = ps(append(selector, "-ww", "-o", "pid=", "-o", "ucomm=")...)
	if err != nil {
		return nil, err
	}
	names, err := parsePosixNames(out)
	if err != nil {
		return nil, err
	}
	for i := range table {
		table[i].Name = names[table[i].PID]
	}
	return table, nil
}

func readTable(marker string) ([]Info, error) { return query(marker, "-A") }

// osRef 按 PID 判断。一旦观察到进程已退出就永久记住：之后 PID 可能被复用，不得再向它发信号。
type osRef struct {
	pid  int
	gone bool
}

func (r *osRef) alive() bool {
	if !r.gone && exited(r.pid) {
		r.gone = true
	}
	return !r.gone
}

// exited：进程不存在，或是僵尸（已退出、等待被回收）。读不到状态时按“未退出”处理。
func exited(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return true
	}
	stat, err := ps("-o", "stat=", "-p", strconv.Itoa(pid))
	return err == nil && strings.HasPrefix(strings.TrimSpace(stat), "Z")
}

func (r *osRef) kill() {
	if r.alive() {
		_ = syscall.Kill(r.pid, syscall.SIGKILL)
	}
}

func (r *osRef) close() {}

// openInfo 登记快照里的一个进程；快照之后已退出则返回 ErrGone。
func openInfo(info Info) (*Ref, error) {
	if info.PID <= 1 { // kill(0, 0) 与 kill(1, 0) 不能当成“被测进程存活”
		return nil, fmt.Errorf("testproc: 不能登记 PID %d", info.PID)
	}
	if exited(info.PID) {
		return nil, ErrGone
	}
	return &Ref{info: info, os: osRef{pid: info.PID}}, nil
}

// Open 登记单个已知 PID 的进程；进程已退出时返回 ErrGone。
func Open(pid int) (*Ref, error) {
	if pid <= 1 {
		return nil, fmt.Errorf("testproc: 不能登记 PID %d", pid)
	}
	if exited(pid) {
		return nil, ErrGone
	}
	table, err := query("", "-p", strconv.Itoa(pid))
	if err != nil || len(table) != 1 {
		// ps 查不到指定的进程时以非零状态退出
		if exited(pid) {
			return nil, ErrGone
		}
		return nil, fmt.Errorf("testproc: 查询进程 %d 失败（%d 条记录）: %w", pid, len(table), err)
	}
	return openInfo(table[0])
}
