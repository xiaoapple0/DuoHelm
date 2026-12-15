//go:build windows

package proctree

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Job 必须带 KILL_ON_JOB_CLOSE（内核被强杀时靠它清理整树），且不能带 BREAKAWAY_OK / SILENT_BREAKAWAY_OK
// （否则孙进程可以用 CREATE_BREAKAWAY_FROM_JOB 逃出 Job）；插件进程必须确实在这个 Job 里。
func TestJobConfiguration(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeGraceful)

	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	if err := windows.QueryInformationJobObject(p.tree.job, windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil); err != nil {
		t.Fatal(err)
	}
	flags := info.BasicLimitInformation.LimitFlags
	if flags&windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE == 0 {
		t.Errorf("Job 缺少 KILL_ON_JOB_CLOSE：LimitFlags=%#x", flags)
	}
	if flags&(windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK|windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK) != 0 {
		t.Errorf("Job 不得允许脱离：LimitFlags=%#x", flags)
	}

	// 插件及其两个孙进程（它们在插件运行的头几条指令里就被派生）都在 Job 里。
	if n, err := jobActive(p.tree.job); err != nil || n != 3 {
		t.Errorf("Job 里的活动进程数 = %d（err=%v），期望 3（插件 + 两个孙进程）", n, err)
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(p.PID()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var in int32
	r, _, callErr := procIsProcessInJob.Call(uintptr(h), uintptr(p.tree.job), uintptr(unsafe.Pointer(&in)))
	if r == 0 || in == 0 {
		t.Errorf("插件进程不在 Job 里：IsProcessInJob=%d in=%d err=%v", r, in, callErr)
	}
}

var procIsProcessInJob = windows.NewLazySystemDLL("kernel32.dll").NewProc("IsProcessInJob")

// 强杀后仍观察到残留时，Terminate 返回错误且必须保持 Job 句柄打开（仍然武装）：
// 重试时才能再次 TerminateJobObject 并轮询，不能因为句柄已关闭而静默返回 nil；内核退出时 KILL_ON_JOB_CLOSE 仍兜底。
func TestTerminateFailureKeepsJobArmedForRetry(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeHang)

	origActive, origWait := jobActiveFn, jobEmptyWait
	jobActiveFn = func(windows.Handle) (int, error) { return 1, nil } // 模拟 Job 里始终观察到活动进程
	jobEmptyWait = 50 * time.Millisecond
	t.Cleanup(func() { jobActiveFn, jobEmptyWait = origActive, origWait })

	if err := p.Terminate(0); err == nil {
		t.Fatal("仍观察到 Job 里有活动进程时 Terminate 应当返回错误")
	}
	p.tree.mu.Lock()
	open := p.tree.job != 0
	p.tree.mu.Unlock()
	if !open {
		t.Fatal("Terminate 失败后 Job 句柄不应被关闭：关闭后重试会静默返回 nil，掩盖残留")
	}
	select {
	case <-p.tree.releasedCh():
		t.Fatal("Terminate 失败后资源不应被标记为已释放")
	default:
	}

	jobActiveFn = origActive // 残留消失（真实查询），重试应当成功并释放
	if err := p.Terminate(0); err != nil {
		t.Fatalf("重试 Terminate: %v", err)
	}
	f.requireNoResidue("重试 Terminate")
	select {
	case <-p.tree.releasedCh():
	default:
		t.Fatal("重试成功后应当释放资源")
	}
}
