package tui

import (
	"context"
	"errors"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/xiaoapple0/duohelm/kernel/client"
)

// Run 是 `duohelm tui` 的入口（由 kernel/cmd/duohelm 注入为 cli.Env.RunTUI）：读取状态文件拨号（客户端类型固定为 tui，
// 忽略 opts.ClientType），在备用屏幕里运行 Bubble Tea 程序，退出（q / Ctrl+C）返回 nil。
// 状态文件缺失、非法等拨号错误原样返回（可用 errors.Is 判别 client.ErrNotRunning 等）；标准输入输出不是终端时 Bubble Tea 会报错。
// ctx 被取消（收到停止信号）时程序结束并返回 nil。
func Run(ctx context.Context, opts client.Options) error {
	return run(ctx, opts, nil)
}

// run 是 [Run] 的实现；tick 非 nil 时替代默认的 5 秒 tea.Tick，extra 供测试注入输入输出（tea.WithInput / tea.WithOutput），
// 让测试里的程序循环不留下未到点的定时器。
func run(ctx context.Context, opts client.Options, tick func() tea.Cmd, extra ...tea.ProgramOption) error {
	opts.ClientType = client.TypeTUI
	c, err := client.Dial(ctx, opts)
	if err != nil {
		return err
	}
	defer c.Close()
	clock := opts.Clock
	if clock == nil {
		clock = client.SystemClock
	}
	// 在途的快照 / 插件操作 RPC 挂在 runCtx 上：无论程序因 q、Ctrl+C 还是出错退出，返回前都取消它们，
	// 不让它们撑到各自的超时。是否因停止信号退出仍以入参 ctx 判断。
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	m := New(Config{API: NewAPI(c), Clock: clock, Ctx: runCtx, Tick: tick})
	progOpts := append([]tea.ProgramOption{tea.WithContext(ctx), tea.WithAltScreen()}, extra...)
	_, err = tea.NewProgram(m, progOpts...).Run()
	if err != nil && ctx.Err() != nil && errors.Is(err, tea.ErrProgramKilled) {
		return nil
	}
	return err
}
