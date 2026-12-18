package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xiaoapple0/duohelm/kernel/internal/api"
	"github.com/xiaoapple0/duohelm/kernel/internal/remote"
)

// 本文件是远程网页管理（Issue #86 R3a-2）的 daemon 装配与热生效控制器 [remoteController]：
//
//   - 它是 kernel/internal/remote 各层（Auth / Security / Reauth / Passkeys / Server / TLS）与监听器之间唯一的装配点：
//     remote 包本身不决定何时启停、不读 remote_settings（见 remote.Server 的文档）。
//   - 配置的唯一真相源是 remote_settings 表（由 remote.Store 经本机 RemoteAdminService 写入，R3b）。控制器只“读配置并让监听器与之一致”：
//     [remoteController.Start]（daemon 启动时，enabled == 1 才监听）、[remoteController.Reconfigure]（配置变更后调用，无需重启 daemon）、
//     [remoteController.Stop] / [remoteController.Close]（停用与停机）。
//   - 每次启动都新建一套内存状态（配对链接、授权令牌、本机确认码、Passkey 挑战、限速计数）与一个独立的流级 context：
//     停止时取消该 context 让 WatchEvents 等长流结束、关闭监听器与全部连接并丢弃上述内存状态，所以“断开活跃长流与会话”不会遗留任何东西；
//     库里已配对的设备及其 Cookie 不受影响（重新启用后继续有效，要让设备失效须吊销它）。
//   - 本控制器**不**挂在任何远程端口上：远程端口只有 KernelService 与 remote.Server 的远程专用接口，没有启停入口。

const (
	// defaultRemoteRiskLogInterval 是监听非回环地址时重复记录风险日志的间隔。
	defaultRemoteRiskLogInterval = 10 * time.Minute
	// defaultRemoteStopTimeout 是停止远程服务时等待进行中请求结束的上限；到期强制关闭剩余连接。
	defaultRemoteStopTimeout = 10 * time.Second
)

var (
	// errRemoteRunning 表示远程服务已在运行（Start 不重复启动；改配置用 Reconfigure）。
	errRemoteRunning = errors.New("远程管理服务已在运行")
	// errRemoteNotRunning 表示远程服务当前没有监听（未启用或启动失败），无法生成配对链接与确认码。
	errRemoteNotRunning = errors.New("远程管理服务未运行")
	// errRemoteClosed 表示控制器已随 daemon 停机关闭，不再接受启停。
	errRemoteClosed = errors.New("远程管理控制器已关闭")
)

// remoteAuditInjector 实现 [remote.AuditInjector]：把远程审计上下文（client = web、device_id、role、remote_addr、reauth_*）
// 注入控制 API 的审计元数据，使 plugin.* 与 kernel.halt / kernel.resume 审计带上这些字段。客户端类型固定为认证中间件给出的值，不信任请求头自报。
func remoteAuditInjector(ctx context.Context, info remote.AuditInfo) context.Context {
	return api.WithAuditMeta(api.WithClient(ctx, info.Client), info.Meta())
}

// remoteControllerOptions 是 [newRemoteController] 的参数。
type remoteControllerOptions struct {
	// Store 读取 remote_settings；不能为空。
	Store *remote.Store
	// DataDir 是数据目录（auto_ca 模式的 CA 与服务端证书放在其下的私有子目录）。
	DataDir string
	// Clock 取当前时间（限速窗口、令牌与证书有效期）；nil 为 remote.SystemClock。
	Clock remote.Clock
	// Logger 记录启停、风险提示与内部错误；nil 为 slog.Default()。日志不含 Cookie、令牌、确认码与口令。
	Logger *slog.Logger
	// NewAPI 构造 KernelService 的无 guard handler（api.NewServiceHandler）。streamCtx 被取消时经它打开的服务端流必须结束：
	// 控制器每次启动传入新的 streamCtx，停止时先取消它，所以停止只影响远程端口上的流，不影响本机回环控制 API。
	NewAPI func(streamCtx context.Context) (path string, h http.Handler)
	// Inject 把远程审计上下文注入控制 API（client = web、device_id、role、remote_addr、reauth_*）；nil 时审计不带这些字段。
	Inject remote.AuditInjector
	// Secrets 是可延迟解锁的密钥库；nil 表示没有（远程解锁接口返回 failed_precondition）。
	Secrets remote.SecretsUnlocker
	// RiskLogInterval 是非回环监听时重复记录风险日志的间隔；0 取 [defaultRemoteRiskLogInterval]。
	RiskLogInterval time.Duration
	// StopTimeout 是停止时等待进行中请求结束的上限；0 取 [defaultRemoteStopTimeout]。
	StopTimeout time.Duration
}

// remoteStatus 是 [remoteController.Status] 的快照。
type remoteStatus struct {
	Running bool
	// Addr 是实际监听地址（Running 时有值）。
	Addr string
	// Settings 是正在运行的实例所用的配置（Running 时有值）。
	Settings remote.Settings
	// NonLoopback 表示实际监听在非回环地址上（有网络暴露风险）。
	NonLoopback bool
	// LastError 是最近一次启动 / 重新配置失败的原因，成功启动后清空。
	LastError string
}

// remoteRun 是一次启动的全部状态；停止后整体丢弃。
type remoteRun struct {
	settings remote.Settings
	srv      *remote.Server
	tls      *remote.TLS
	auth     *remote.Auth
	reauth   *remote.Reauth
	ln       net.Listener
	addr     string

	cancelStreams context.CancelFunc
	serveDone     chan struct{}
	riskStop      chan struct{}
	riskDone      chan struct{}
	nonLoopback   bool
	serveErr      atomic.Pointer[error] // Serve 异常退出的原因（正常停止不写）
}

// remoteController 把 remote_settings 变成运行中的 HTTPS 监听器，并让它随配置热生效。并发安全：启停操作互相串行。
type remoteController struct {
	o remoteControllerOptions

	mu      sync.Mutex
	run     *remoteRun
	lastErr error
	closed  bool
}

// newRemoteController 校验 o 并构造控制器；它不读库、不监听，监听由 [remoteController.Start] 开始。
func newRemoteController(o remoteControllerOptions) (*remoteController, error) {
	switch {
	case o.Store == nil:
		return nil, errors.New("remoteController 的 Store 不能为空")
	case o.NewAPI == nil:
		return nil, errors.New("remoteController 的 NewAPI 不能为空")
	case o.DataDir == "":
		return nil, errors.New("remoteController 的 DataDir 不能为空")
	case o.RiskLogInterval < 0 || o.StopTimeout < 0:
		return nil, errors.New("remoteController 的间隔与超时不能为负")
	}
	if o.Clock == nil {
		o.Clock = remote.SystemClock
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.RiskLogInterval == 0 {
		o.RiskLogInterval = defaultRemoteRiskLogInterval
	}
	if o.StopTimeout == 0 {
		o.StopTimeout = defaultRemoteStopTimeout
	}
	return &remoteController{o: o}, nil
}

// Start 读 remote_settings：enabled == 1 才启动监听，未启用时什么都不做（默认关闭、不监听任何端口）。已在运行返回 [errRemoteRunning]。
// 读取配置失败（含行不合法 [remote.ErrCorrupt]）或启动失败都返回错误并保持停止：配置状态未知时绝不监听（Fail-Closed）。
func (c *remoteController) Start(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errRemoteClosed
	}
	if c.runningLocked() {
		return errRemoteRunning
	}
	if err := c.stopLocked(ctx); err != nil { // Serve 已异常退出的旧实例：先清理残留再按配置启动
		c.o.Logger.Warn("清理已异常退出的远程管理服务时出错，继续按配置启动", "error", err)
	}
	settings, err := c.o.Store.GetSettings(ctx)
	if err != nil {
		return c.fail(fmt.Errorf("读取远程管理配置: %w", err))
	}
	if !settings.Enabled {
		c.lastErr = nil
		return nil
	}
	return c.startLocked(settings)
}

// Stop 停止远程服务：取消活跃长流、关闭监听器与全部连接、丢弃内存里的配对链接 / 授权令牌 / 确认码 / 挑战 / 限速计数。
// 本来就没有运行时是幂等空操作。它不改 remote_settings。
func (c *remoteController) Stop(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopLocked(ctx)
}

// Close 与 [remoteController.Stop] 相同，并让控制器此后拒绝任何启动 / 重新配置（daemon 停机时用，避免与停机交错的并发请求重新打开监听）。
func (c *remoteController) Close(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.stopLocked(ctx)
}

// Reconfigure 重新读取 remote_settings 并让监听器与之一致，无需重启 daemon（本机 RemoteAdminService 在 enable / disable / 改地址 / 改证书后调用）：
//
//   - 未启用：停止（已停止则空操作）；
//   - 已启用而没有运行：启动；
//   - 已启用且配置（监听地址、TLS 模式与证书路径、允许主机）改变：先停止旧实例（断开活跃长流与连接）再按新配置启动；
//   - 配置没有变化：保持监听与会话，只立即重载证书文件（[remote.TLS.Reload]，files 模式替换证书后立即生效；失败保留旧证书并返回错误）。
//
// Fail-Closed：读取配置失败，或新配置启动失败（端口被占用、证书无效……）时旧实例已经停止，保持停止并返回错误，不会带着已被改掉的配置继续按旧配置暴露。
func (c *remoteController) Reconfigure(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errRemoteClosed
	}
	settings, err := c.o.Store.GetSettings(ctx)
	if err != nil {
		stopErr := c.stopLocked(ctx)
		return c.fail(errors.Join(fmt.Errorf("读取远程管理配置: %w", err), stopErr))
	}
	if !settings.Enabled {
		c.lastErr = nil
		return c.stopLocked(ctx)
	}
	if c.runningLocked() && sameRemoteSettings(c.run.settings, settings) {
		if err := c.run.tls.Reload(); err != nil {
			return c.fail(fmt.Errorf("重载 TLS 证书（仍使用旧证书）: %w", err))
		}
		c.lastErr = nil
		return nil
	}
	if err := c.stopLocked(ctx); err != nil {
		c.o.Logger.Warn("停止旧的远程管理服务时出错，继续按新配置启动", "error", err)
	}
	return c.startLocked(settings)
}

// Status 返回当前状态快照。
func (c *remoteController) Status() remoteStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	var st remoteStatus
	if c.lastErr != nil {
		st.LastError = c.lastErr.Error()
	}
	if r := c.run; r != nil {
		st.Running, st.Addr, st.Settings, st.NonLoopback = true, r.addr, r.settings, r.nonLoopback
		if p := r.serveErr.Load(); p != nil {
			st.Running, st.LastError = false, fmt.Sprintf("远程管理服务异常退出: %v", *p)
		}
	}
	return st
}

// CreatePairing 生成一次性配对链接令牌（供本机 RemoteAdminService.CreatePairing，R3b）。远程服务未运行时返回 [errRemoteNotRunning]：
// 没有监听器就没有人能兑换它，且令牌只存在于运行实例的内存里。
func (c *remoteController) CreatePairing(name string, role remote.Role, ttl time.Duration) (remote.PairTicket, string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.runningLocked() {
		return remote.PairTicket{}, "", errRemoteNotRunning
	}
	t, err := c.run.auth.CreatePairing(name, role, ttl)
	return t, c.run.addr, err
}

// CreateConfirmCode 生成本机一次性确认码（供本机 RemoteAdminService.CreateConfirmCode，R3b）。远程服务未运行时返回 [errRemoteNotRunning]。
func (c *remoteController) CreateConfirmCode(ttl time.Duration) (remote.ConfirmCode, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.runningLocked() {
		return remote.ConfirmCode{}, errRemoteNotRunning
	}
	return c.run.reauth.CreateConfirmCode(ttl)
}

// CACertPEM 返回运行实例的自签 CA 公钥证书 PEM（只有 auto_ca 模式有，否则 [remote.ErrNoCA]）。
func (c *remoteController) CACertPEM() ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.runningLocked() {
		return nil, errRemoteNotRunning
	}
	return c.run.tls.CACertPEM()
}

// runningLocked 报告远程服务是否正在运行：有实例且 Serve 没有异常退出。Status 的 Running、Start、Reconfigure、CreatePairing、
// CreateConfirmCode、CACertPEM 共用这一口径，Serve 异常退出后的死监听器不再签发配对链接或确认码。调用方持有 c.mu。
func (c *remoteController) runningLocked() bool {
	return c.run != nil && c.run.serveErr.Load() == nil
}

// fail 记录最近一次失败原因并原样返回。调用方已持有 c.mu。
func (c *remoteController) fail(err error) error {
	c.lastErr = err
	return err
}

// sameRemoteSettings 比较会影响监听器与证书的配置（忽略 updated_at_ns 与 enabled）。
func sameRemoteSettings(a, b remote.Settings) bool {
	return a.ListenAddr == b.ListenAddr && a.TLSMode == b.TLSMode && a.TLSCertPath == b.TLSCertPath && a.TLSKeyPath == b.TLSKeyPath &&
		slices.Equal(a.AllowedHosts, b.AllowedHosts)
}

// allowedHostsFor 返回请求 Host 的允许列表：配置的 allowed_hosts，加上监听地址里的具体主机（通配地址 0.0.0.0 / :: 除外）。
// 回环地址与 localhost 由 remote.Security 恒允许，不必列出。
func allowedHostsFor(s remote.Settings) []string {
	hosts := slices.Clone(s.AllowedHosts)
	host, port, err := net.SplitHostPort(s.ListenAddr)
	if err != nil {
		return hosts
	}
	if ip, err := netip.ParseAddr(host); err == nil && ip.IsUnspecified() {
		return hosts
	}
	return append(hosts, net.JoinHostPort(host, port))
}

// startLocked 按 settings 启动一个新实例。调用方持有 c.mu，且当前没有运行实例。任何一步失败都不留下监听器、协程或 context。
func (c *remoteController) startLocked(settings remote.Settings) (err error) {
	defer func() {
		if err != nil {
			c.lastErr = err
			c.o.Logger.Error("远程管理服务启动失败，保持停止", "listen_addr", settings.ListenAddr, "tls_mode", string(settings.TLSMode), "error", err)
		}
	}()
	if err := remote.CheckListen(settings.ListenAddr, settings.TLSMode); err != nil {
		return fmt.Errorf("远程管理监听配置不合规: %w", err)
	}
	tlsCfg, err := remote.NewTLS(remote.TLSOptions{
		ListenAddr: settings.ListenAddr, Mode: settings.TLSMode, CertPath: settings.TLSCertPath, KeyPath: settings.TLSKeyPath,
		DataDir: c.o.DataDir, Hosts: settings.AllowedHosts, Clock: c.o.Clock, Logger: c.o.Logger,
	})
	if err != nil {
		return fmt.Errorf("准备远程管理 TLS: %w", err)
	}
	auth, err := remote.NewAuth(c.o.Store, c.o.Clock, remote.AuthOptions{Logger: c.o.Logger})
	if err != nil {
		return err
	}
	hosts := allowedHostsFor(settings)
	sec, err := remote.NewSecurity(remote.SecurityOptions{
		Auth: auth, AllowedHosts: func() []string { return hosts }, InjectAudit: c.o.Inject, Logger: c.o.Logger,
	})
	if err != nil {
		return err
	}
	reauth := remote.NewReauth(c.o.Clock, auth.Limiter())
	passkeys, err := remote.NewPasskeys(c.o.Store, reauth, c.o.Clock, remote.PasskeyOptions{Logger: c.o.Logger})
	if err != nil {
		return err
	}

	streamCtx, cancelStreams := context.WithCancel(context.Background())
	apiPath, apiHandler := c.o.NewAPI(streamCtx)
	srv, err := remote.NewServer(remote.ServerOptions{
		Store: c.o.Store, Auth: auth, Security: sec, Reauth: reauth, Passkeys: passkeys,
		API: apiHandler, APIPath: apiPath, Secrets: c.o.Secrets, TLS: tlsCfg, Logger: c.o.Logger,
	})
	if err != nil {
		cancelStreams()
		return err
	}
	ln, err := net.Listen("tcp", settings.ListenAddr)
	if err != nil {
		cancelStreams()
		return fmt.Errorf("远程管理监听 %s: %w", settings.ListenAddr, err)
	}
	r := &remoteRun{
		settings: settings, srv: srv, tls: tlsCfg, auth: auth, reauth: reauth, ln: ln, addr: ln.Addr().String(),
		cancelStreams: cancelStreams, serveDone: make(chan struct{}),
		nonLoopback: nonLoopbackAddr(ln.Addr().String()),
	}
	go func() {
		defer close(r.serveDone)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			c.o.Logger.Error("远程管理服务异常退出", "error", err)
			r.serveErr.Store(&err) // 不取 c.mu：stopLocked 持锁等待本协程退出
		}
	}()
	if r.nonLoopback {
		r.riskStop, r.riskDone = make(chan struct{}), make(chan struct{})
		go c.riskLoop(r)
	}
	c.run, c.lastErr = r, nil
	c.o.Logger.Info("远程管理服务已启动", "addr", r.addr, "tls_mode", string(settings.TLSMode), "non_loopback", r.nonLoopback)
	return nil
}

// riskLoop 在监听非回环地址期间持续记录风险日志：启动时一次，之后每个间隔一次，直到 riskStop 关闭或 Serve 退出。
func (c *remoteController) riskLoop(r *remoteRun) {
	defer close(r.riskDone)
	c.logRisk(r)
	t := time.NewTicker(c.o.RiskLogInterval)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			c.logRisk(r)
		case <-r.riskStop:
			return
		case <-r.serveDone: // Serve 已退出：不再对已死监听器重复提示“正在监听”
			return
		}
	}
}

func (c *remoteController) logRisk(r *remoteRun) {
	c.o.Logger.Warn("安全风险：远程管理正监听在非回环地址，同一网络中的其他设备可以连接它；请只在可信网络（Tailscale / WireGuard / 受控局域网）中使用，并及时吊销不再使用的设备",
		"addr", r.addr, "tls_mode", string(r.settings.TLSMode))
}

// stopLocked 停止当前实例。调用方持有 c.mu。顺序：先取消流级 context（长流立即结束）→ 停风险日志 → 优雅关闭 HTTP 服务（到期强制关闭）→ 等服务协程退出。
func (c *remoteController) stopLocked(ctx context.Context) error {
	r := c.run
	if r == nil {
		return nil
	}
	c.run = nil
	r.cancelStreams()
	if r.riskStop != nil {
		close(r.riskStop)
		<-r.riskDone
	}
	var errs []error
	sctx, cancel := context.WithTimeout(ctx, c.o.StopTimeout)
	defer cancel()
	if err := r.srv.Shutdown(sctx); err != nil {
		errs = append(errs, fmt.Errorf("关闭远程管理服务: %w", err))
		if cerr := r.srv.Close(); cerr != nil {
			errs = append(errs, fmt.Errorf("强制关闭远程管理服务: %w", cerr))
		}
	}
	<-r.serveDone
	c.o.Logger.Info("远程管理服务已停止", "addr", r.addr)
	return errors.Join(errs...)
}

// nonLoopbackAddr 报告 addr（host:port）是否在非回环地址上监听。口径是 Fail-Closed 的“只认回环 IP 字面量”（remote.IsLoopbackAddr）：
// 无法解析时按有风险处理，宁可多提示也不漏提示。
func nonLoopbackAddr(addr string) bool {
	loopback, err := remote.IsLoopbackAddr(addr)
	return err != nil || !loopback
}
