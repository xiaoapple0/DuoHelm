// duohelm-desktop 是 DuoHelm 的桌面外壳（Wails v3）：单实例、托盘、关窗驻留托盘，窗口里加载嵌入的 web/ 前端。
//
// 外壳只是内核的客户端：启动时复用或拉起脱离外壳生命周期的 `duohelm daemon`（daemonctl），页面只经同源 /api/ 反向代理
// （proxy）访问内核，Token 只在外壳 Go 侧；Windows 上页面与 /api/ 由本机回环 HTTP 服务承载（loopback）以绕开 Wails
// 对流式响应的缓冲。退出外壳、关闭窗口或外壳崩溃都不会停止后台 daemon。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	"github.com/xiaoapple0/duohelm/desktop/internal/loopback"
	"github.com/xiaoapple0/duohelm/desktop/internal/proxy"
	"github.com/xiaoapple0/duohelm/web"
)

const startTimeout = time.Minute // 启动时 daemonctl.Ensure 的总期限

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

// run 返回进程退出码：0 正常，1 运行失败，2 用法错误。
func run(args []string, stdout, stderr io.Writer) int {
	exe, err := os.Executable()
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "无法确定本程序路径:", err)
		return 1
	}
	cfg, err := parseConfig(args, runtime.GOOS, filepath.Dir(exe), stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		_, _ = fmt.Fprintln(stderr, "duohelm-desktop:", err)
		return 2
	case cfg.ShowVersion:
		_, _ = fmt.Fprintln(stdout, "duohelm-desktop", version)
		return 0
	}
	log := slog.New(slog.NewTextHandler(stderr, nil))
	if err := runApp(cfg, log); err != nil {
		log.Error("外壳异常退出", "error", err.Error())
		return 1
	}
	return 0
}

// newHandler 是两种承载方式共用的路由：/api/ 交给反向代理，其余是嵌入的静态页面。
func newHandler(api, static http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, proxy.APIPrefix) {
			api.ServeHTTP(w, r)
			return
		}
		static.ServeHTTP(w, r)
	})
}

func runApp(cfg config, log *slog.Logger) error {
	// 代理一开始没有目标：启动时的 Ensure 与第一次请求触发的恢复共用同一把单飞锁，只会拉起一个内核。
	// 拉起内核放在 ApplicationStarted 之后：单实例的第二个实例在 application.New 里就已退出，不会先于它拉起内核。
	prox, err := proxy.New(proxy.Options{
		DataDir: cfg.DataDir,
		Ensure: proxy.DaemonEnsure(daemonctl.Options{
			DataDir: cfg.DataDir, DaemonBin: cfg.DaemonBin, DaemonArgs: cfg.daemonArgs(), Logger: log,
		}),
		Logger: log,
	})
	if err != nil {
		return err
	}
	defer prox.Close()

	// 页面入口：wails 模式是 Wails 源下的 "/"；loopback 模式是回环服务的一次性入口 URL（用后即焚，每次建窗口都领一把新的）。
	pageURL := func() string { return "/" }
	assets := newHandler(prox, application.BundledAssetFileServer(web.Files()))
	if cfg.ProxyMode == proxyLoopback {
		lb, err := loopback.New(loopback.Options{API: prox, Logger: log})
		if err != nil {
			return err
		}
		defer func() { _ = lb.Close() }()
		pageURL = lb.EntryURL
		assets = http.NotFoundHandler() // 窗口只加载回环服务；Wails 自己的资源源不再暴露 /api/
	}

	notify := newSystemNotifier(log)
	halt := kernelHalt(cfg.DataDir)
	var app *application.App
	ctl := &windowCtl{closeMode: cfg.CloseMode, log: log}
	ctl.create = func() (*managedWindow, error) {
		w := app.Window.NewWithOptions(application.WebviewWindowOptions{
			Name: "main", Title: "DuoHelm", Width: 1100, Height: 760, URL: pageURL(),
		})
		m := &managedWindow{
			raise: func() { w.Show(); w.Restore(); w.Focus() },
			hide:  func() { w.Hide() },
		}
		w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
			if ctl.closing(m) {
				e.Cancel()
			}
		})
		return m, nil
	}

	app = application.New(application.Options{
		Name:        "DuoHelm",
		Description: "DuoHelm 桌面外壳",
		Assets:      application.AssetOptions{Handler: assets},
		Mac:         application.MacOptions{ApplicationShouldTerminateAfterLastWindowClosed: false},
		// WebView2 的用户数据目录默认在 %APPDATA%\<exe 名>；统一放进数据目录。
		// 注意：数据目录由 daemon 以私有权限创建，所以首个窗口要等启动期 Ensure 结束后才创建（见下），避免 WebView2 先建出权限不对的数据目录。
		Windows: application.WindowsOptions{
			DisableQuitOnLastWindowClosed: true,
			WebviewUserDataPath:           filepath.Join(cfg.DataDir, "webview2"),
		},
		Linux: application.LinuxOptions{DisableQuitOnLastWindowClosed: true},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID:               uniqueID,
			OnSecondInstanceLaunch: func(application.SecondInstanceData) { ctl.Show() },
		},
	})

	quit := func() {
		ctl.BeginQuit() // 先放行 WindowClosing：hide 模式的钩子否则会取消退出带来的关窗
		app.Quit()      // 只退出外壳；后台 daemon 脱离了外壳的生命周期，不受影响
	}
	tray := app.SystemTray.New()
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(icons.SystrayMacTemplate)
	}
	tray.SetTooltip("DuoHelm")
	menu := application.NewMenu()
	menu.Add("显示窗口").OnClick(func(*application.Context) { ctl.Show() })
	menu.Add("急停").OnClick(func(*application.Context) { go runHalt(halt, notify, log) })
	menu.AddSeparator()
	menu.Add("退出外壳").OnClick(func(*application.Context) { quit() })
	tray.SetMenu(menu)
	tray.OnClick(ctl.Show)

	app.Event.OnApplicationEvent(events.Common.ApplicationStarted, func(*application.ApplicationEvent) {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
			defer cancel()
			if err := prox.Ensure(ctx); err != nil {
				// 启动等待期间用户点了“退出外壳”会取消 Ensure，那不是故障，不打错误日志也不弹通知。
				if !ctl.quitting.Load() {
					log.Error("启动内核失败", "error", err.Error())
					notify.Notify("DuoHelm 无法连接内核", "请检查 --daemon-bin 与 --plugins-dir；主窗口会自动重连。")
				}
			}
			// 无论内核是否就绪都要有窗口：前端自己处理“内核未运行”并提供启动入口。
			ctl.Enable()
			ctl.Show()
		}()
	})
	return app.Run()
}
