//go:build windows

package main

import (
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/winjob"
)

func prepShell(*exec.Cmd) {}

func killPID(pid int) { _ = winjob.KillPID(uint32(pid)) }

func (c *checker) platformChecks() {
	in, err := winjob.CurrentProcessInAnyJob()
	c.add("7.1-env", "检查程序自身是否已在宿主 Job 内", info, "%v（err=%v）。对照结论不依赖它：下面的两个对照 Job 由检查程序自己构造", in, err)
	c.jobControl(true)
	c.jobControl(false)
}

// 7.1 验证 3（Windows 特别项）：检查程序自建两个对照 Job（都带 KILL_ON_JOB_CLOSE，一个带、一个不带 BREAKAWAY_OK），
// 以“挂起创建 → 加入 Job → 恢复”的方式把真实外壳放进去；等外壳拉起内核后关闭 Job 句柄，断言内核是否存活。
func (c *checker) jobControl(breakawayOK bool) {
	label := map[bool]string{true: "带 BREAKAWAY_OK", false: "不带 BREAKAWAY_OK"}[breakawayOK]
	id := "7.1-3-breakaway"
	if !breakawayOK {
		id = "7.1-3-nobreakaway"
	}
	name := "Job Object（" + label + "）：关闭 Job 后内核是否存活"
	dir, inst := c.scenarioDir("job-" + map[bool]string{true: "breakaway", false: "nobreakaway"}[breakawayOK])
	job, err := winjob.New(breakawayOK)
	if err != nil {
		c.add(id, name, fail, "%v", err)
		return
	}
	closed := false
	closeJob := func() {
		if !closed {
			closed = true
			_ = job.Close()
		}
	}
	defer closeJob()
	shell, err := job.StartInJob(append([]string{c.shellBin}, c.shellArgs(dir, inst)...), c.childEnv(dir))
	if err != nil {
		c.add(id, name, fail, "把外壳放入 Job 失败: %v", err)
		return
	}
	defer shell.Kill()
	st, err := c.waitDaemon(dir, nil)
	if err != nil {
		c.add(id, name, fail, "%v", err)
		return
	}
	method := eventField(dir, "daemon-spawn", "method")
	inJob, err := job.PIDInJob(uint32(st.PID))
	if err != nil {
		c.add(id, name, fail, "查询内核是否在 Job 内失败: %v", err)
		return
	}
	anyJob, anyErr := winjob.PIDInAnyJob(uint32(st.PID))
	closeJob()
	if !shell.Wait(15_000) {
		c.add(id, name, fail, "关闭 Job 后外壳没有被回收，KILL_ON_JOB_CLOSE 未生效，对照无效")
		return
	}
	time.Sleep(time.Second)
	alive := daemonAlive(st)
	detail := fmt.Sprintf("拉起手段 %s；内核在对照 Job 内=%v；内核在任何 Job 内=%v（err=%v，含宿主外层 Job，脱离对照 Job 不等于脱离所有 Job）；关闭对照 Job 后内核存活=%v", method, inJob, anyJob, anyErr, alive)
	switch {
	case breakawayOK && !inJob && alive && strings.Contains(method, "breakaway") && !strings.Contains(method, "fallback"):
		c.add(id, name, pass, "%s", detail)
	case !breakawayOK && inJob && !alive && strings.Contains(method, "fallback"):
		// 不允许 breakaway 时无法脱离：内核随 Job 回收。如实记录，并作为 Job 确实会回收子进程的对照。
		c.add(id, name, info, "%s。无法脱离，内核随 Job 回收（对照组符合预期）；应对见 README", detail)
	default:
		c.add(id, name, fail, "%s（与预期不符）", detail)
	}
}
