package testproc

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// checkStart：Windows 不改写子进程记录的父 PID，必须靠启动时间排除 PID 复用。
const checkStart = true

// startTolerance：CIM 的启动时间只到微秒，GetProcessTimes 到 100 纳秒。
const startTolerance = time.Millisecond

const envMarker = "TESTPROC_MARKER"

// tableScript 只把“命令行是否含标记”传回来。标记经环境变量传入，所以查询进程自己的命令行里没有它。
const tableScript = `$ErrorActionPreference = 'Stop'
try { [Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false } catch {}
$m = $env:` + envMarker + `
Get-CimInstance Win32_Process | ForEach-Object {
  $s = 0
  if ($_.CreationDate) { $s = $_.CreationDate.ToFileTimeUtc() }
  $h = 0
  if ($m -and $_.CommandLine -and $_.CommandLine.Contains($m)) { $h = 1 }
  $n = $_.Name
  if (-not $n) { $n = '?' }
  "$($_.ProcessId) $($_.ParentProcessId) $s $h $n"
}`

func readTable(marker string) ([]Info, error) {
	ctx, cancel := context.WithTimeout(context.Background(), queryTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command", tableScript)
	cmd.Env = append(os.Environ(), envMarker+"="+marker)
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("testproc: 读取进程表失败: %w", errors.Join(ctx.Err(), err))
	}
	return parseWindowsTable(string(out))
}

// osRef 持有进程句柄：之后即使 PID 被复用，句柄仍指向原进程。
type osRef struct{ h windows.Handle }

func (r *osRef) alive() bool {
	ev, err := windows.WaitForSingleObject(r.h, 0)
	return err != nil || ev != windows.WAIT_OBJECT_0 // 等待出错按“仍存活”处理
}

func (r *osRef) kill() {
	if r.alive() {
		_ = windows.TerminateProcess(r.h, 1)
	}
}

func (r *osRef) close() {
	_ = windows.CloseHandle(r.h)
	r.h = 0
}

// openHandle 打开仍在运行的进程并返回它的启动时间。进程退出后只要别处还有句柄，OpenProcess 照样成功，
// 所以必须再看它是否已经结束。
func openHandle(pid int) (windows.Handle, time.Time, error) {
	if pid <= 0 {
		return 0, time.Time{}, fmt.Errorf("testproc: 不能登记 PID %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(pid))
	if errors.Is(err, windows.ERROR_INVALID_PARAMETER) { // PID 不存在
		return 0, time.Time{}, ErrGone
	}
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("testproc: 打开进程 %d: %w", pid, err)
	}
	start, err := runningSince(h)
	if err != nil {
		_ = windows.CloseHandle(h)
		return 0, time.Time{}, err
	}
	return h, start, nil
}

func runningSince(h windows.Handle) (time.Time, error) {
	ev, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return time.Time{}, fmt.Errorf("testproc: 等待进程句柄: %w", err)
	}
	if ev == windows.WAIT_OBJECT_0 {
		return time.Time{}, ErrGone
	}
	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return time.Time{}, fmt.Errorf("testproc: 读取进程启动时间: %w", err)
	}
	return time.Unix(0, created.Nanoseconds()).UTC(), nil
}

// openInfo 登记快照里的一个进程，并核对 PID 上仍是同一个进程。
func openInfo(info Info) (*Ref, error) {
	h, start, err := openHandle(info.PID)
	if err != nil {
		return nil, err
	}
	if d := start.Sub(info.Start); d >= startTolerance || d <= -startTolerance {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("%w: 启动时间 %s", errStale, start.Format(time.RFC3339Nano))
	}
	return &Ref{info: info, os: osRef{h: h}}, nil
}

// Open 登记单个已知 PID 的进程；进程已退出时返回 ErrGone。
func Open(pid int) (*Ref, error) {
	h, start, err := openHandle(pid)
	if err != nil {
		return nil, err
	}
	// 句柄开着，PID 不会被复用，快照里查到的就是这个进程。
	ppid, name, err := snapshotEntry(pid)
	if err != nil {
		// 查不到多半是它恰好退出了
		if _, werr := runningSince(h); errors.Is(werr, ErrGone) {
			err = ErrGone
		}
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return &Ref{info: Info{PID: pid, PPID: ppid, Name: name, Start: start}, os: osRef{h: h}}, nil
}

// snapshotEntry 经 Toolhelp 快照读父 PID 与进程名，不必为单个进程启动 PowerShell。
func snapshotEntry(pid int) (int, string, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0, "", fmt.Errorf("testproc: 进程快照: %w", err)
	}
	defer func() { _ = windows.CloseHandle(snap) }()
	var e windows.ProcessEntry32
	e.Size = uint32(unsafe.Sizeof(e))
	for err = windows.Process32First(snap, &e); err == nil; err = windows.Process32Next(snap, &e) {
		if e.ProcessID == uint32(pid) {
			return int(e.ParentProcessID), windows.UTF16ToString(e.ExeFile[:]), nil
		}
	}
	return 0, "", fmt.Errorf("testproc: 进程快照里没有 %d: %w", pid, err)
}
