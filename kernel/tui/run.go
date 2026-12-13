package tui

import (
	"context"
	"errors"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/xiaoapple0/duohelm/kernel/client"
)

// Run 是 `duohelm tui` 的入口（由 kernel/cmd/duohelm 注入为 cli.Env.RunTUI）：读取状态文件拨号（客户端类型固定为 tui，
// 忽略 opts.ClientType），在备用屏幕里运行 Bubble Tea 程序，退出（q / Ctrl+C）返回 nil。
// 状态文件缺失、非法等拨号错误原样返回（可用 errors.Is 判别 client.ErrNotRunning 等）；标准输入输出不是终端时 Bubble Tea 会报错。
// 运行中与内核断开（事件流中断、看门狗超时、内核重启）不会结束程序：界面进入“正在重连”，按指数退避重连。
// ctx 被取消（收到停止信号）时程序结束并返回 nil。
func Run(ctx context.Context, opts client.Options) error {
	return run(ctx, opts, nil)
}

// run 是 [Run] 的实现；after 非 nil 时替代默认的 tea.Tick 作为重连退避的定时（测试用它避免留下未到点的定时器），
// extra 供测试注入输入输出（tea.WithInput / tea.WithOutput）。
func run(ctx context.Context, opts client.Options, after func(time.Duration, tea.Msg) tea.Cmd, extra ...tea.ProgramOption) error {
	opts.ClientType = client.TypeTUI
	c, err := client.Dial(ctx, opts)
	if err != nil {
		return err
	}
	api := &clientAPI{c: c, redial: func(ctx context.Context) (*client.Client, error) { return client.Dial(ctx, opts) }}
	clock := opts.Clock
	if clock == nil {
		clock = client.SystemClock
	}
	// 在途的 RPC 与事件流都挂在 runCtx 上：无论程序因 q、Ctrl+C 还是出错退出，返回前都取消它们，不让它们撑到各自的超时。
	// 是否因停止信号退出仍以入参 ctx 判断。defer 后进先出：先取消，再等事件流泵 goroutine 全部退出，最后关闭连接。
	var pumps tracker
	defer func() { _ = api.Close() }()
	defer pumps.Shutdown()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var prog *tea.Program // 事件流泵在程序运行起来之后才会启动，那时 prog 已赋值
	m := New(Config{
		API: api, Clock: clock, Ctx: runCtx, After: after,
		Send: func(msg tea.Msg) { prog.Send(msg) },
		Go:   pumps.Go,
	})
	progOpts := append([]tea.ProgramOption{tea.WithContext(ctx), tea.WithAltScreen()}, extra...)
	prog = tea.NewProgram(m, progOpts...)
	_, err = prog.Run()
	if err != nil && ctx.Err() != nil && errors.Is(err, tea.ErrProgramKilled) {
		return nil
	}
	return err
}
