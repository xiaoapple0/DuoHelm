package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 场景 1–3 的宽限：触发（停用完成 / 崩溃 / 强杀）后 2 秒内，被跟踪的进程必须全部退出。
const graceAfterTrigger = 2 * time.Second

// outerSpec 描述场景 6 里 harness 创建的“外层 Job”（模拟桌面外壳 / CI runner 已把内核放进 Job）。
type outerSpec struct{ breakawayOK, silent bool }

// check 是对用例工作目录里某个文件内容的断言。
type check struct {
	file, contains string
	absent         bool // true：文件内容不得包含 contains
}

type testCase struct {
	id        string
	scenario  int
	title     string
	mech, act string
	extra     []string
	kill      string // ""（内核自行结束）/ kernel / plugin-then-kernel / stop-plugin-then-kernel / close-outer
	outer     *outerSpec
	wantAlive []string // 宽限后应当仍存活的名字；空表示零残留
	checks    []check
	info      bool // true：只记录数据，不判定通过/失败

	// 场景 5：用外部命令（python / uv run）代替内置插件。
	plugin    []string
	pluginDir string
	env       []string
}

type caseResult struct {
	tc       testCase
	alive    []string
	verdict  string // PASS / FAIL / INFO
	failures []string
	notes    []string
	chain    string
	elapsed  time.Duration
}

// 要抄进报告的数据文件，按顺序。
var dataFiles = []string{
	"kernel.env", "kernel.assign", "kernel.result", "plugin.graceful", "plugin.signals", "plugin.parent-eof",
	"stubborn.signals", "watchdog.log", "escaper.info", "winescape.result", "daemon.result", "py.info", "py.signals", "plugin.errors",
}

// diffSets 返回 want 里缺失的名字与 got 里多出的名字。
func diffSets(want, got []string) (missing, unexpected []string) {
	w, g := map[string]bool{}, map[string]bool{}
	for _, n := range want {
		w[n] = true
	}
	for _, n := range got {
		g[n] = true
		if !w[n] {
			unexpected = append(unexpected, n)
		}
	}
	for _, n := range want {
		if !g[n] {
			missing = append(missing, n)
		}
	}
	sort.Strings(missing)
	sort.Strings(unexpected)
	return
}

// evalChecks 返回未满足的断言描述。文件读不到视为空内容（要求包含的断言会失败，要求不含的断言通过）。
func evalChecks(dir string, checks []check) []string {
	var bad []string
	for _, c := range checks {
		has := strings.Contains(readText(dir, c.file), c.contains)
		switch {
		case c.absent && has:
			bad = append(bad, fmt.Sprintf("%s 不应包含 %q，实际内容：%q", c.file, c.contains, oneLine(readText(dir, c.file))))
		case !c.absent && !has:
			bad = append(bad, fmt.Sprintf("%s 应包含 %q，实际内容：%q", c.file, c.contains, oneLine(readText(dir, c.file))))
		}
	}
	return bad
}

func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.ReplaceAll(s, "\n", "; ")), " ")
}

func loadRefs(dir string) map[string]procRef {
	refs := map[string]procRef{}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		name, ok := strings.CutSuffix(e.Name(), ".pid")
		if !ok {
			continue
		}
		pid, ok := readPID(dir, name)
		if !ok {
			continue
		}
		r, _ := openRef(pid) // 打开失败（进程已不在）时 alive() 为 false
		refs[name] = r
	}
	return refs
}

func aliveNames(refs map[string]procRef) []string {
	var out []string
	for n, r := range refs {
		if r.alive() {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// runCase 在独立目录里跑一个用例：启动 kernel，等就绪，触发，宽限 2 秒后检查残留，最后无条件清理。
func runCase(self, root string, tc testCase) (res caseResult) {
	start := time.Now()
	res.tc = tc
	defer func() { res.elapsed = time.Since(start) }()
	fail := func(format string, a ...any) {
		res.failures = append(res.failures, fmt.Sprintf(format, a...))
	}

	dir, err := os.MkdirTemp(root, "case-")
	if err != nil {
		fail("创建用例目录失败：%v", err)
		res.verdict = "FAIL"
		return
	}
	extra := strings.Join(tc.extra, ",")
	kv := []string{envMech + "=" + tc.mech, envAct + "=" + tc.act, envExt + "=" + extra}
	if len(tc.plugin) > 0 {
		kv = append(kv, envPlugin+"="+jsonArray(tc.plugin), envPluginDir+"="+tc.pluginDir)
	}
	cmd := exec.Command(self)
	cmd.Env = append(roleEnv("kernel", dir, kv...), tc.env...)
	errf, _ := os.Create(filepath.Join(dir, "kernel.stderr"))
	if errf != nil {
		cmd.Stderr = errf
		defer func() { _ = errf.Close() }()
	}

	var outer *outerJob
	if tc.outer != nil {
		if outer, err = newOuterJob(tc.outer.breakawayOK, tc.outer.silent); err != nil {
			fail("创建外层 Job 失败：%v", err)
			res.verdict = "FAIL"
			return
		}
		defer outer.close()
	}
	if err := startKernel(cmd, extra, outer); err != nil {
		fail("启动 kernel 失败：%v", err)
		res.verdict = "FAIL"
		return
	}
	kernelDone := make(chan struct{})
	go func() { _ = cmd.Wait(); close(kernelDone) }()

	refs := map[string]procRef{}
	defer func() { // 无条件清理：杀掉所有仍存活的已登记进程（含刻意脱离进程组的孙进程），再关闭句柄
		select {
		case <-kernelDone:
		default:
			killProcess(cmd.Process)
			select { // 等 cmd.Wait 协程退出，避免它在本函数返回后仍持有 kernel.stderr 等句柄
			case <-kernelDone:
			case <-time.After(5 * time.Second):
				res.notes = append(res.notes, "kernel 在被强杀 5 秒后仍未退出")
			}
		}
		// refs 可能还是空的（kernel 没能就绪就提前返回）：reapRegistered 会按目录里已写出的 .pid 补登记再清理。
		if left := reapRegistered(dir, refs); len(left) > 0 {
			res.notes = append(res.notes, "清理后仍存活："+strings.Join(left, ","))
		}
		for _, r := range refs {
			r.close()
		}
	}()

	if !waitFile(dir, "kernel.ready", 20*time.Second) {
		fail("kernel 未在 20 秒内就绪；kernel.result=%q kernel.stderr=%q", oneLine(readText(dir, "kernel.result")), oneLine(readText(dir, "kernel.stderr")))
		res.verdict = "FAIL"
		collectNotes(dir, &res)
		return
	}
	refs = loadRefs(dir)
	if tc.scenario == 5 {
		res.chain = describeChain(dir, refs)
	}
	appendLine(dir, "go", "ok")

	if tc.act == actDirectTerm || tc.act == actDirectKill {
		if !waitFile(dir, "kernel.direct-done", 15*time.Second) {
			fail("kernel 未完成对直接子进程的操作")
		}
		res.notes = append(res.notes, "直接子进程被操作后 1 秒仍存活："+nameList(aliveNames(withoutName(refs, "kernel"))))
	}

	switch tc.kill {
	case "kernel", "close-outer":
		if tc.kill == "kernel" {
			killProcess(cmd.Process)
		} else {
			outer.close()
		}
	case "plugin-then-kernel", "stop-plugin-then-kernel":
		if pr, perr := pluginRef(refs); perr != nil {
			fail("%v", perr)
		} else if tc.kill == "plugin-then-kernel" {
			pr.kill()
		} else {
			pr.stop()
		}
		time.Sleep(300 * time.Millisecond)
		killProcess(cmd.Process)
	}

	select {
	case <-kernelDone:
	case <-time.After(20 * time.Second):
		fail("kernel 未在 20 秒内退出")
	}

	// 宽限窗口：被跟踪的进程是否在 2 秒内全部退出（期望有残留的用例则等满窗口再取最终集合）。
	deadline := time.Now().Add(graceAfterTrigger)
	for {
		res.alive = aliveNames(refs)
		if len(res.alive) == 0 && len(tc.wantAlive) == 0 {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	if !tc.info {
		missing, unexpected := diffSets(tc.wantAlive, res.alive)
		if len(unexpected) > 0 {
			fail("2 秒后仍有预期之外的残留进程：%s", strings.Join(unexpected, ","))
		}
		if len(missing) > 0 {
			fail("预期仍存活（记录边界/对照）但已退出：%s", strings.Join(missing, ","))
		}
		res.failures = append(res.failures, evalChecks(dir, tc.checks)...)
	}
	collectNotes(dir, &res)
	switch {
	case tc.info:
		res.verdict = "INFO"
	case len(res.failures) > 0:
		res.verdict = "FAIL"
	default:
		res.verdict = "PASS"
	}
	return
}

// pluginRef 取已登记的插件引用。登记缺失（plugin.pid 没写出或读不到）时返回错误，
// 绝不能退化成零值引用：POSIX 上 kill(0, ...) 会向 harness 自己所在的进程组发信号。
func pluginRef(refs map[string]procRef) (procRef, error) {
	r, ok := refs["plugin"]
	if !ok || !validPID(r.pid) {
		return procRef{}, fmt.Errorf("plugin 未登记（没有有效的 plugin.pid），拒绝对零值进程引用发信号")
	}
	return r, nil
}

func withoutName(refs map[string]procRef, name string) map[string]procRef {
	out := map[string]procRef{}
	for n, r := range refs {
		if n != name {
			out[n] = r
		}
	}
	return out
}

func nameList(n []string) string {
	if len(n) == 0 {
		return "（无）"
	}
	return strings.Join(n, ",")
}

func collectNotes(dir string, res *caseResult) {
	for _, f := range dataFiles {
		if t := oneLine(readText(dir, f)); t != "" {
			res.notes = append(res.notes, f+": "+t)
		}
	}
}

// describeChain 把 py（真实脚本进程）向上追溯到 kernel，得到 PID 层级与每层的可执行文件名。
func describeChain(dir string, refs map[string]procRef) string {
	procs, err := snapshotProcs()
	if err != nil {
		return "进程快照失败：" + err.Error()
	}
	byPID := map[int]procInfo{}
	for _, p := range procs {
		byPID[p.pid] = p
	}
	py, ok := readPID(dir, "py")
	if !ok {
		return ""
	}
	kernel, _ := readPID(dir, "kernel")
	var parts []string
	for pid, depth := py, 0; depth < 12; depth++ {
		p, ok := byPID[pid]
		if !ok {
			parts = append(parts, fmt.Sprintf("?(%d)", pid))
			break
		}
		parts = append(parts, fmt.Sprintf("%s(%d)", shortName(p.name), p.pid))
		if pid == kernel {
			break
		}
		pid = p.ppid
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	direct, _ := readPID(dir, "direct")
	return fmt.Sprintf("%s；直接子进程 pid=%d，脚本 os.getpid()=%d，二者相等=%v", strings.Join(parts, " → "), direct, py, direct == py)
}

func shortName(n string) string {
	if f := strings.Fields(n); len(f) > 0 {
		n = f[0]
	}
	return filepath.Base(strings.ReplaceAll(n, "\\", "/"))
}

func jsonArray(a []string) string {
	b, _ := json.Marshal(a)
	return string(b)
}

// reapRegistered 清理 dir 里所有已登记（有 .pid 文件）且仍存活的进程，并合并进 refs 返回仍存活的名字。
func reapRegistered(dir string, refs map[string]procRef) []string {
	for name, r := range loadRefs(dir) {
		if _, ok := refs[name]; ok {
			r.close() // 已有引用（含 Windows 进程句柄）就沿用，丢弃重复打开的这份
			continue
		}
		refs[name] = r
	}
	for i := 0; i < 3; i++ {
		for _, r := range refs {
			if r.alive() {
				r.kill()
			}
		}
		if len(aliveNames(refs)) == 0 {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return aliveNames(refs)
}
