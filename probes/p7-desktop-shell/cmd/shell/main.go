// shell 是探针 P7 的 Wails v3 最小外壳：一个窗口 + 托盘图标（显示窗口 / 退出外壳）、关窗驻留托盘、单实例，
// 启动时保证有一个模拟内核在运行（没有就以脱离外壳生命周期的方式拉起）。用法见 ../../README.md。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
	"github.com/wailsapp/wails/v3/pkg/icons"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/shellcore"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/web"
)

// secondInstanceExit 是第二个实例因“单实例”而退出时的退出码，检查程序据此区分它与崩溃。
const secondInstanceExit = 3

// 页面的承载方式（--proxy-mode）。
const (
	modeWails    = "wails"    // Wails 自定义协议 / 资源处理器：页面在 Wails 的源下，/api 由资源处理器代理
	modeLoopback = "loopback" // 外壳在 127.0.0.1 上起 HTTP 服务承载页面与 /api（Wails v3.1.0 的 Windows 响应写入层只缓冲、不支持流式）
)

// 关窗驻留托盘的做法（--close-mode）。
const (
	closeHide    = "hide"    // 只隐藏窗口：WebView 与页面仍在运行
	closeDestroy = "destroy" // 销毁窗口（连同 WebView）：只留 Go 主进程与托盘，点托盘时重建窗口
)

// repeated 是可重复出现的字符串参数（--daemon-arg）。
type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, " ") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

// resolveMode 把 auto 解析成具体方式：Windows 用回环服务（Wails 在 Windows 上缓冲整个响应），其他平台用 Wails 资源处理器。
func resolveMode(flagValue string) (string, error) {
	switch flagValue {
	case "auto":
		if runtime.GOOS == "windows" {
			return modeLoopback, nil
		}
		return modeWails, nil
	case modeWails, modeLoopback:
		return flagValue, nil
	}
	return "", fmt.Errorf("--proxy-mode 只能是 auto、wails 或 loopback，得到 %q", flagValue)
}

// resolveCloseMode 校验 --close-mode。
func resolveCloseMode(v string) (string, error) {
	switch v {
	case closeHide, closeDestroy:
		return v, nil
	}
	return "", fmt.Errorf("--close-mode 只能是 hide 或 destroy，得到 %q", v)
}

// defaultDaemonBin 是 --daemon-bin 的默认值：外壳同目录下的 mock-daemon（安装包里两者同目录）。
func defaultDaemonBin() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	name := "mock-daemon"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return filepath.Join(filepath.Dir(exe), name)
}

func main() {
	stateDir := flag.String("state-dir", "", "状态文件、日志与事件日志所在目录（必填，探针不使用默认路径）")
	daemonBin := flag.String("daemon-bin", defaultDaemonBin(), "要拉起的 mock-daemon 路径（默认：外壳同目录下的 mock-daemon）")
	instanceID := flag.String("instance-id", "com.duohelm.probe.p7shell", "单实例标识；自动化检查用独立的值，避免与真实运行的外壳冲突")
	quitAfter := flag.Duration("quit-after", 0, "到时自行正常退出（0 表示不退出；自动化检查用它验证“外壳正常退出后内核继续运行”）")
	proxyMode := flag.String("proxy-mode", "auto", "页面与 /api 的承载方式：auto（Windows 用 loopback，其余用 wails）、wails、loopback")
	pageReport := flag.Duration("page-report", 0, "页面每隔多久把观察结果上报给外壳并写入事件日志（0 表示不上报；自动化检查用）")
	closeMode := flag.String("close-mode", closeDestroy, "关窗驻留托盘的做法：destroy（销毁窗口与 WebView，点托盘时重建，默认）或 hide（只隐藏窗口）")
	closeAfter := flag.Duration("close-window-after", 0, "到时模拟点击窗口关闭按钮（走与用户点击相同的关闭路径；0 表示不关；7.4 内存测量用）")
	var daemonArgs repeated
	flag.Var(&daemonArgs, "daemon-arg", "追加给每次拉起的 mock-daemon 的参数，可重复（如 --daemon-arg=--interval=1s --daemon-arg=--crash-after=8m）")
	flag.Parse()
	if *stateDir == "" || *daemonBin == "" {
		fmt.Fprintln(os.Stderr, "必须指定 --state-dir 与 --daemon-bin")
		os.Exit(2)
	}
	mode, err := resolveMode(*proxyMode)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	closing, err := resolveCloseMode(*closeMode)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	evlog := shellcore.NewEventLog(*stateDir)
	evlog.Emit("shell-start", map[string]any{"os": runtime.GOOS, "args": os.Args[1:], "proxy_mode": mode, "close_mode": closing})

	var (
		winMu      sync.Mutex // 保护 window：托盘、第二实例回调与关窗钩子在不同线程上访问它
		window     *application.WebviewWindow
		quitting   atomic.Bool
		showWindow func() // 在 application.New 之后才有窗口工厂，单实例回调先引用它
	)
	// 同源代理与探针接口：无论页面由谁承载（Wails 资源处理器或回环服务），页面看到的都是同一组 /api/、/probe/ 路径。
	// 代理一开始没有目标：启动时的 Ensure 与第一次请求触发的恢复共用同一把锁，只会拉起一个内核。
	cfg := shellcore.Config{StateDir: *stateDir, DaemonBin: *daemonBin, DaemonArgs: daemonArgs, Log: evlog}
	proxy := shellcore.NewProxy(apistate.State{}, func(ctx context.Context) (shellcore.Result, error) { return shellcore.EnsureDaemon(ctx, cfg) }, evlog)
	probe := &shellcore.ProbeAPI{Mode: mode, Proxy: proxy, Log: evlog, ReportEvery: *pageReport}
	static := application.BundledAssetFileServer(web.Files)
	if mode == modeLoopback {
		static = http.FileServerFS(web.Files)
	}
	mux := shellcore.NewMux(static, proxy, probe)

	app := application.New(application.Options{
		Name:        "DuoHelm Probe P7",
		Description: "探针 P7：桌面外壳可行性验证",
		Assets:      application.AssetOptions{Handler: mux},
		Mac:         application.MacOptions{ActivationPolicy: application.ActivationPolicyRegular, ApplicationShouldTerminateAfterLastWindowClosed: false},
		// WebView2 的用户数据目录默认在 %APPDATA%\<exe 名>（真实用户目录），探针一律放进 --state-dir。
		Windows: application.WindowsOptions{WebviewUserDataPath: filepath.Join(*stateDir, "webview2"), DisableQuitOnLastWindowClosed: true},
		// 销毁窗口后外壳要继续驻留托盘，所以关掉“最后一个窗口关闭即退出”（macOS 默认不退出）。
		Linux: application.LinuxOptions{DisableQuitOnLastWindowClosed: true},
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: *instanceID,
			ExitCode: secondInstanceExit,
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				evlog.Emit("second-instance", map[string]any{"args": data.Args})
				if showWindow != nil { // application.New 返回前（窗口工厂还没赋值）到达的转交没有窗口可激活
					showWindow() // 第二次启动时激活已运行的外壳
				}
			},
		},
	})

	// 页面入口：wails 模式是 Wails 的源下的 "/"；loopback 模式是回环服务的一次性入口 URL（换得 HttpOnly 会话 Cookie 后重定向到 "/"，
	// 用后即焚，所以每次（重）建窗口都要重新领一个）。
	pageURL := func() (string, error) { return "/", nil }
	if mode == modeLoopback {
		lb, err := shellcore.NewLoopback(mux, evlog)
		if err != nil {
			log.Fatal(err)
		}
		go func() {
			if err := lb.Serve(); err != nil {
				evlog.Emit("loopback-error", map[string]any{"error": err.Error()})
			}
		}()
		defer func() { _ = lb.Close() }()
		pageURL = lb.NewEntryURL
		evlog.Emit("loopback-listen", map[string]any{"origin": lb.Origin()})
	}
	// newWindow 创建主窗口（调用方持有 winMu）。关窗：hide 模式取消关闭、只隐藏；destroy 模式放行，窗口连同 WebView 一起销毁。
	// 真正退出时（quitting）两种模式都放行。
	newWindow := func() error {
		u, err := pageURL()
		if err != nil {
			return err
		}
		w := app.Window.NewWithOptions(application.WebviewWindowOptions{Name: "main", Title: "DuoHelm 探针 P7", Width: 900, Height: 600, URL: u})
		w.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
			if quitting.Load() {
				return
			}
			if closing == closeHide {
				e.Cancel()
				w.Hide()
				evlog.Emit("window-hidden", nil)
				return
			}
			winMu.Lock()
			if window == w {
				window = nil
			}
			winMu.Unlock()
			evlog.Emit("window-destroyed", nil)
		})
		window = w
		return nil
	}
	showWindow = func() {
		winMu.Lock()
		defer winMu.Unlock()
		if window == nil {
			if err := newWindow(); err != nil {
				evlog.Emit("window-error", map[string]any{"error": err.Error()})
				return
			}
			evlog.Emit("window-created", nil)
			return
		}
		window.Show()
		window.Restore()
		window.Focus()
	}
	winMu.Lock()
	err = newWindow()
	winMu.Unlock()
	if err != nil {
		log.Fatal(err)
	}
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
			res, err := proxy.Ensure(ctx)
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
	if *closeAfter > 0 {
		time.AfterFunc(*closeAfter, func() {
			winMu.Lock()
			w := window
			winMu.Unlock()
			if w != nil {
				w.Close() // 与用户点关闭按钮同一条路径（触发 WindowClosing 钩子）
			}
		})
	}

	err = app.Run()
	evlog.Emit("app-exit", map[string]any{"error": fmt.Sprint(err)})
	if err != nil {
		log.Fatal(err)
	}
}
