package main

import (
	"log/slog"
	"sync"
	"sync/atomic"
)

// managedWindow 是一个已创建窗口的最小操作集合（生产里包装 *application.WebviewWindow，测试里是假的）。
type managedWindow struct {
	raise func() // 显示、还原并聚焦
	hide  func()
}

// windowCtl 管理主窗口的生命周期：
//   - destroy 模式：关窗放行，窗口连同 WebView 被销毁，之后 [windowCtl.Show]（托盘或第二实例转交）重建；
//   - hide 模式：关窗被取消，只隐藏窗口；
//   - 真正退出（[windowCtl.BeginQuit]）之后两种模式都放行关窗，否则 hide 模式下 app.Quit 会被自己的钩子拦住。
//
// 窗口创建、关闭钩子与 Show 分别在 UI 线程、托盘线程与第二实例回调里被调用，状态由 mu 保护；create 在持锁时调用，不得回调本对象。
type windowCtl struct {
	closeMode string
	log       *slog.Logger
	// create 创建窗口，并让该窗口的 WindowClosing 钩子调用 [windowCtl.closing]。
	create func() (*managedWindow, error)

	quitting atomic.Bool
	mu       sync.Mutex
	enabled  bool
	cur      *managedWindow
}

// Enable 允许创建窗口。Wails 的 App 与托盘就绪之前到达的 Show（例如过早的第二实例转交）一律忽略。
func (c *windowCtl) Enable() {
	c.mu.Lock()
	c.enabled = true
	c.mu.Unlock()
}

// Show 把主窗口带到前台；窗口不存在（首次或已被销毁）时先创建。
func (c *windowCtl) Show() {
	c.mu.Lock()
	if !c.enabled || c.quitting.Load() {
		c.mu.Unlock()
		return
	}
	if cur := c.cur; cur != nil {
		// raise 在非 UI 线程会同步等待 UI 线程执行；而 UI 线程的 WindowClosing 钩子（closing）要拿 mu，
		// 持锁调用 raise 会形成 AB-BA 死锁，所以必须先释放 mu。窗口恰好在此间被销毁时，前置一个已销毁窗口无害。
		c.mu.Unlock()
		cur.raise()
		return
	}
	defer c.mu.Unlock()
	w, err := c.create()
	if err != nil {
		c.log.Error("创建主窗口失败", "error", err.Error())
		return
	}
	c.cur = w
}

// closing 是 WindowClosing 钩子的决策：返回 true 表示取消这次关闭。
func (c *windowCtl) closing(w *managedWindow) (cancel bool) {
	if c.quitting.Load() {
		return false
	}
	if c.closeMode == closeHide {
		w.hide()
		return true
	}
	c.mu.Lock()
	if c.cur == w {
		c.cur = nil
	}
	c.mu.Unlock()
	return false
}

// BeginQuit 在真正退出前调用：此后关窗全部放行，Show 不再创建窗口。
func (c *windowCtl) BeginQuit() { c.quitting.Store(true) }
