package main

import (
	"fmt"
	"time"
)

func (c *checker) runAll() {
	c.singleInstance()
	c.normalExit()
	c.hardKillAndReopen()
	c.platformChecks()
}

// 7.1 验证 1：外壳单实例生效——第二次启动时激活已运行的外壳并退出自己。
func (c *checker) singleInstance() {
	const id, name = "7.1-1", "单实例：第二次启动把请求转交给已运行的外壳并以专用退出码退出"
	dir, inst := c.scenarioDir("single-instance")
	a, err := c.startShell(dir, inst)
	if err != nil {
		c.add(id, name, fail, "启动外壳失败: %v", err)
		return
	}
	st, err := c.waitDaemon(dir, a)
	if err != nil {
		c.add(id, name, fail, "%v", err)
		return
	}
	b, err := c.startShell(dir, inst)
	if err != nil {
		c.add(id, name, fail, "启动第二个外壳失败: %v", err)
		return
	}
	exited := b.waitExit(exitTimeout)
	notified := waitEvent(dir, "second-instance", 1, 15*time.Second)
	spawns := eventCount(dir, "daemon-spawn")
	detail := fmt.Sprintf("第二个实例退出=%v 退出码=%d；第一个实例收到转交事件=%v；第一个实例仍在运行=%v；daemon-spawn 共 %d 次", exited, b.exitCode(), notified, a.alive(), spawns)
	if exited && b.exitCode() == 3 && notified && a.alive() && spawns == 1 && daemonAlive(st) {
		c.add(id, name, pass, "%s", detail)
	} else {
		c.add(id, name, fail, "%s", detail)
	}
}

// 7.1 验证 2（外壳正常退出）：外壳用 --quit-after 自行正常退出，内核继续运行。
func (c *checker) normalExit() {
	const id, name = "7.1-2a", "外壳正常退出后内核继续运行"
	dir, inst := c.scenarioDir("normal-exit")
	sh, err := c.startShell(dir, inst, "--quit-after", "4s")
	if err != nil {
		c.add(id, name, fail, "启动外壳失败: %v", err)
		return
	}
	st, err := c.waitDaemon(dir, sh)
	if err != nil {
		c.add(id, name, fail, "%v", err)
		return
	}
	exited := sh.waitExit(exitTimeout)
	time.Sleep(time.Second)
	alive := daemonAlive(st)
	detail := fmt.Sprintf("外壳已退出=%v 退出码=%d；内核存活=%v", exited, sh.exitCode(), alive)
	if exited && sh.exitCode() == 0 && alive {
		c.add(id, name, pass, "%s", detail)
	} else {
		c.add(id, name, fail, "%s", detail)
	}
}

// 7.1 验证 2（强杀）与 5：外壳被强杀（POSIX SIGKILL；Windows TerminateProcess，与 taskkill /F 同效）后内核继续运行；
// 重新打开外壳连回同一个内核且不重复拉起；内核被强杀、状态文件残留时，外壳识别并重新拉起。
func (c *checker) hardKillAndReopen() {
	dir, inst := c.scenarioDir("kill-reopen")
	sh, err := c.startShell(dir, inst)
	if err != nil {
		c.add("7.1-2b", "外壳被强杀后内核继续运行", fail, "启动外壳失败: %v", err)
		return
	}
	st, err := c.waitDaemon(dir, sh)
	if err != nil {
		c.add("7.1-2b", "外壳被强杀后内核继续运行", fail, "%v", err)
		return
	}
	_ = sh.cmd.Process.Kill()
	exited := sh.waitExit(exitTimeout)
	time.Sleep(time.Second)
	alive := daemonAlive(st)
	detail := fmt.Sprintf("外壳已被终止=%v；内核 pid=%d 存活=%v", exited, st.PID, alive)
	if exited && alive {
		c.add("7.1-2b", "外壳被强杀后内核继续运行", pass, "%s", detail)
	} else {
		c.add("7.1-2b", "外壳被强杀后内核继续运行", fail, "%s", detail)
		return
	}

	const reuseID, reuseName = "7.1-5a", "重新打开外壳连回已在运行的内核，不重复拉起"
	sh2, err := c.startShell(dir, inst)
	if err != nil {
		c.add(reuseID, reuseName, fail, "启动外壳失败: %v", err)
		return
	}
	reused := waitEvent(dir, "daemon-reuse", 1, readyTimeout)
	st2, err := c.waitDaemon(dir, sh2)
	spawns := eventCount(dir, "daemon-spawn")
	if err == nil && reused && st2 == st && spawns == 1 {
		c.add(reuseID, reuseName, pass, "复用 pid=%d epoch=%d；daemon-spawn 共 %d 次", st2.PID, st2.Epoch, spawns)
	} else {
		c.add(reuseID, reuseName, fail, "reuse 事件=%v 状态未变=%v daemon-spawn 共 %d 次 err=%v", reused, st2 == st, spawns, err)
		return
	}
	_ = sh2.cmd.Process.Kill()
	sh2.waitExit(exitTimeout)

	const staleID, staleName = "7.1-5b", "状态文件残留（内核已被强杀）时，外壳识别并重新拉起"
	killPID(st.PID)
	deadline := time.Now().Add(15 * time.Second)
	for daemonAlive(st) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if daemonAlive(st) {
		c.add(staleID, staleName, fail, "无法终止内核，测试前提不成立")
		return
	}
	sh3, err := c.startShell(dir, inst)
	if err != nil {
		c.add(staleID, staleName, fail, "启动外壳失败: %v", err)
		return
	}
	st3, err := c.waitDaemon(dir, sh3)
	stale := eventCount(dir, "stale-state")
	if err == nil && stale == 1 && st3.Epoch != st.Epoch && st3.PID != st.PID && eventCount(dir, "daemon-spawn") == 2 {
		c.add(staleID, staleName, pass, "旧 epoch=%d pid=%d → 新 epoch=%d pid=%d；拉起手段 %s", st.Epoch, st.PID, st3.Epoch, st3.PID, eventField(dir, "daemon-spawn", "method"))
	} else {
		c.add(staleID, staleName, fail, "stale-state 事件 %d 次；新 epoch=%d pid=%d；err=%v", stale, st3.Epoch, st3.PID, err)
	}
}
