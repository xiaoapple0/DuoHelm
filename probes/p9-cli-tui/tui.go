package main

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// pane 是一个可以键入并截屏的终端窗格（生产里是 tmux 窗格，测试里是脚本化的假窗格）。
type pane interface {
	// TypeLine 把 text 当作键入的文本发出去并回车。
	TypeLine(text string) error
	// Keys 发出不回车的按键文本（每个字符当作一次按键，区分大小写）。
	Keys(text string) error
	// Capture 截取当前窗格画面；ansi 为 true 时保留 ANSI 转义序列（颜色等）。
	Capture(ansi bool) (string, error)
}

// 屏幕上的固定文字来自 kernel/tui（见 docs/subsystems/cli-tui.md）：探针只依赖文字，不依赖颜色。
const (
	textHalted  = "HALTED 已急停"
	textNotHalt = "未急停"
	textConnOK  = "已连接"
	textConfirm = "确认解除急停"
	textKeyHelp = "q 退出"
	textTitle   = "DuoHelm"
)

// 窗格里键入的探测命令及其输出标记。标记只会出现在命令的输出行里（命令的回显行里是未展开的 `${...}` / `$((...))`），
// 所以断言用整行匹配 [hasLine]，不用子串。
const (
	cmdSSHProbe = "echo P9SSH_${SSH_CONNECTION:+ok}"
	markSSHOK   = "P9SSH_ok" // 远端会话里 SSH_CONNECTION 非空；本地 shell 不会输出它
	cmdAlive    = "echo P9ALIVE_$((6*7))"
	markAlive   = "P9ALIVE_42" // 退出后窗格仍可输入命令并得到输出
	cmdRC       = "echo P9RC=$?"
	markRC      = "P9RC=0" // 紧接 TUI 退出之后的 $?
	// 终端回到规范模式且回显开启：stty 的本地标志里 icanon 与 echo 都没有负号。
	cmdTTYSane = `printf 'P9TTY[%s]\n' "$(stty -a | tr -s ' ;' '\n\n' | grep -xE -- '-?(icanon|echo)' | LC_ALL=C sort | tr '\n' ' ')"`
	markTTY    = "P9TTY[echo icanon ]"
)

// tuiTimings 是场景里各等待的时限；Poll 是轮询间隔。测试里缩到毫秒级。
type tuiTimings struct {
	Poll, Login, Start, Step time.Duration
}

var defaultTimings = tuiTimings{Poll: 50 * time.Millisecond, Login: 30 * time.Second, Start: 30 * time.Second, Step: 10 * time.Second}

// scenario 是一个 TERM 下的 TUI 端到端场景：窗格里 ssh -tt 登录后运行 `duohelm tui`，依次按 H、R、y、q。
type scenario struct {
	Pane      pane
	SSHCmd    string // 窗格里键入的 ssh 命令行，例如 "ssh -tt -o BatchMode=yes localhost"
	Term      string
	Bin       string
	DataDir   string
	CLIHalted func() (bool, error) // 用 CLI 独立读出急停状态，与屏幕交叉核对；可为 nil
	Timings   tuiTimings
	Log       io.Writer // 失败时转储最后一屏；可为 nil
	Sleep     func(time.Duration)
	Now       func() time.Time
}

// scenarioResult 是场景的产物。Steps 的 ID 不带 TERM 前缀。
type scenarioResult struct {
	Steps     []result
	ColdStart time.Duration // 键入 tui 命令 → 画面同时出现“已连接”“未急停”与快捷键栏
	Highlight string        // 急停时状态栏是否带红底转义："是" / "否" / "未取得"
}

// stepList 是场景的全部步骤，顺序固定；前面的步骤失败后，后面没有运行的步骤记为 SKIP。
var stepList = []struct{ id, title string }{
	{"login", "ssh -tt 登录并得到伪终端会话"},
	{"render", "duohelm tui 渲染：标题、已连接、未急停、快捷键栏"},
	{"halt", "按 H：出现 HALTED 已急停，且内核真的已急停"},
	{"highlight", "急停状态栏的红底高亮（只记录，不判定）"},
	{"resume", "按 R 出现确认提示、按 y 后 HALTED 消失，且内核真的已解除"},
	{"quit", "按 q：TUI 退出（画面不残留），退出码 0"},
	{"restore", "退出后终端恢复：规范模式 + 回显，窗格仍可输入命令"},
}

func (s *scenario) pause(d time.Duration) {
	if s.Sleep != nil {
		s.Sleep(d)
		return
	}
	time.Sleep(d)
}

func (s *scenario) clock() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *scenario) dump(label, screen string) {
	if s.Log != nil {
		_, _ = fmt.Fprintf(s.Log, "---- [%s] %s：最后一屏 ----\n%s\n---- end ----\n", s.Term, label, strings.TrimRight(screen, "\n "))
	}
}

// wait 轮询截屏直到 pred 为真或超时。超时返回带最后一屏摘要的错误；截屏本身失败立即返回错误。
func (s *scenario) wait(label string, timeout time.Duration, pred func(screen string) bool) error {
	start := s.clock()
	for {
		scr, err := s.Pane.Capture(false)
		if err != nil {
			return fmt.Errorf("截屏失败: %w", err)
		}
		if pred(scr) {
			return nil
		}
		if s.clock().Sub(start) >= timeout {
			s.dump(label, scr)
			return fmt.Errorf("%s 内画面没有达到期望（%s）；最后一屏末尾：%q", timeout, label, tail(scr, 240))
		}
		s.pause(s.Timings.Poll)
	}
}

func contains(parts ...string) func(string) bool {
	return func(scr string) bool {
		for _, p := range parts {
			if !strings.Contains(scr, p) {
				return false
			}
		}
		return true
	}
}

func halted(scr string) bool { return strings.Contains(scr, textHalted) }

// crossCheck 用 CLI 独立读出急停状态并与期望比对：屏幕上写的“已急停”必须是内核里真实的状态。
func (s *scenario) crossCheck(wantHalted bool) error {
	if s.CLIHalted == nil {
		return nil
	}
	got, err := s.CLIHalted()
	if err != nil {
		return fmt.Errorf("用 CLI 核对急停状态失败: %w", err)
	}
	if got != wantHalted {
		return fmt.Errorf("屏幕与内核不一致：CLI 读到 halted=%v，期望 %v", got, wantHalted)
	}
	return nil
}

func (s *scenario) login() error {
	if err := s.Pane.TypeLine(s.SSHCmd); err != nil {
		return err
	}
	// 登录建立之前键入的内容可能丢失，所以每轮重发探测命令，直到远端 shell 回出标记。
	deadline := s.clock().Add(s.Timings.Login)
	for {
		if err := s.Pane.TypeLine(cmdSSHProbe); err != nil {
			return err
		}
		s.pause(4 * s.Timings.Poll)
		scr, err := s.Pane.Capture(false)
		if err != nil {
			return fmt.Errorf("截屏失败: %w", err)
		}
		if hasLine(scr, markSSHOK) {
			return nil
		}
		if s.clock().After(deadline) {
			s.dump("ssh 登录", scr)
			return fmt.Errorf("%s 内没有登录到远端 shell；最后一屏末尾：%q", s.Timings.Login, tail(scr, 240))
		}
	}
}

// run 按顺序执行场景。每一步都有判定；第一个 fail 之后的步骤记为 SKIP（后续状态已不可信）。
func (s *scenario) run() scenarioResult {
	res := scenarioResult{Highlight: "未取得"}
	next := 0
	record := func(st status, detail string) {
		res.Steps = append(res.Steps, result{ID: stepList[next].id, Title: stepList[next].title, Status: st, Detail: detail})
		next++
	}
	// step 执行一步；失败记 FAIL 并返回 false，调用方随即 return，剩余步骤由 finish 记为 SKIP。
	step := func(fn func() (string, error)) bool {
		detail, err := fn()
		if err != nil {
			record(fail, err.Error())
			return false
		}
		record(pass, detail)
		return true
	}
	finish := func() scenarioResult {
		for next < len(stepList) {
			record(skip, "前面的步骤失败，后续状态不可信，未运行")
		}
		return res
	}

	if !step(func() (string, error) { return "", s.login() }) {
		return finish()
	}

	if !step(func() (string, error) {
		t0 := s.clock()
		cmd := fmt.Sprintf("LC_ALL=C.UTF-8 TERM=%s %s tui --data-dir %s", s.Term, shQuote(s.Bin), shQuote(s.DataDir))
		if err := s.Pane.TypeLine(cmd); err != nil {
			return "", err
		}
		if err := s.wait("tui 首屏", s.Timings.Start, contains(textTitle, textConnOK, textNotHalt, textKeyHelp)); err != nil {
			return "", err
		}
		res.ColdStart = s.clock().Sub(t0)
		return fmt.Sprintf("冷启动 %s", res.ColdStart.Round(time.Millisecond)), nil
	}) {
		return finish()
	}

	if !step(func() (string, error) {
		if err := s.Pane.Keys("H"); err != nil {
			return "", err
		}
		if err := s.wait("按 H 后的状态栏", s.Timings.Step, func(scr string) bool { return halted(scr) && !strings.Contains(scr, textNotHalt) }); err != nil {
			return "", err
		}
		return "", s.crossCheck(true)
	}) {
		return finish()
	}

	// 高亮：只记录，不判定（颜色是辅助，文字才是断言依据）。
	if ansi, err := s.Pane.Capture(true); err != nil {
		res.Highlight = "未取得"
		record(info, "带转义的截屏失败: "+err.Error())
	} else {
		if hasHighlight(ansi) {
			res.Highlight = "是"
		} else {
			res.Highlight = "否"
		}
		record(info, "capture-pane -p -e 里红底转义："+res.Highlight)
	}

	if !step(func() (string, error) {
		if err := s.Pane.Keys("R"); err != nil {
			return "", err
		}
		// 只按 R 不能解除：出现确认提示，且仍处于急停。
		if err := s.wait("按 R 后的确认提示", s.Timings.Step, func(scr string) bool { return strings.Contains(scr, textConfirm) && halted(scr) }); err != nil {
			return "", err
		}
		if err := s.Pane.Keys("y"); err != nil {
			return "", err
		}
		if err := s.wait("按 y 后的状态栏", s.Timings.Step, func(scr string) bool { return strings.Contains(scr, textNotHalt) && !halted(scr) }); err != nil {
			return "", err
		}
		return "", s.crossCheck(false)
	}) {
		return finish()
	}

	if !step(func() (string, error) {
		if err := s.Pane.Keys("q"); err != nil {
			return "", err
		}
		// 画面里不再有 TUI 的任何固定文字：备用屏幕已退出，回到了 shell 的普通画面。
		gone := func(scr string) bool {
			return !strings.Contains(scr, textConnOK) && !strings.Contains(scr, textKeyHelp) && !halted(scr)
		}
		if err := s.wait("按 q 后 TUI 画面消失", s.Timings.Step, gone); err != nil {
			return "", err
		}
		// 紧接着读 $?：它必须还是 TUI 的退出码。
		if err := s.Pane.TypeLine(cmdRC); err != nil {
			return "", err
		}
		return "", s.wait("TUI 退出码", s.Timings.Step, func(scr string) bool { return hasLine(scr, markRC) })
	}) {
		return finish()
	}

	step(func() (string, error) {
		if err := s.Pane.TypeLine(cmdTTYSane); err != nil {
			return "", err
		}
		if err := s.wait("终端模式（icanon 与 echo）", s.Timings.Step, func(scr string) bool { return hasLine(scr, markTTY) }); err != nil {
			return "", err
		}
		if err := s.Pane.TypeLine(cmdAlive); err != nil {
			return "", err
		}
		if err := s.wait("窗格仍可输入命令", s.Timings.Step, func(scr string) bool { return hasLine(scr, markAlive) }); err != nil {
			return "", err
		}
		return "", nil
	})
	return finish()
}
