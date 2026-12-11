//go:build windows

package shellcore

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/winjob"
)

// 7.1 验证 3（Windows 特别项）：由测试自己构造两个对照 Job，都设置 KILL_ON_JOB_CLOSE，
// 一个带 BREAKAWAY_OK、一个不带；假外壳以“挂起创建 → 加入 Job → 恢复”的方式整个生命周期都在 Job 内。
// 关闭 Job 句柄后：
//   - 带 BREAKAWAY_OK：外壳用 CREATE_BREAKAWAY_FROM_JOB 拉起的内核不在 Job 里，必须存活；
//   - 不带：breakaway 被系统拒绝（ERROR_ACCESS_DENIED），外壳退回不带标志的拉起，内核仍在 Job 里，随 Job 关闭被回收。
//     后者是对照组：它证明 Job 确实会回收子进程，前者的“存活”因此不是空跑通过。
func TestDaemonJobObjectControls(t *testing.T) {
	inJob, err := winjob.CurrentProcessInAnyJob()
	t.Logf("测试进程自身是否已在宿主 Job 内: %v（err=%v）；对照结论不依赖它", inJob, err)
	for _, tc := range []struct {
		name        string
		breakawayOK bool
	}{
		{"BREAKAWAY_OK", true},
		{"无 BREAKAWAY_OK", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, err := winjob.New(tc.breakawayOK)
			if err != nil {
				t.Fatal(err)
			}
			jobClosed := false
			closeJob := func() {
				if !jobClosed {
					jobClosed = true
					_ = job.Close()
				}
			}
			cfg := testConfig(t) // 其清理（强杀内核）会在 TempDir 删除之前运行
			env := append(os.Environ(), roleEnv+"=shell", "P7_TEST_STATE_DIR="+cfg.StateDir)
			shell, err := job.StartInJob([]string{os.Args[0]}, env)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				closeJob()
				shell.Kill()
			})
			var st apistate.State
			deadline := time.Now().Add(20 * time.Second)
			for {
				if s, err := apistate.Read(cfg.StateDir); err == nil {
					if _, err := Probe(context.Background(), s); err == nil {
						st = s
						break
					}
				}
				if time.Now().After(deadline) {
					t.Fatalf("内核未在 20 秒内就绪；事件: %v", events(t, cfg.StateDir))
				}
				time.Sleep(50 * time.Millisecond)
			}
			var method string
			for _, e := range events(t, cfg.StateDir) {
				if e["event"] == "daemon-spawn" {
					method, _ = e["method"].(string)
				}
			}
			daemonInJob, err := job.PIDInJob(uint32(st.PID))
			if err != nil {
				t.Fatal(err)
			}
			closeJob() // 等价于外壳被 Job 的拥有者回收
			if !shell.Wait(10_000) {
				t.Fatal("关闭 Job 后外壳应被终止，KILL_ON_JOB_CLOSE 未生效，对照无效")
			}
			if tc.breakawayOK {
				if daemonInJob || !strings.Contains(method, "breakaway") || strings.Contains(method, "fallback") {
					t.Fatalf("带 BREAKAWAY_OK 的 Job：内核应脱离 Job（inJob=%v method=%q）", daemonInJob, method)
				}
				time.Sleep(time.Second) // 给“若会被回收就该已经被回收”的窗口
				if _, err := Probe(context.Background(), st); err != nil {
					t.Fatalf("内核应在 Job 关闭后存活: %v", err)
				}
				return
			}
			if !daemonInJob || !strings.Contains(method, "fallback") {
				t.Fatalf("不带 BREAKAWAY_OK 的 Job：breakaway 应被拒绝并退回，内核应留在 Job 内（inJob=%v method=%q）", daemonInJob, method)
			}
			waitRefused(t, st) // 内核随 Job 一起被回收：Job 对照有效
		})
	}
}
