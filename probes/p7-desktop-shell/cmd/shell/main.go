// shell 是探针 P7 的 Wails v3 最小外壳：一个窗口 + 托盘图标（显示窗口 / 退出外壳）、关窗驻留托盘、单实例，
// 启动时保证有一个模拟内核在运行（没有就以脱离外壳生命周期的方式拉起）。用法见 ../../README.md。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/shellcore"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/web"
)

// secondInstanceExit 是第二个实例因“单实例”而退出时的退出码，检查程序据此区分它与崩溃。
const secondInstanceExit = 3

func main() {
	stateDir := flag.String("state-dir", "", "状态文件、日志与事件日志所在目录（必填，探针不使用默认路径）")
	daemonBin := flag.String("daemon-bin", "", "要拉起的 mock-daemon 路径（必填）")
	instanceID := flag.String("instance-id", "com.duohelm.probe.p7shell", "单实例标识；自动化检查用独立的值，避免与真实运行的外壳冲突")
	quitAfter := flag.Duration("quit-after", 0, "到时自行正常退出（0 表示不退出；自动化检查用它验证“外壳正常退出后内核继续运行”）")
	flag.Parse()
	if *stateDir == "" || *daemonBin == "" {
		fmt.Fprintln(os.Stderr, "必须指定 --state-dir 与 --daemon-bin")
		os.Exit(2)
	}
	evlog := shellcore.NewEventLog(*stateDir)
	evlog.Emit("shell-start", map[string]any{"os": runtime.GOOS, "args": os.Args[1:]})

	var (
		window   *application.WebviewWindow
		quitting atomic.Bool
	)
	showWindow := func() {
		if window == nil {
			return
		}
		window.Show()
		window.Restore()
		window.Focus()
	}
	app := application.New(application.Options{
		Name:        "DuoHelm Probe P7",
		Description: "探针 P7：桌面外壳可行性验证",
		Assets:      application.AssetOptions{Handler: application.BundledAssetFileServer(web.Files)},
		Mac:         application.MacOptions{ActivationPolicy: application.ActivationPolicyRegular},
		// WebView2 的用户数据目录默认在 %APPDATA%\<exe 名>（真实用户目录），探针一律放进 --state-dir。
		Windows: application.WindowsOptions{WebviewUserDataPath: filepath.Join(*stateDir, "webview2")},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: *instanceID,
			ExitCode: secondInstanceExit,
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				evlog.Emit("second-instance", map[string]any{"args": data.Args})
				showWindow() // 第二次启动时激活已运行的外壳
			},
		},
	})

	window = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name: "main", Title: "DuoHelm 探针 P7", Width: 900, Height: 600, URL: "/",
	})
	// 关窗驻留托盘：取消关闭、只隐藏（P7c 再对照“销毁 WebView”的内存）；真正退出时（quitting）放行。
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		if quitting.Load() {
			return
		}
		e.Cancel()
		window.Hide()
		evlog.Emit("window-hidden", nil)
	})
	quit := func() {
		quitting.Store(true)
		evlog.Emit("quit", nil)
		app.Quit()
	}

	tray := app.SystemTray.New()
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(icons.SystrayMacTemplate)
	}
	tray.SetTooltip("DuoHelm 探针 P7")
	menu := application.NewMenu()
	menu.Add("显示窗口").OnClick(func(*application.Context) { showWindow() })
	menu.Add("退出外壳").OnClick(func(*application.Context) { quit() })
	tray.SetMenu(menu)
	tray.OnClick(showWindow)

	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		evlog.Emit("app-started", nil)
		// 单实例的第二个实例在 application.New 里就已退出，走到这里的一定是唯一实例。
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			res, err := shellcore.EnsureDaemon(ctx, shellcore.Config{StateDir: *stateDir, DaemonBin: *daemonBin, Log: evlog})
			if err != nil {
				evlog.Emit("daemon-error", map[string]any{"error": err.Error()})
				return
			}
			tray.SetTooltip(fmt.Sprintf("DuoHelm 探针 P7（内核 pid %d）", res.State.PID))
		}()
	})
	if *quitAfter > 0 {
		time.AfterFunc(*quitAfter, quit)
	}

	err := app.Run()
	evlog.Emit("app-exit", map[string]any{"error": fmt.Sprint(err)})
	if err != nil {
		log.Fatal(err)
	}
}
