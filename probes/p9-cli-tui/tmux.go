package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

// tmuxPane 是 tmux 服务器里一个会话的窗格。每个实例独占一个 tmux 服务器（-L 套接字名），与用户已有的 tmux 互不干扰。
// 全程带 -u（强制 UTF-8：否则 capture-pane 会把中文输出成下划线）与 -f /dev/null（不读用户配置）。
type tmuxPane struct {
	run     cliFn
	session string
}

const (
	paneCols       = 120
	paneRows       = 30
	tmuxCmdTimeout = 15 * time.Second
)

// tmuxEnv 是调用 tmux 用的环境：去掉 TMUX 与 SSH_*（探针若在 ssh 会话里运行，窗格里的本地 shell 不能继承 SSH_CONNECTION，
// 否则会把本地 shell 误判成已登录远端），并固定 UTF-8 区域设置。
func tmuxEnv(environ []string) []string {
	out := make([]string, 0, len(environ)+2)
	for _, kv := range environ {
		k, _, _ := strings.Cut(kv, "=")
		if k == "TMUX" || k == "TMUX_PANE" || strings.HasPrefix(k, "SSH_") || k == "LC_ALL" || k == "TERM" {
			continue
		}
		out = append(out, kv)
	}
	return append(out, "LC_ALL=C.UTF-8", "TERM=xterm-256color")
}

// newTmuxPane 在独立的 tmux 服务器里新建一个 120x30 的分离会话，窗格里是一个干净的交互式 bash。
func newTmuxPane(ctx context.Context, tmuxBin, sock, workDir string) (*tmuxPane, error) {
	env := tmuxEnv(os.Environ())
	t := &tmuxPane{session: "p9"}
	t.run = func(args ...string) cmdResult {
		full := append([]string{"-u", "-L", sock, "-f", "/dev/null"}, args...)
		return runCmd(ctx, tmuxCmdTimeout, env, nil, tmuxBin, full...)
	}
	r := t.run("new-session", "-d", "-s", t.session, "-x", fmt.Sprint(paneCols), "-y", fmt.Sprint(paneRows), "-c", workDir, "bash --noprofile --norc -i")
	if err := tmuxErr("new-session", r); err != nil {
		return nil, err
	}
	return t, nil
}

func tmuxErr(what string, r cmdResult) error {
	if r.Err != nil {
		return fmt.Errorf("tmux %s: %w", what, r.Err)
	}
	if r.Code != 0 {
		return fmt.Errorf("tmux %s 退出码 %d: %s", what, r.Code, tail(r.Stderr+r.Stdout, 300))
	}
	return nil
}

// keys 发出字面文本。tmux 命令行里以分号结尾的参数会被当作命令分隔符，所以拒绝这种文本，而不是静默改变含义。
func (t *tmuxPane) Keys(text string) error {
	if text == "" || strings.HasSuffix(text, ";") || strings.ContainsAny(text, "\r\n") {
		return errors.New("按键文本不能为空、不能以分号结尾、不能含换行")
	}
	return tmuxErr("send-keys", t.run("send-keys", "-t", t.session, "-l", text))
}

func (t *tmuxPane) TypeLine(text string) error {
	if err := t.Keys(text); err != nil {
		return err
	}
	return tmuxErr("send-keys Enter", t.run("send-keys", "-t", t.session, "Enter"))
}

// Capture 截取窗格当前可见画面（不含回滚历史）。窗格正处于备用屏幕时截到的就是备用屏幕上的 TUI 画面。
func (t *tmuxPane) Capture(ansi bool) (string, error) {
	args := []string{"capture-pane", "-p", "-t", t.session}
	if ansi {
		args = append(args, "-e")
	}
	r := t.run(args...)
	if err := tmuxErr("capture-pane", r); err != nil {
		return "", err
	}
	return r.Stdout, nil
}

// Close 结束整个 tmux 服务器（连同窗格里的 ssh 与 TUI 进程）。服务器已经不在时不算错误。
func (t *tmuxPane) Close() {
	_ = t.run("kill-server")
}
