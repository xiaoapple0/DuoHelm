package proxy_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	"github.com/xiaoapple0/duohelm/desktop/internal/loopback"
	"github.com/xiaoapple0/duohelm/desktop/internal/proxy"
)

// 外壳替身：测试二进制自己充当“桌面外壳进程”。它做外壳 runApp 里与内核有关的全部事情——daemonctl.Ensure 拉起（或复用）真实 duohelm daemon，
// 构造同源反向代理，并同时对外提供两种承载：
//   - proxy 直连（macOS / Linux 的 Wails 资源处理器把 /api/ 交给代理的口径，这里用一个回环 HTTP 服务代替 Wails）；
//   - loopback 回环服务（Windows 的口径，带一次性入口钥匙与会话 Cookie）。
//
// 就绪后把两个入口写进就绪文件，然后一直阻塞，等测试把它强杀（硬杀，没有任何清理机会）。
// 用独立进程而不是进程内对象，是为了让“强杀外壳后 daemon 继续存活”是真实的操作系统进程关系，而不是同一进程里关闭几个服务器。

const (
	shellEnv        = "DESKTOP_E2E_SHELL" // 为 1 时本测试二进制进入 shellMain 而不是运行测试
	shellDataDirEnv = "DESKTOP_E2E_DATA_DIR"
	shellBinEnv     = "DESKTOP_E2E_DAEMON_BIN"
	shellPluginsEnv = "DESKTOP_E2E_PLUGINS_DIR"
	shellReadyEnv   = "DESKTOP_E2E_READY_FILE"

	shellEnsureTimeout = 90 * time.Second
	shellFailsafe      = 4 * time.Minute // 测试的清理出了问题时外壳替身也不会无限存活
)

// shellReady 是外壳替身写给测试的就绪信息。不含 Token。
type shellReady struct {
	ProxyAddr    string `json:"proxy_addr"`    // proxy 直连入口 127.0.0.1:<port>，路径前缀 /api/
	LoopbackAddr string `json:"loopback_addr"` // 回环服务地址
	EntryURL     string `json:"entry_url"`     // 回环服务的一次性入口 URL
	Outcome      int    `json:"outcome"`       // daemonctl.Outcome
}

func shellMain() int {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	fail := func(msg string, err error) int {
		log.Error(msg, "error", err.Error())
		return 1
	}
	dataDir := os.Getenv(shellDataDirEnv)
	readyFile := os.Getenv(shellReadyEnv)
	if dataDir == "" || readyFile == "" {
		log.Error("缺少环境变量")
		return 2
	}
	opts := daemonctl.Options{
		DataDir: dataDir, DaemonBin: os.Getenv(shellBinEnv), Logger: log,
		DaemonArgs: []string{"--plugins-dir", os.Getenv(shellPluginsEnv)},
	}
	ctx, cancel := context.WithTimeout(context.Background(), shellEnsureTimeout)
	res, err := daemonctl.Ensure(ctx, opts)
	cancel()
	if err != nil {
		return fail("拉起内核失败", err)
	}
	prox, err := proxy.New(proxy.Options{DataDir: dataDir, Initial: res, Ensure: proxy.DaemonEnsure(opts), Logger: log})
	if err != nil {
		return fail("构造代理失败", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fail("监听失败", err)
	}
	direct := &http.Server{Handler: prox, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = direct.Serve(ln) }()
	lb, err := loopback.New(loopback.Options{API: prox, Logger: log})
	if err != nil {
		return fail("构造回环服务失败", err)
	}
	info := shellReady{ProxyAddr: ln.Addr().String(), LoopbackAddr: lb.Addr(), EntryURL: lb.EntryURL(), Outcome: int(res.Outcome)}
	data, err := json.Marshal(info)
	if err != nil {
		return fail("编码就绪信息失败", err)
	}
	// 先写临时文件再改名，测试看到的就绪文件一定是完整的。
	tmp := filepath.Clean(readyFile) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fail("写就绪文件失败", err)
	}
	if err := os.Rename(tmp, readyFile); err != nil {
		return fail("改名就绪文件失败", err)
	}
	time.Sleep(shellFailsafe)
	return 0
}
