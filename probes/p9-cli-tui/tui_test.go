package main

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// fakePane 是脚本化的假窗格：模拟“本地 bash → ssh 登录 → duohelm tui → 退出”的画面与按键行为。
// bugs 里的键打开对应缺陷，用来证明场景的每个判定都会真的失败。
type fakePane struct {
	t        *testing.T
	bugs     map[string]bool
	remote   bool
	tuiOn    bool
	confirm  bool
	kernelH  bool // 内核里真实的急停状态（CLIHalted 读它）
	screenH  bool // TUI 屏幕上显示的急停状态
	lines    []string
	typed    []string
	keys     []string
	termSeen string
	booting  int // TUI 启动后还要几次截屏才显示首屏（模拟冷启动）
}

func newFakePane(t *testing.T, bugs ...string) *fakePane {
	f := &fakePane{t: t, bugs: map[string]bool{}}
	for _, b := range bugs {
		f.bugs[b] = true
	}
	return f
}

func (f *fakePane) say(lines ...string) { f.lines = append(f.lines, lines...) }

func (f *fakePane) TypeLine(text string) error {
	f.typed = append(f.typed, text)
	if f.bugs["pane-error"] {
		return errors.New("tmux 不可用")
	}
	prompt := "bash-5.2$ "
	if f.remote {
		prompt = "probe@host:~$ "
	}
	f.say(prompt + text) // 回显：命令行本身永远在画面上
	switch {
	case strings.HasPrefix(text, "ssh -tt"):
		f.remote = !f.bugs["no-login"]
	case text == cmdSSHProbe:
		if f.remote {
			f.say(markSSHOK)
		} else {
			f.say("P9SSH_") // 本地 shell 里 ${SSH_CONNECTION:+ok} 展开为空：登录失败不会被误判成功
		}
	case strings.Contains(text, " tui --data-dir "):
		if !f.remote {
			return nil
		}
		f.termSeen = text
		f.tuiOn = !f.bugs["tui-never-renders"]
		f.booting = 2
	case text == cmdRC:
		if f.bugs["rc-nonzero"] {
			f.say("P9RC=130")
		} else {
			f.say(markRC)
		}
	case text == cmdTTYSane:
		if f.bugs["tty-broken"] {
			f.say("P9TTY[-echo -icanon ]")
		} else {
			f.say(markTTY)
		}
	case text == cmdAlive:
		if !f.bugs["pane-dead"] {
			f.say(markAlive)
		}
	}
	return nil
}

func (f *fakePane) Keys(text string) error {
	f.keys = append(f.keys, text)
	if !f.tuiOn {
		return nil
	}
	switch text {
	case "H":
		if !f.bugs["halt-ignored"] {
			f.screenH = true
			f.kernelH = !f.bugs["kernel-not-halted"]
		}
	case "R":
		if f.screenH && !f.bugs["no-confirm"] {
			f.confirm = true
		}
	case "y":
		if f.confirm {
			f.confirm = false
			if !f.bugs["resume-ignored"] {
				f.screenH, f.kernelH = false, false
			}
		}
	case "q":
		if !f.bugs["quit-ignored"] {
			f.tuiOn = false
			if f.bugs["residue"] {
				f.say("未急停 │ 已连接 │ q 退出")
			}
		}
	}
	return nil
}

func (f *fakePane) Capture(ansi bool) (string, error) {
	if f.bugs["capture-error"] {
		return "", errors.New("capture 失败")
	}
	if !f.tuiOn {
		return strings.Join(f.lines, "\n"), nil
	}
	if f.booting > 0 {
		f.booting--
		return "DuoHelm\n正在连接内核 …\n\n 急停状态未知 │ 正在连接", nil
	}
	bar := " 未急停 │ 已连接 │ 内核 dev │ 刷新 12:00:00"
	if f.screenH {
		bar = " " + textHalted + " │ 已连接 │ 内核 dev │ 刷新 12:00:00"
		if ansi && !f.bugs["no-red"] {
			bar = "\x1b[1;38;5;231;48;5;196m" + bar + "\x1b[0m"
		}
	}
	msg := ""
	if f.screenH && f.bugs["stale-not-halted"] {
		msg = "未急停（过期的提示）"
	}
	if f.confirm {
		msg = "确认解除急停？按 y 确认，按其他键取消"
	}
	return strings.Join([]string{"DuoHelm  插件 0", "没有插件", msg, bar, "←↓↑→/hjkl 选择  H 急停  R 解除  q 退出"}, "\n"), nil
}

// fakeClock 让超时不依赖真实时间：Sleep 只推进虚拟时钟。
type fakeClock struct{ now time.Time }

func (c *fakeClock) Sleep(d time.Duration) { c.now = c.now.Add(d) }
func (c *fakeClock) Now() time.Time        { return c.now }

func runScenario(f *fakePane, term string) (scenarioResult, string) {
	clk := &fakeClock{now: time.Unix(0, 0)}
	var log strings.Builder
	sc := &scenario{
		Pane: f, SSHCmd: "ssh -tt -o BatchMode=yes localhost", Term: term, Bin: "/opt/p9/duohelm", DataDir: "/tmp/p9 data",
		CLIHalted: func() (bool, error) { return f.kernelH, nil },
		Timings:   tuiTimings{Poll: 10 * time.Millisecond, Login: time.Second, Start: time.Second, Step: time.Second},
		Log:       &log, Sleep: clk.Sleep, Now: clk.Now,
	}
	return sc.run(), log.String()
}

func statusOf(res scenarioResult, id string) status {
	for _, s := range res.Steps {
		if s.ID == id {
			return s.Status
		}
	}
	return ""
}

func TestScenarioAllPass(t *testing.T) {
	f := newFakePane(t)
	res, _ := runScenario(f, "xterm-256color")
	if len(res.Steps) != len(stepList) {
		t.Fatalf("步骤数 %d，期望 %d", len(res.Steps), len(stepList))
	}
	for _, s := range res.Steps {
		want := pass
		if s.ID == "highlight" {
			want = info
		}
		if s.Status != want {
			t.Errorf("%s：%s %s", s.ID, s.Status, s.Detail)
		}
	}
	if res.Highlight != "是" {
		t.Errorf("Highlight = %q", res.Highlight)
	}
	if res.ColdStart < 20*time.Millisecond {
		t.Errorf("ColdStart = %v", res.ColdStart)
	}
	if strings.Join(f.keys, "") != "HRyq" {
		t.Errorf("按键顺序必须是 H R y q，实际 %v", f.keys)
	}
	// 键入的 tui 命令：TERM 与路径都被正确传入，路径经 shell 引用。
	want := "LC_ALL=C.UTF-8 TERM=xterm-256color '/opt/p9/duohelm' tui --data-dir '/tmp/p9 data'"
	if f.termSeen != want {
		t.Errorf("tui 命令 = %q，期望 %q", f.termSeen, want)
	}
}

// TestScenarioDetectsDefects：每个缺陷必须让指定步骤 FAIL，其后的步骤记 SKIP（手破复现：断言不是空壳）。
func TestScenarioDetectsDefects(t *testing.T) {
	cases := []struct {
		bug, failStep string
		detail        string // 失败说明里必须出现的片段：证明是被预期的那条断言挡住的，而不是别的断言碰巧失败
	}{
		{"no-login", "login", "没有登录到远端 shell"},
		{"tui-never-renders", "render", "tui 首屏"},
		{"halt-ignored", "halt", "按 H 后的状态栏"},
		{"stale-not-halted", "halt", "按 H 后的状态栏"}, // 屏幕上同时有 HALTED 与“未急停”
		{"kernel-not-halted", "halt", "屏幕与内核不一致"}, // 屏幕写已急停但内核没有急停
		{"no-confirm", "resume", "确认提示"},
		{"resume-ignored", "resume", "按 y 后的状态栏"},
		{"quit-ignored", "quit", "TUI 画面消失"},
		{"residue", "quit", "TUI 画面消失"},
		{"rc-nonzero", "quit", "TUI 退出码"},
		{"tty-broken", "restore", "icanon 与 echo"},
		{"pane-dead", "restore", "窗格仍可输入命令"},
	}
	for _, c := range cases {
		res, dump := runScenario(newFakePane(t, c.bug), "xterm-256color")
		if got := statusOf(res, c.failStep); got != fail {
			t.Errorf("缺陷 %s：步骤 %s 应为 FAIL，实际 %s（%+v）", c.bug, c.failStep, got, res.Steps)
			continue
		}
		for _, s := range res.Steps {
			if s.ID == c.failStep && !strings.Contains(s.Detail, c.detail) {
				t.Errorf("缺陷 %s：失败说明应含 %q，实际 %q", c.bug, c.detail, s.Detail)
			}
		}
		after := false
		for _, s := range res.Steps {
			if s.ID == c.failStep {
				after = true
				continue
			}
			if !after && s.Status == fail {
				t.Errorf("缺陷 %s：%s 之前的步骤 %s 不应失败", c.bug, c.failStep, s.ID)
			}
			if after && s.Status != skip {
				t.Errorf("缺陷 %s：失败步骤之后的 %s 应为 SKIP，实际 %s", c.bug, s.ID, s.Status)
			}
		}
		if len(res.Steps) != len(stepList) {
			t.Errorf("缺陷 %s：步骤数 %d，应固定为 %d", c.bug, len(res.Steps), len(stepList))
		}
		// 超时类失败必须转储最后一屏，方便从 CI 日志诊断。
		if c.bug != "kernel-not-halted" && c.bug != "pane-error" && !strings.Contains(dump, "最后一屏") {
			t.Errorf("缺陷 %s：失败时没有转储最后一屏：%q", c.bug, dump)
		}
	}
}

// TestScenarioLocalShellIsNotMistakenForRemote：登录失败时本地 shell 回出的 `P9SSH_`（SSH_CONNECTION 展开为空）不算登录成功。
func TestScenarioLocalShellIsNotMistakenForRemote(t *testing.T) {
	f := newFakePane(t, "no-login")
	res, _ := runScenario(f, "dumb")
	if statusOf(res, "login") != fail {
		t.Fatalf("%+v", res.Steps)
	}
	for _, line := range f.lines {
		if line == markSSHOK {
			t.Fatal("假窗格不应在未登录时回出成功标记")
		}
	}
}

func TestScenarioHighlightIsOnlyRecorded(t *testing.T) {
	res, _ := runScenario(newFakePane(t, "no-red"), "vt100")
	if res.Highlight != "否" {
		t.Errorf("Highlight = %q", res.Highlight)
	}
	for _, s := range res.Steps {
		if s.Status == fail {
			t.Errorf("没有红底不应让任何步骤失败（颜色只是辅助）：%s %s", s.ID, s.Detail)
		}
	}
	if statusOf(res, "highlight") != info {
		t.Errorf("highlight 步骤应为 INFO")
	}
}

func TestScenarioPaneErrorsAreFailures(t *testing.T) {
	for _, bug := range []string{"pane-error", "capture-error"} {
		res, _ := runScenario(newFakePane(t, bug), "xterm-256color")
		if statusOf(res, "login") != fail {
			t.Errorf("%s：窗格出错必须是 FAIL，实际 %+v", bug, res.Steps)
		}
	}
}

// TestScenarioCrossCheckError：核对内核状态本身失败 = 未知，不得当作通过。
func TestScenarioCrossCheckError(t *testing.T) {
	f := newFakePane(t)
	clk := &fakeClock{now: time.Unix(0, 0)}
	sc := &scenario{
		Pane: f, SSHCmd: "ssh -tt localhost", Term: "xterm-256color", Bin: "/b", DataDir: "/d",
		CLIHalted: func() (bool, error) { return false, fmt.Errorf("daemon 没有响应") },
		Timings:   tuiTimings{Poll: 10 * time.Millisecond, Login: time.Second, Start: time.Second, Step: time.Second},
		Sleep:     clk.Sleep, Now: clk.Now,
	}
	res := sc.run()
	if statusOf(res, "halt") != fail {
		t.Errorf("%+v", res.Steps)
	}
}

func TestTmuxEnv(t *testing.T) {
	got := tmuxEnv([]string{"PATH=/bin", "SSH_CONNECTION=1 2 3 4", "SSH_TTY=/dev/pts/1", "TMUX=/tmp/x", "TMUX_PANE=%1", "LC_ALL=zh_CN.GBK", "TERM=dumb", "HOME=/h"})
	joined := "\n" + strings.Join(got, "\n") + "\n"
	for _, bad := range []string{"SSH_CONNECTION", "SSH_TTY", "TMUX=", "TMUX_PANE", "zh_CN", "TERM=dumb"} {
		if strings.Contains(joined, bad) {
			t.Errorf("环境里不应含 %s：%v", bad, got)
		}
	}
	for _, want := range []string{"\nPATH=/bin\n", "\nHOME=/h\n", "\nLC_ALL=C.UTF-8\n", "\nTERM=xterm-256color\n"} {
		if !strings.Contains(joined, want) {
			t.Errorf("环境里应含 %q：%v", want, got)
		}
	}
}

func TestTmuxPaneCommands(t *testing.T) {
	var calls [][]string
	p := &tmuxPane{session: "p9", run: func(args ...string) cmdResult {
		calls = append(calls, args)
		return cmdResult{Stdout: "屏幕\n"}
	}}
	if err := p.TypeLine("echo hi"); err != nil {
		t.Fatal(err)
	}
	if err := p.Keys("H"); err != nil {
		t.Fatal(err)
	}
	if s, err := p.Capture(false); err != nil || s != "屏幕\n" {
		t.Fatal(s, err)
	}
	if _, err := p.Capture(true); err != nil {
		t.Fatal(err)
	}
	want := [][]string{
		{"send-keys", "-t", "p9", "-l", "echo hi"},
		{"send-keys", "-t", "p9", "Enter"},
		{"send-keys", "-t", "p9", "-l", "H"},
		{"capture-pane", "-p", "-t", "p9"},
		{"capture-pane", "-p", "-t", "p9", "-e"},
	}
	if len(calls) != len(want) {
		t.Fatalf("calls = %v", calls)
	}
	for i := range want {
		if strings.Join(calls[i], " ") != strings.Join(want[i], " ") {
			t.Errorf("第 %d 次调用 = %v，期望 %v", i, calls[i], want[i])
		}
	}
	// 以分号结尾的参数会被 tmux 当作命令分隔符；含换行 / 为空同样拒绝，不静默改变含义。
	for _, bad := range []string{"echo a;", "", "a\nb"} {
		if err := p.Keys(bad); err == nil {
			t.Errorf("Keys(%q) 应当拒绝", bad)
		}
	}
	if len(calls) != len(want) {
		t.Error("被拒绝的按键不得发给 tmux")
	}
}

func TestTmuxPaneErrorsPropagate(t *testing.T) {
	p := &tmuxPane{session: "p9", run: func(args ...string) cmdResult { return cmdResult{Code: 1, Stderr: "no server running"} }}
	if _, err := p.Capture(false); err == nil || !strings.Contains(err.Error(), "no server running") {
		t.Errorf("tmux 退出码非 0 必须是错误：%v", err)
	}
	p.run = func(args ...string) cmdResult { return cmdResult{Code: -1, Err: errors.New("超时")} }
	if err := p.TypeLine("x"); err == nil {
		t.Error("tmux 调用失败必须是错误")
	}
}
