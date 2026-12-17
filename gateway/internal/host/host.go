package host

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	pluginv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/plugin/v1"
	"github.com/xiaoapple0/duohelm/internal/pluginipc"
	"github.com/xiaoapple0/duohelm/internal/proctree"
)

// 默认时限与阈值（与内核 supervisor 的默认取值同量级，便于两端行为一致）。
const (
	DefaultHandshakeTimeout       = 30 * time.Second
	DefaultHealthInterval         = 5 * time.Second
	DefaultHealthTimeout          = 2 * time.Second
	DefaultHealthFailureThreshold = 3
	DefaultShutdownTimeout        = 5 * time.Second
	DefaultDrainTimeout           = 2 * time.Second
)

// supportedContracts 是网关向插件声明、并据此校验清单需求的契约表（契约名 → 大版本与次版本）。
// 内核侧的同类登记表在 kernel/internal/manifest（受 R2 约束网关不能导入），这里只登记网关能转发的契约；
// 新增契约时必须同步这里。
var supportedContracts = map[string][2]uint32{
	lifecycleContract: {1, 0},
	"duohelm.echo.v1": {1, 0},
}

// Config 是 [Start] 的参数；除 PluginDir 外都可省略（零值取默认）。
type Config struct {
	// PluginDir 是插件目录（含 duohelm.toml 与预先 uv sync --frozen 准备好的 .venv），必填。
	PluginDir string
	// RuntimeDir 是会话私有目录的父目录；空为系统临时目录。
	RuntimeDir string
	// Transport 是本机传输；空为回环 TCP（与内核 supervisor 默认一致）。
	Transport pluginipc.Transport
	// GatewayVersion 作为握手请求里的 kernel_version 告知插件；空为 "dev"。
	GatewayVersion string

	HandshakeTimeout       time.Duration // 从进程拉起起算，覆盖就绪文件等待、建连与 Handshake / 首次 Health
	HealthInterval         time.Duration
	HealthTimeout          time.Duration
	HealthFailureThreshold int
	ShutdownTimeout        time.Duration
	DrainTimeout           time.Duration

	// Logger 接收宿主日志与转发的插件输出，nil 丢弃。会话 Token 在写入前已被脱敏。
	Logger *slog.Logger
	// CommandBuilder 构造尚未启动的插件命令；nil 为 [defaultCommandBuilder]（.venv 解释器）。供测试注入替身插件。
	// 返回的命令不得预设 Stdin / Stdout / Stderr / SysProcAttr，会话环境变量由宿主追加。
	CommandBuilder func(LaunchSpec) (*exec.Cmd, error)
}

func (c *Config) applyDefaults() error {
	if c.PluginDir == "" {
		return errors.New("host: PluginDir 不能为空")
	}
	abs, err := filepath.Abs(c.PluginDir) // 插件以 cmd.Dir = 插件目录 拉起，相对路径会被再解析一次
	if err != nil {
		return fmt.Errorf("host: 解析插件目录: %w", err)
	}
	c.PluginDir = abs
	if c.Transport == "" {
		c.Transport = pluginipc.TransportTCP
	}
	if _, err := pluginipc.ParseTransport(string(c.Transport)); err != nil {
		return err
	}
	if c.GatewayVersion == "" {
		c.GatewayVersion = "dev"
	}
	setDur := func(p *time.Duration, def time.Duration, name string) error {
		if *p < 0 {
			return fmt.Errorf("host: %s 不能为负", name)
		}
		if *p == 0 {
			*p = def
		}
		return nil
	}
	for _, d := range []struct {
		p    *time.Duration
		def  time.Duration
		name string
	}{
		{&c.HandshakeTimeout, DefaultHandshakeTimeout, "HandshakeTimeout"},
		{&c.HealthInterval, DefaultHealthInterval, "HealthInterval"},
		{&c.HealthTimeout, DefaultHealthTimeout, "HealthTimeout"},
		{&c.ShutdownTimeout, DefaultShutdownTimeout, "ShutdownTimeout"},
		{&c.DrainTimeout, DefaultDrainTimeout, "DrainTimeout"},
	} {
		if err := setDur(d.p, d.def, d.name); err != nil {
			return err
		}
	}
	if c.HealthFailureThreshold < 0 {
		return errors.New("host: HealthFailureThreshold 不能为负")
	}
	if c.HealthFailureThreshold == 0 {
		c.HealthFailureThreshold = DefaultHealthFailureThreshold
	}
	if c.Logger == nil {
		c.Logger = slog.New(slog.DiscardHandler)
	}
	if c.CommandBuilder == nil {
		c.CommandBuilder = defaultCommandBuilder
	}
	return nil
}

// Host 是一个已握手成功的托管插件，实现 server.Backend（并带无返回值的 Close，满足网关 CLI 的 Backend 接口）。
// 所有方法并发安全。
type Host struct {
	cfg  Config
	man  *Manifest
	name string
	log  *slog.Logger

	sess   *pluginipc.Session
	secret string // 本次会话 Token：插件可控的文本在进入日志与错误前都要脱敏
	proc   *proctree.Process

	rOut, rErr *os.File
	pumps      sync.WaitGroup

	exited  chan struct{} // 直接子进程退出后关闭
	waitErr error         // 在 exited 关闭前写入

	conn   *grpc.ClientConn
	client pluginv1.PluginLifecycleClient

	mu       sync.Mutex
	state    gatewayv1.HostedPluginState
	reason   string
	stopOnce sync.Once
	stopCh   chan struct{} // Stop 开始时关闭，通知监控协程退出
	monDone  chan struct{} // 监控协程退出后关闭

	// teardownMu 串行化收尾；shutdownTried / cleaned 只在它保护下读写。
	teardownMu    sync.Mutex
	shutdownTried bool
	cleaned       bool
}

// scrubbedError 是已脱敏 Token 的错误：Error() 返回净化后的文本，Unwrap 保留原始错误链（errors.Is / As 不受影响）。
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

// Start 拉起插件并完成 Handshake 与首次 Health，成功返回处于 Active 的 [Host]；失败返回错误，且没有任何进程、
// 会话目录或连接残留（清理本身失败时错误里会明确说明进程树可能残留）。ctx 只约束启动阶段，之后的生命周期由 [Host.Stop] 管理。
func Start(ctx context.Context, cfg Config) (*Host, error) {
	if ctx == nil {
		return nil, errors.New("host: ctx 不能为 nil")
	}
	if err := cfg.applyDefaults(); err != nil {
		return nil, err
	}
	man, err := LoadManifest(cfg.PluginDir)
	if err != nil {
		return nil, err
	}
	cmd, err := cfg.CommandBuilder(LaunchSpec{PluginDir: cfg.PluginDir, Manifest: man})
	switch {
	case err != nil:
		return nil, err
	case cmd == nil:
		return nil, errors.New("host: CommandBuilder 返回了空命令")
	case cmd.Stdin != nil || cmd.Stdout != nil || cmd.Stderr != nil || cmd.SysProcAttr != nil:
		return nil, errors.New("host: CommandBuilder 不得设置 Stdin / Stdout / Stderr / SysProcAttr")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	h := &Host{
		cfg: cfg, man: man, name: filepath.Base(cfg.PluginDir),
		state: gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_STARTING, reason: "正在启动",
		exited: make(chan struct{}), stopCh: make(chan struct{}), monDone: make(chan struct{}),
	}
	h.log = cfg.Logger.With("plugin", h.name)

	h.sess, err = pluginipc.NewSession(cfg.Transport, cfg.RuntimeDir)
	if err != nil {
		return nil, fmt.Errorf("host: 创建通信会话: %w", err)
	}
	h.secret = h.sess.Token().Reveal()
	base := cmd.Env
	if base == nil {
		base = os.Environ()
	}
	cmd.Env = h.sess.Env(base) // 含本次会话 Token；只交给子进程，不写日志

	// 日志管道用 os.Pipe 而不是 cmd.StdoutPipe：stdout 与 stderr 各有独立读取协程，任何一个写满都不会拖住另一个，
	// 也不会因 cmd.Wait 先关管道而丢尾部输出。
	wOut, wErr, err := h.openPipes()
	if err != nil {
		h.release()
		return nil, fmt.Errorf("host: 创建日志管道: %w", err)
	}
	cmd.Stdout, cmd.Stderr = wOut, wErr

	start := time.Now()
	// 进程树的生命周期不绑定 ctx：Stop 要先走优雅的 Shutdown，不能在 ctx 取消时被 proctree 立即强杀。
	h.proc, err = proctree.Start(context.Background(), cmd)
	_ = wOut.Close() // 子进程已持有自己的副本；父进程不关闭写端就读不到 EOF
	_ = wErr.Close()
	if err != nil {
		h.release()
		return nil, fmt.Errorf("host: 拉起插件进程: %w", err)
	}
	// Wait 协程先于任何可能失败的步骤启动：teardown 里的 <-h.exited 因此总有人会关闭它。
	go func() {
		h.waitErr = h.proc.Wait()
		close(h.exited)
	}()
	h.pumps.Go(func() { pump(h.rOut, maxLogLine, h.secret, logEmitter(h.log, "stdout")) })
	h.pumps.Go(func() { pump(h.rErr, maxLogLine, h.secret, logEmitter(h.log, "stderr")) })

	if err := h.handshake(ctx, start); err != nil {
		if terr := h.teardown(false); terr != nil {
			err = fmt.Errorf("%w；且进程树清理失败，插件进程可能残留: %v", err, terr)
		}
		h.mu.Lock()
		h.state, h.reason = gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_FAILED, err.Error()
		h.mu.Unlock()
		return nil, err
	}
	h.setState(gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE, "握手成功")
	go h.monitor()
	h.log.Info("插件已托管", "plugin_id", man.PluginID, "plugin_version", man.Version, "pid", h.proc.PID())
	return h, nil
}

func (h *Host) openPipes() (wOut, wErr *os.File, err error) {
	var rOut, rErr *os.File
	closeAll := func() {
		for _, f := range []*os.File{rOut, wOut, rErr, wErr} {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	if rOut, wOut, err = os.Pipe(); err != nil {
		return nil, nil, err
	}
	if rErr, wErr, err = os.Pipe(); err != nil {
		closeAll()
		return nil, nil, err
	}
	h.rOut, h.rErr = rOut, rErr
	return wOut, wErr, nil
}

// release 释放进程尚未被拉起时的资源。
func (h *Host) release() {
	for _, f := range []*os.File{h.rOut, h.rErr} {
		if f != nil {
			_ = f.Close()
		}
	}
	if err := h.sess.Close(); err != nil {
		h.log.Warn("清理会话目录失败", "error", err)
	}
}

// fail 包装并脱敏一个启动阶段的错误。
func (h *Host) fail(format string, a ...any) error {
	err := fmt.Errorf(format, a...)
	return &scrubbedError{msg: sanitizeText(err.Error(), h.secret), err: err}
}

// handshake 等待就绪文件、建连并完成 Handshake 校验与首次 Health。时限从进程拉起（start）起算。
func (h *Host) handshake(ctx context.Context, start time.Time) error {
	hctx, cancel := context.WithDeadline(ctx, start.Add(h.cfg.HandshakeTimeout))
	defer cancel()

	conn, err := h.sess.Dial(hctx, pluginipc.ReadyWait{Exited: h.exited})
	if err != nil {
		return h.classify(ctx, hctx, "等待插件就绪", err)
	}
	h.conn = conn
	client := pluginv1.NewPluginLifecycleClient(conn)
	resp, err := client.Handshake(hctx, h.handshakeRequest())
	if err != nil {
		return h.classify(ctx, hctx, "Handshake", err)
	}
	if err := validateHandshake(h.man, resp); err != nil {
		return h.fail("host: %w", err)
	}
	hr, err := client.Health(hctx, &pluginv1.HealthRequest{})
	switch {
	case err != nil:
		return h.classify(ctx, hctx, "首次 Health", err)
	case !hr.GetReady():
		return h.fail("host: 插件握手后首次 Health 未就绪: %s", hr.GetStatusMessage())
	}
	h.client = client
	return nil
}

func (h *Host) handshakeRequest() *pluginv1.HandshakeRequest {
	contracts := make(map[string]string, len(supportedContracts))
	for name, v := range supportedContracts {
		contracts[name] = fmt.Sprintf("%d.%d.0", v[0], v[1])
	}
	return &pluginv1.HandshakeRequest{ContractVersion: lifecycleContract, KernelVersion: h.cfg.GatewayVersion, KernelContracts: contracts}
}

// classify 把启动阶段的错误归类并附上进程退出信息。
func (h *Host) classify(ctx, hctx context.Context, what string, err error) error {
	switch {
	case ctx.Err() != nil:
		return h.fail("host: 启动被取消（%s）: %w", what, ctx.Err())
	case errors.Is(err, pluginipc.ErrPluginExited):
		return h.fail("host: %s时插件进程已退出（%s）", what, h.exitInfo())
	case errors.Is(err, pluginipc.ErrInvalidEndpoint), errors.Is(err, pluginipc.ErrInvalidReadyFile):
		return h.fail("host: %s: 插件的就绪声明不合法: %w", what, err)
	case status.Code(err) == codes.Unauthenticated:
		return h.fail("host: %s被拒绝（Token 鉴权失败）: %w", what, err)
	case hctx.Err() != nil || status.Code(err) == codes.DeadlineExceeded:
		return h.fail("host: 握手超时（%v）：%s: %w", h.cfg.HandshakeTimeout, what, err)
	}
	select {
	case <-h.exited:
		return h.fail("host: %s时插件进程已退出（%s）: %w", what, h.exitInfo(), err)
	default:
	}
	return h.fail("host: %s: %w", what, err)
}

func (h *Host) exitInfo() string {
	<-h.exited
	if h.waitErr == nil {
		return "退出码 0"
	}
	return h.waitErr.Error()
}

// validateHandshake 校验插件自报的身份与契约，任何不符都返回错误（fail closed）：
// plugin_id、plugin_version 必须与清单逐字相等；contract_version 必须是主生命周期契约名；清单声明的每份契约都必须被网关登记，
// 且插件在 contract_versions 里报告的版本是合法 SemVer、大版本同时等于清单需求与网关登记、次版本不低于清单需求。
// 插件多报的契约被忽略。
func validateHandshake(m *Manifest, resp *pluginv1.HandshakeResponse) error {
	if resp == nil {
		return errors.New("握手响应为空")
	}
	var errs []error
	if got := resp.GetPluginId(); got != m.PluginID {
		errs = append(errs, fmt.Errorf("plugin_id 不符：清单 %q，插件报告 %q", m.PluginID, got))
	}
	if got := resp.GetPluginVersion(); got != m.Version {
		errs = append(errs, fmt.Errorf("plugin_version 不符：清单 %q，插件报告 %q", m.Version, got))
	}
	if got := resp.GetContractVersion(); got != lifecycleContract {
		errs = append(errs, fmt.Errorf("contract_version 不符：期望 %q，插件报告 %q", lifecycleContract, got))
	}
	reported := resp.GetContractVersions()
	for _, req := range m.Contracts {
		raw, ok := reported[req.Name]
		if !ok {
			errs = append(errs, fmt.Errorf("插件没有报告清单声明的契约 %s", req.Name))
			continue
		}
		maj, min, err := parseSemVerMajorMinor(raw)
		if err != nil {
			errs = append(errs, fmt.Errorf("契约 %s 的版本 %q 不合法：%w", req.Name, raw, err))
			continue
		}
		have, ok := supportedContracts[req.Name]
		switch {
		case !ok:
			errs = append(errs, fmt.Errorf("网关不支持契约 %s", req.Name))
		case maj != have[0]:
			errs = append(errs, fmt.Errorf("契约 %s：插件实现 %s，网关提供 %d.%d，大版本不一致", req.Name, raw, have[0], have[1]))
		case maj != req.Major:
			errs = append(errs, fmt.Errorf("契约 %s：插件实现 %s，清单要求大版本 %d", req.Name, raw, req.Major))
		case min < req.Minor:
			errs = append(errs, fmt.Errorf("契约 %s：插件实现 %s，低于清单要求的 ^%d.%d", req.Name, raw, req.Major, req.Minor))
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return fmt.Errorf("握手校验失败：%w", errors.Join(errs...))
}

// monitor 在 Active 期间周期 Health 探活并监视进程退出；进程退出或连续失败达阈值时转 Failed 并回收整棵进程树。
func (h *Host) monitor() {
	defer close(h.monDone)
	tick := time.NewTicker(h.cfg.HealthInterval)
	defer tick.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		select {
		case <-h.stopCh:
			cancel()
		case <-ctx.Done():
		}
	}()

	fails := 0
	for {
		select {
		case <-h.stopCh:
			return
		case <-h.exited:
			h.markFailed(fmt.Sprintf("运行期间插件进程退出（%s）", h.exitInfo()))
			return
		case <-tick.C:
		}
		hctx, hcancel := context.WithTimeout(ctx, h.cfg.HealthTimeout)
		resp, err := h.client.Health(hctx, &pluginv1.HealthRequest{})
		hcancel()
		if ctx.Err() != nil {
			return
		}
		if err == nil && resp.GetReady() {
			fails = 0
			continue
		}
		fails++
		reason := "未就绪: " + sanitizeText(resp.GetStatusMessage(), h.secret)
		if err != nil {
			reason = sanitizeText(err.Error(), h.secret)
		}
		h.log.Warn("Health 探活失败", "consecutive", fails, "threshold", h.cfg.HealthFailureThreshold, "reason", reason)
		if fails >= h.cfg.HealthFailureThreshold {
			h.markFailed(fmt.Sprintf("Health 连续 %d 次失败（最后一次：%s）", fails, reason))
			return
		}
	}
}

// markFailed 转 Failed 并回收进程树（不再自动重启，见包注释）。
func (h *Host) markFailed(reason string) {
	h.setState(gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_FAILED, reason)
	h.log.Error("托管插件失效，网关将拒绝转发到它的调用", "reason", reason)
	if err := h.teardown(false); err != nil {
		h.log.Error("回收失效插件的进程树失败，将在停机时重试", "error", err)
	}
}

func (h *Host) setState(s gatewayv1.HostedPluginState, reason string) {
	h.mu.Lock()
	h.state, h.reason = s, reason
	h.mu.Unlock()
}

// Conn 实现 server.Backend：插件处于 Active 时返回到它的连接（已附带会话 Token），否则返回错误。
// 调用方不得关闭返回的连接。
func (h *Host) Conn(ctx context.Context) (grpc.ClientConnInterface, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.state != gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_ACTIVE {
		return nil, fmt.Errorf("host: 托管插件 %s 不可用（%s）", h.name, h.state)
	}
	return h.conn, nil
}

// Plugins 实现 server.Backend：返回唯一的托管插件摘要。
func (h *Host) Plugins() []*gatewayv1.HostedPlugin {
	h.mu.Lock()
	defer h.mu.Unlock()
	return []*gatewayv1.HostedPlugin{{Name: h.name, PluginId: h.man.PluginID, PluginVersion: h.man.Version, State: h.state}}
}

// Status 返回当前状态与原因（原因已脱敏，供日志与诊断）。
func (h *Host) Status() (gatewayv1.HostedPluginState, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.state, h.reason
}

// PID 返回直接子进程（解释器或其转发器）的 pid；Windows 上它可能不等于插件里 os.getpid() 的值。
func (h *Host) PID() int { return h.proc.PID() }

// Stop 停止插件并回收全部资源：先停监控，再发 Shutdown RPC（限 ShutdownTimeout），然后无条件 Terminate 整棵进程树，
// 最后关闭连接、收尽日志并删除会话目录。可重复调用：清理失败时返回错误并保持可重试，成功后再调用直接返回 nil。
func (h *Host) Stop() error {
	h.stopOnce.Do(func() { close(h.stopCh) })
	<-h.monDone // Start 成功时监控协程必已启动
	if err := h.teardown(true); err != nil {
		h.setState(gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_FAILED, "进程树清理失败: "+err.Error())
		return err
	}
	h.setState(gatewayv1.HostedPluginState_HOSTED_PLUGIN_STATE_STOPPED, "已停止")
	return nil
}

// Close 是 [Host.Stop] 的无返回值形式（网关 CLI 的 Backend 接口要求）；清理失败记入日志。
func (h *Host) Close() {
	if err := h.Stop(); err != nil {
		h.log.Error("停止托管插件失败，进程树可能残留", "error", err)
	}
}

// teardown 收尾本次拉起的全部资源，可重试：
//  1. graceful 且已握手（且尚未试过）：发 Shutdown RPC，并在 ShutdownTimeout 内等进程退出；
//  2. proctree.Terminate(0) 无条件收尾（失败重试一次），仍失败则返回错误，资源保持武装，下次调用继续；
//  3. 进程树确认退出后：等 Wait 协程、关闭连接、收尽日志读取协程、删除会话目录。
func (h *Host) teardown(graceful bool) error {
	h.teardownMu.Lock()
	defer h.teardownMu.Unlock()
	if h.cleaned {
		return nil
	}
	if graceful && h.client != nil && !h.shutdownTried {
		h.shutdownTried = true
		h.shutdown()
	}
	var err error
	for range 2 {
		if err = h.proc.Terminate(0); err == nil {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("host: 进程树清理失败: %w", err)
	}
	<-h.exited
	if h.conn != nil {
		_ = h.conn.Close()
	}
	h.drain()
	if err := h.sess.Close(); err != nil {
		h.log.Warn("清理会话目录失败", "error", err)
	}
	h.cleaned = true
	return nil
}

// shutdown 发 Shutdown RPC，并在 ShutdownTimeout 内等进程自行退出；超时由调用方的 Terminate 兜底强杀。
func (h *Host) shutdown() {
	sctx, cancel := context.WithTimeout(context.Background(), h.cfg.ShutdownTimeout)
	defer cancel()
	grace := max(int64(1), int64((h.cfg.ShutdownTimeout+time.Millisecond-1)/time.Millisecond))
	if _, err := h.client.Shutdown(sctx, &pluginv1.ShutdownRequest{GracePeriodMs: grace}); err != nil {
		h.log.Warn("Shutdown RPC 失败，将强制终止进程树", "error", sanitizeText(err.Error(), h.secret))
		return
	}
	select {
	case <-h.exited:
	case <-sctx.Done():
		h.log.Warn("插件未在 Shutdown 时限内退出，将强制终止进程树", "timeout", h.cfg.ShutdownTimeout)
	}
}

// drain 等日志读取协程读到管道 EOF（进程树已回收，写端都已关闭，通常立刻返回）。
// 超过 DrainTimeout 说明有逃出进程树的孙进程仍持有管道：关闭读端放弃，不让清理无限等待。
func (h *Host) drain() {
	done := make(chan struct{})
	go func() { h.pumps.Wait(); close(done) }()
	t := time.NewTimer(h.cfg.DrainTimeout)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
		h.log.Warn("等待插件输出读取协程超时，已放弃剩余输出", "timeout", h.cfg.DrainTimeout)
	}
	_ = h.rOut.Close()
	_ = h.rErr.Close()
}
