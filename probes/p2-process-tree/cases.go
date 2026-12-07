package main

import "fmt"

// 三类“零残留集合”的简写。
var (
	allThree  = []string{"grandchild", "plugin", "stubborn"} // 插件 + 两个孙进程
	grandOnly = []string{"grandchild", "stubborn"}           // 只剩孙进程（插件已不在）
)

// recommended 是各平台待验证的“选型机制”：Windows 用 Job；POSIX 用方案 A（watchdog）。
func recommended(goos string) string {
	if goos == "windows" {
		return mechJob
	}
	return mechWatchdog
}

// buildCases 生成场景 1–4、6 的用例矩阵（场景 5 由 pythonCases 生成）。
// 带“对照”字样的用例证明测试有能力发现问题：没有机制时必须能看到残留；PASS 表示结果符合预期。
func buildCases(goos string) []testCase {
	if goos == "windows" {
		return windowsCases()
	}
	return posixCases()
}

func posixCases() []testCase {
	var cs []testCase
	mechs := []string{mechNone, mechParentPipe, mechWatchdog}
	// 对不同机制，“期望残留”的集合不同：none 是对照组（残留），其余必须零残留。
	residue := func(mech string, none []string) []string {
		if mech == mechNone {
			return none
		}
		return nil
	}
	for _, m := range mechs {
		chk := []check{
			{file: "plugin.graceful", contains: "shutdown"},
			{file: "kernel.result", contains: "stage=sigkill"},
			{file: "stubborn.signals", contains: "terminated"}, // SIGTERM 送达了，但被忽略
		}
		if m == mechWatchdog {
			chk = append(chk,
				check{file: "watchdog.log", contains: "disarmed"},
				check{file: "watchdog.log", contains: "fire", absent: true}, // 静默退出，不向原 pgid 发信号
				check{file: "kernel.result", contains: "disarm=ok exit=0"})
		}
		cs = append(cs, testCase{id: "S1-graceful/" + m, scenario: 1, title: "正常停用：Shutdown → 超时 → SIGTERM → SIGKILL 整组",
			mech: m, act: actGraceful, wantAlive: nil, checks: chk})
	}
	for _, m := range []string{mechNone, mechWatchdog} {
		cs = append(cs, testCase{id: "S1-hang/" + m, scenario: 1, title: "正常停用：插件不响应 Shutdown，超时后强杀整组",
			mech: m, act: actGraceful, extra: []string{extraHangPlugin},
			checks: []check{
				{file: "kernel.result", contains: "plugin_exited_within_shutdown_wait=false"},
				{file: "kernel.result", contains: "stage=sigkill"},
				{file: "plugin.graceful", contains: "shutdown", absent: true},
			}})
	}
	cs = append(cs, testCase{id: "S1-graceful/watchdog/skip-disarm(对照)", scenario: 1,
		title: "对照：停用时不 disarm 直接关管道，watchdog 会向原 pgid 发 SIGKILL",
		mech:  mechWatchdog, act: actGraceful, extra: []string{extraSkipDisarm},
		checks: []check{{file: "watchdog.log", contains: "fire pgid="}}})
	cs = append(cs, testCase{id: "S1-disarm-observe/watchdog", scenario: 1,
		title: "disarm 后关闭管道：进程组仍存活时 watchdog 静默退出，不向该 pgid 发信号",
		mech:  mechWatchdog, act: actDisarmObserve,
		checks: []check{
			{file: "kernel.result", contains: "disarm=ok exit=0"},
			{file: "kernel.result", contains: "group_alive_after_pipe_closed=true"},
			{file: "watchdog.log", contains: "disarmed"},
			{file: "watchdog.log", contains: "fire", absent: true},
		}})

	for _, m := range mechs {
		for _, act := range []string{actPanic, actExit} {
			cs = append(cs, testCase{id: fmt.Sprintf("S2-%s/%s", act, m), scenario: 2, title: "父进程崩溃（" + act + "）",
				mech: m, act: act, wantAlive: residue(m, allThree)})
		}
		cs = append(cs, testCase{id: "S3-sigkill/" + m, scenario: 3, title: "父进程被 SIGKILL",
			mech: m, act: actWait, kill: "kernel", wantAlive: residue(m, allThree)})
	}
	// 方案 B 的边界：插件先死或先卡住，孙进程无人清理；方案 A 不依赖插件存活。
	for _, m := range mechs {
		want := residue(m, grandOnly)
		if m == mechParentPipe {
			want = grandOnly
		}
		cs = append(cs, testCase{id: "S3b-plugin-killed-first/" + m, scenario: 3, title: "插件先被杀，随后父进程被 SIGKILL",
			mech: m, act: actWait, kill: "plugin-then-kernel", wantAlive: want})
	}
	// 插件卡死（不读 stdin）：方案 B 的监看逻辑住在插件里，因此看不到父进程 EOF；方案 A 的 watchdog 与插件无关。
	for _, m := range mechs {
		want := residue(m, allThree)
		if m == mechParentPipe {
			want = allThree
		}
		cs = append(cs, testCase{id: "S3c-plugin-deaf/" + m, scenario: 3, title: "插件卡死（不读 stdin），随后父进程被 SIGKILL",
			mech: m, act: actWait, extra: []string{extraDeafPlugin}, kill: "kernel", wantAlive: want})
	}
	// 插件被 SIGSTOP：仅记录数据。内核的孤儿进程组规则——进程组变成孤儿且含已停止成员时，系统向全组发 SIGHUP + SIGCONT——
	// 会让这个场景“意外地”被清理，因此它不能作为方案 B 的边界用例，只记录观察到的行为。
	for _, m := range mechs {
		cs = append(cs, testCase{id: "S3e-plugin-sigstop/" + m, scenario: 3, title: "插件被 SIGSTOP 后父进程被 SIGKILL（观察孤儿进程组规则）",
			mech: m, act: actWait, extra: []string{extraLogHup}, kill: "stop-plugin-then-kernel", info: true})
	}
	cs = append(cs, testCase{id: "S3d-leak-write-end/watchdog(对照)", scenario: 3,
		title: "对照：管道写端泄漏给插件，父进程被 SIGKILL 后 EOF 不会到达",
		mech:  mechWatchdog, act: actWait, extra: []string{extraLeakWriteEnd}, kill: "kernel",
		wantAlive: []string{"grandchild", "plugin", "stubborn", "watchdog"}})

	for _, kind := range []string{extraEscapeSetsid, extraEscapeSetpgid} {
		k := kind[len("escape-"):]
		cs = append(cs,
			testCase{id: "S4-" + k + "-sigkill/watchdog", scenario: 4, title: "孙进程 " + k + "() 脱离进程组；父进程被 SIGKILL（方案 A）",
				mech: mechWatchdog, act: actWait, extra: []string{kind}, kill: "kernel", wantAlive: []string{"escaper"},
				checks: []check{{file: "escaper.info", contains: "kind=" + k}}},
			testCase{id: "S4-" + k + "-sigkill/parentpipe", scenario: 4, title: "孙进程 " + k + "() 脱离进程组；父进程被 SIGKILL（方案 B）",
				mech: mechParentPipe, act: actWait, extra: []string{kind}, kill: "kernel", wantAlive: []string{"escaper"},
				checks: []check{{file: "escaper.info", contains: "kind=" + k}}},
			testCase{id: "S4-" + k + "-graceful/watchdog", scenario: 4, title: "孙进程 " + k + "() 脱离进程组；正常停用（SIGTERM/SIGKILL 整组）",
				mech: mechWatchdog, act: actGraceful, extra: []string{kind}, wantAlive: []string{"escaper"},
				checks: []check{{file: "escaper.info", contains: "kind=" + k}}},
		)
	}
	return cs
}

func windowsCases() []testCase {
	var cs []testCase
	mechs := []string{mechNone, mechJob, mechJobLate}
	// Windows 上没有“进程组一并杀”的原生语义：none 与 job-late 是对照组。
	crashWant := map[string][]string{mechNone: allThree, mechJob: nil, mechJobLate: grandOnly}
	for _, m := range []string{mechNone, mechJob} {
		want := []string(nil)
		stage := "stage=job-terminate(active=2)"
		if m == mechNone {
			want = grandOnly
			stage = "stage=none-needed"
		}
		cs = append(cs, testCase{id: "S1-graceful/" + m, scenario: 1, title: "正常停用：Shutdown 消息 → 插件退出 → 整树强杀",
			mech: m, act: actGraceful, wantAlive: want,
			checks: []check{{file: "plugin.graceful", contains: "shutdown"}, {file: "kernel.result", contains: stage}}})
	}
	cs = append(cs, testCase{id: "S1-hang/job", scenario: 1, title: "正常停用：插件不响应 Shutdown，超时后 TerminateJobObject 强杀整树",
		mech: mechJob, act: actGraceful, extra: []string{extraHangPlugin},
		checks: []check{
			{file: "kernel.result", contains: "plugin_exited_within_shutdown_wait=false"},
			{file: "kernel.result", contains: "stage=job-terminate(active=3)"},
		}})
	// CTRL_BREAK_EVENT 兜底：只记录数据，不判定。
	cs = append(cs,
		testCase{id: "S1-ctrl-break/with-console", scenario: 1, title: "CTRL_BREAK_EVENT 兜底：内核有（隐藏）控制台", info: true,
			mech: mechJob, act: actGraceful, extra: []string{extraCtrlBreak}},
		testCase{id: "S1-ctrl-break/no-console", scenario: 1, title: "CTRL_BREAK_EVENT 兜底：内核无控制台（DETACHED_PROCESS，类似桌面外壳拉起的 daemon）", info: true,
			mech: mechJob, act: actGraceful, extra: []string{extraCtrlBreak, extraNoConsole}},
	)
	for _, m := range mechs {
		for _, act := range []string{actPanic, actExit} {
			cs = append(cs, testCase{id: fmt.Sprintf("S2-%s/%s", act, m), scenario: 2, title: "父进程崩溃（" + act + "）",
				mech: m, act: act, wantAlive: crashWant[m]})
		}
		cs = append(cs, testCase{id: "S3-terminateprocess/" + m, scenario: 3, title: "父进程被 TerminateProcess",
			mech: m, act: actWait, kill: "kernel", wantAlive: crashWant[m]})
	}
	for _, m := range []string{mechNone, mechJob} {
		want := []string(nil)
		if m == mechNone {
			want = grandOnly
		}
		cs = append(cs, testCase{id: "S3b-plugin-killed-first/" + m, scenario: 3, title: "插件先被杀，随后父进程被 TerminateProcess",
			mech: m, act: actWait, kill: "plugin-then-kernel", wantAlive: want})
	}

	// 场景 4 在 Windows 上的对应物：孙进程尝试逃出 Job。
	cs = append(cs,
		testCase{id: "S4-win-escape/job", scenario: 4, title: "孙进程尝试 CREATE_BREAKAWAY_FROM_JOB / DETACHED_PROCESS（Job 未设 BREAKAWAY_OK）",
			mech: mechJob, act: actWait, extra: []string{extraWinEscape}, kill: "kernel",
			checks: []check{
				{file: "winescape.result", contains: "breakaway: error"},
				{file: "winescape.result", contains: "detached: ok"},
			}},
		testCase{id: "S4-win-escape/job+BREAKAWAY_OK(对照)", scenario: 4, title: "对照：Job 设了 BREAKAWAY_OK，孙进程可以逃出",
			mech: mechJob, act: actWait, extra: []string{extraWinEscape, extraJobBreakaway}, kill: "kernel", wantAlive: []string{"breakaway"},
			checks: []check{{file: "winescape.result", contains: "breakaway: ok"}}},
	)

	// 场景 6：嵌套 Job。外层 Job 由 harness 创建并把 kernel 放进去（模拟桌面外壳 / CI runner）。
	inJob := check{file: "kernel.env", contains: "in_job=true"}
	cs = append(cs,
		testCase{id: "S6-nested/kill-kernel", scenario: 6, title: "内核已在外层 Job（无 BREAKAWAY_OK）内；其内层 Job 仍能工作，内核被杀后整树清理",
			mech: mechJob, act: actWait, kill: "kernel", outer: &outerSpec{},
			checks: []check{inJob, {file: "kernel.assign", contains: "ok"}}},
		testCase{id: "S6-nested/close-outer+daemon-normal", scenario: 6, title: "外层 Job 被关闭（外壳退出）：普通方式拉起的 daemon 随外层 Job 一起被杀",
			mech: mechJob, act: actWait, extra: []string{extraDaemonNormal}, kill: "close-outer", outer: &outerSpec{},
			checks: []check{inJob, {file: "daemon.result", contains: "ok"}}},
		testCase{id: "S6-nested/daemon-breakaway-denied", scenario: 6, title: "外层 Job 无 BREAKAWAY_OK：daemon 用 CREATE_BREAKAWAY_FROM_JOB 拉起被拒绝",
			mech: mechJob, act: actWait, extra: []string{extraDaemonBreak}, kill: "close-outer", outer: &outerSpec{},
			checks: []check{inJob, {file: "daemon.result", contains: "error"}}},
		testCase{id: "S6-nested/daemon-breakaway-ok", scenario: 6, title: "外层 Job 设 BREAKAWAY_OK：daemon 用 CREATE_BREAKAWAY_FROM_JOB 拉起，外壳退出后存活",
			mech: mechJob, act: actWait, extra: []string{extraDaemonBreak}, kill: "close-outer", outer: &outerSpec{breakawayOK: true},
			wantAlive: []string{"daemon"}, checks: []check{inJob, {file: "daemon.result", contains: "ok"}}},
		testCase{id: "S6-nested/daemon-silent-breakaway", scenario: 6, title: "外层 Job 设 SILENT_BREAKAWAY_OK：daemon 普通方式拉起也不属于外层 Job，外壳退出后存活",
			mech: mechJob, act: actWait, extra: []string{extraDaemonNormal}, kill: "close-outer", outer: &outerSpec{silent: true},
			wantAlive: []string{"daemon"}, checks: []check{{file: "daemon.result", contains: "ok"}}},
	)
	return cs
}
