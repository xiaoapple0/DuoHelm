//go:build windows

package proctree

import (
	"context"
	"fmt"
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
	if err := queryJobInfo(p.tree.job, windows.JobObjectExtendedLimitInformation, &info); err != nil {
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

// 栈增长不得让 Job 信息的读写落到旧栈上（Issue #175）：在新 goroutine 里逐层加深调用栈，使某些深度恰好在进入 x/sys/windows 的
// 封装时触发栈增长。每个深度的每种操作各用一个新 goroutine，因为同一次增长在一个 goroutine 里只发生一次。
func TestJobInfoSurvivesStackGrowth(t *testing.T) {
	f := newFixture(t)
	p, _ := f.startPlugin(context.Background(), modeGraceful)

	const depths = 1500 // 覆盖多次栈翻倍
	var flagsBad, activeBad, newTreeBad []string
	record := func(dst *[]string, depth int, got any, err error) {
		*dst = append(*dst, fmt.Sprintf("深度 %d：%v（err=%v）", depth, got, err))
	}
	limitFlags := func(job windows.Handle) (uint32, error) {
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		err := queryJobInfo(job, windows.JobObjectExtendedLimitInformation, &info)
		return info.BasicLimitInformation.LimitFlags, err
	}
	for d := range depths {
		atStackDepth(d, func() {
			if got, err := limitFlags(p.tree.job); err != nil || got != windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE {
				record(&flagsBad, d, got, err)
			}
		})
		atStackDepth(d, func() {
			if got, err := jobActive(p.tree.job); err != nil || got != 3 {
				record(&activeBad, d, got, err)
			}
		})
		atStackDepth(d, func() {
			tr, err := newTree()
			if err != nil {
				record(&newTreeBad, d, nil, err)
				return
			}
			defer tr.abort()
			if got, err := limitFlags(tr.job); err != nil || got != windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE {
				record(&newTreeBad, d, got, err)
			}
		})
	}
	for what, bad := range map[string][]string{
		"查询 LimitFlags（期望 0x2000）": flagsBad, "jobActive（期望 3）": activeBad, "newTree 设置的 LimitFlags（期望 0x2000）": newTreeBad,
	} {
		if len(bad) > 0 {
			t.Errorf("%s 在 %d 个栈深度出错，首个为 %s", what, len(bad), bad[0])
		}
	}
}

// atStackDepth 在新 goroutine 里递归 depth 层后调用 fn，并等它返回。
func atStackDepth(depth int, fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		descend(depth, fn)
	}()
	<-done
}

//go:noinline
func descend(depth int, fn func()) byte {
	var pad [64]byte // 撑大栈帧
	pad[depth%len(pad)] = 1
	if depth == 0 {
		fn()
		return pad[0]
	}
	return pad[0] + descend(depth-1, fn)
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
