package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/gateway/internal/admin"
	"github.com/xiaoapple0/duohelm/gateway/internal/auth"
	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/host"
	"github.com/xiaoapple0/duohelm/gateway/internal/server"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

const (
	// shutdownGrace 是停机时等待管理服务排空在途请求的上限。
	shutdownGrace = 5 * time.Second
	// certExpiryWarning 是服务端证书到期前开始告警的提前量。
	certExpiryWarning = 30 * 24 * time.Hour
	// probeTimeout 是启动前探测“同一数据目录下是否已有网关在运行”的连接超时。
	probeTimeout = time.Second
)

type serveFlags struct {
	listen           string
	pluginDir        string
	heartbeatTimeout time.Duration
}

func newServeCmd(g *globals, env *Env) *cobra.Command {
	var f serveFlags
	cmd := &cobra.Command{
		Use:   "serve --listen <host:port>",
		Short: "启动网关：跨机 mTLS 服务与本机回环管理服务，直到收到 SIGINT / SIGTERM",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := g.resolveDataDir(cmd, env)
			if err != nil {
				return err
			}
			if err := f.validate(); err != nil {
				return err
			}
			return runServe(cmd.Context(), env, dir, f)
		},
	}
	cmd.Flags().StringVar(&f.listen, "listen", "", "跨机 mTLS 监听地址 host:port（必填；网关不提供默认的监听地址，也没有明文模式）")
	cmd.Flags().StringVar(&f.pluginDir, "plugin-dir", "", "托管的插件目录（如 plugins/sim-echo，须已 uv sync --frozen 准备好 .venv）；省略时使用进程内模拟回声后端")
	cmd.Flags().DurationVar(&f.heartbeatTimeout, "heartbeat-timeout", server.DefaultHeartbeatTimeout, "内核心跳超时：超过它没有心跳即进入失联保护")
	return cmd
}

func (f serveFlags) validate() error {
	if strings.TrimSpace(f.listen) == "" {
		return usagef("缺少 --listen（跨机 mTLS 监听地址，例如 0.0.0.0:7443）")
	}
	host, port, err := net.SplitHostPort(f.listen)
	if err != nil {
		return usagef("--listen %q 不是 host:port 形式: %v", f.listen, err)
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || strconv.FormatUint(n, 10) != port {
		return usagef("--listen %q 的端口必须是 0 到 65535 的十进制整数", f.listen)
	}
	if strings.ContainsAny(host, " \t\r\n") {
		return usagef("--listen %q 的主机部分含空白字符", f.listen)
	}
	if f.heartbeatTimeout <= 0 {
		return usagef("--heartbeat-timeout 必须大于 0")
	}
	return nil
}

// defaultBackend 按 --plugin-dir 选择转发后端：省略时是进程内模拟回声后端（不启动任何子进程）；指定时由
// gateway/internal/host 真实托管该目录下的插件子进程（要求预先 uv sync --frozen 准备好 .venv，缺失是明确的启动错误，
// 不会悄悄退回回声后端让人误以为插件已被托管）。ctx 约束启动阶段（含等待握手），停机时 Close 回收整棵进程树。
func defaultBackend(ctx context.Context, pluginDir string, log *slog.Logger, version string) (Backend, error) {
	if pluginDir == "" {
		return server.NewEchoBackend(), nil
	}
	h, err := host.Start(ctx, host.Config{PluginDir: pluginDir, GatewayVersion: version, Logger: log})
	if err != nil {
		return nil, fmt.Errorf("托管插件 %s: %w", pluginDir, err)
	}
	return h, nil
}

// runServe 装配并运行网关，直到 ctx 取消或任一服务异常退出；返回前一定关闭所有监听器与状态文件。
func runServe(ctx context.Context, env *Env, dir string, f serveFlags) error {
	log := slog.New(slog.NewTextHandler(env.Stderr, nil))
	clock := env.Clock
	if clock == nil {
		clock = gwcrypto.SystemClock
	}
	if err := checkNotRunning(dir); err != nil {
		return err
	}
	st, err := state.Open(dir)
	if err != nil {
		return fmt.Errorf("打开数据目录: %w", err)
	}
	id, err := st.LoadOrCreateIdentity(state.DefaultCommonName, clock)
	if err != nil {
		return fmt.Errorf("加载网关身份: %w", err)
	}
	if left := id.NotAfter.Sub(clock.Now()); left < certExpiryWarning {
		log.Warn("网关服务端证书即将到期或已到期，到期后只能重新配对", "not_after", id.NotAfter.UTC(), "remaining", left.Round(time.Hour))
	}
	g, err := guard.New(st, clock)
	if err != nil {
		return err
	}
	safety, err := server.New(server.Config{Guard: g, Clock: clock, HeartbeatTimeout: f.heartbeatTimeout})
	if err != nil {
		return err
	}
	pairing, err := auth.NewPairing(auth.PairingConfig{ServerFingerprint: id.Fingerprint, CACertPEM: id.CACertPEM, Peers: st, Clock: clock})
	if err != nil {
		return err
	}
	tlsCfg, err := auth.NewServerTLSConfig(id.Certificate, st, pairing, gwcrypto.WithClock(clock))
	if err != nil {
		return fmt.Errorf("构造 TLS 配置: %w", err)
	}
	newBackend := env.NewBackend
	if newBackend == nil {
		newBackend = func(pluginDir string) (Backend, error) { return defaultBackend(ctx, pluginDir, log, env.Version) }
	}
	backend, err := newBackend(f.pluginDir)
	if err != nil {
		return err
	}
	defer backend.Close()

	gw, err := server.NewServer(server.ServerConfig{
		Safety: safety, Pairing: pairing, Peers: st, Backend: backend, TLS: tlsCfg,
		GatewayID: id.GatewayID, Version: env.Version, Clock: clock, Logger: log,
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", f.listen)
	if err != nil {
		return fmt.Errorf("监听 %s: %w", f.listen, err)
	}
	listenAddr := ln.Addr().String()

	adm, err := admin.Serve(admin.Options{
		DataDir: dir, Pairing: pairing, Peers: st, Guard: g, Safety: safety, Plugins: backend, Isolator: gw,
		GatewayID: id.GatewayID, ServerFingerprint: id.Fingerprint, ServerCertNotAfter: id.NotAfter,
		CrossMachineAddr: listenAddr, Version: env.Version, LastHeartbeat: safety.LastHeartbeat, Clock: clock, Logger: log,
	})
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("启动本机管理服务: %w", err)
	}

	var wg sync.WaitGroup
	serveErr := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		// gRPC 的 Serve 只在 Stop 之后返回 nil；其余返回都是异常。
		serveErr <- gw.Serve(ln)
	}()
	log.Info("网关已启动", "identity", id, "listen", listenAddr, "admin", adm.Addr(), "data_dir", dir, "heartbeat_timeout", f.heartbeatTimeout)

	var runErr error
	select {
	case <-ctx.Done():
		log.Info("收到停止请求，开始停机")
	case runErr = <-serveErr:
		if runErr == nil {
			runErr = errors.New("跨机服务意外退出")
		} else {
			runErr = fmt.Errorf("跨机服务异常退出: %w", runErr)
		}
	case <-adm.Done():
		runErr = fmt.Errorf("本机管理服务异常退出: %w", errors.Join(errors.New("服务循环已退出"), adm.Err()))
	}

	// 先停管理服务（删除 gateway-api.json，之后 CLI 立即得到“未运行”），再停跨机服务（同时进入失联保护）。
	sctx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
	defer cancel()
	if err := adm.Shutdown(sctx); err != nil {
		runErr = errors.Join(runErr, fmt.Errorf("停止本机管理服务: %w", err))
	}
	gw.Stop()
	wg.Wait()
	log.Info("网关已停止")
	return runErr
}

// checkNotRunning 拒绝在已有网关运行的数据目录上再启动一个：两个进程会互相覆盖 gateway-api.json 与同一份白名单。
// 状态文件不存在、或它记录的管理地址已无人监听（上次异常退出的残留）都视为没有运行，新实例会覆盖残留文件；
// 状态文件存在但不可信也不阻止启动（新实例会原子替换它）。这是尽力而为的检查，不是锁。
func checkNotRunning(dir string) error {
	stt, err := apistate.ReadFile(dir, admin.StateFileName)
	if err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	conn, err := netguard.DialContext(ctx, "tcp", stt.Addr) // 管理地址必为回环；经 netguard 拨号，任何非回环地址在拨号前就被拒绝
	if err != nil {
		return nil
	}
	_ = conn.Close()
	return fmt.Errorf("数据目录 %s 下已有网关在运行（管理地址 %s，pid %d），请先停止它或换一个 --data-dir", dir, stt.Addr, stt.PID)
}
