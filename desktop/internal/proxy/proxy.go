// Package proxy 是桌面外壳的同源 /api/ 反向代理（Issue #84 的 D2b）：页面只和外壳同源通信，Token 只存在于这里，
// 代理在转发时注入它，页面代码永远读不到。纯 Go，不依赖 Wails。
//
// # 转发规则
//
//   - 只接受路径前缀 /api/（区分大小写）；剥离 /api 后转发到内核的回环 IP 字面量地址（http://<addr>/...），保留查询串；
//     含 . / .. 路径段或协议升级（Upgrade）的请求被拒绝。其余路径返回 404。
//   - 转发前删除客户端带来的 Origin、Referer、Cookie、Authorization、Proxy-Authorization 与全部 Sec-Fetch-*（以及同名的其他大小写写法），
//     把 Host 改写为内核监听地址（内核按 Host 防 DNS 重绑定），再注入 Authorization: Bearer <token> 与 DuoHelm-Client: desktop。
//   - 上游传输基于 netguard.NewTransport()（只能拨回环、不读代理环境变量、不设整体超时，所以不会截断服务端流）；
//     每次转发前都再校验一次目标是合规的回环地址与 Token（apistate.State.Validate），不合规就拒绝，Token 不会发往那里。
//   - ReverseProxy.FlushInterval = -1：每次写入立即 Flush，WatchEvents 一帧一帧透传，不缓冲。
//
// # 崩溃自动恢复
//
// 自动恢复只在“当前内核由本外壳拉起（daemonctl.Started）且外壳没有收到用户停机意图（[Proxy.MarkUserStop]）”时发生：
// 复用已有内核（用户经 CLI / systemd 自行运行）退出后不会被外壳悄悄拉回，请求返回 502，由用户点击“启动”后调用 [Proxy.Ensure]。
// 满足条件、且上游连接被拒绝或中断（传输层错误，不是内核返回的 HTTP 错误）时：
//
//   - 单飞：同一时刻只有一个后台恢复在调用 [EnsureFunc]（生产里是 daemonctl.Ensure），其余失败的请求加入同一次恢复并等待；
//     每次目标更换（含 401/403 刷新）代际加一，失败请求带着自己看到的代际，代际已变就说明别人已经恢复过，直接重试而不再拉起；
//     两次恢复尝试之间至少间隔 [Options.MinRecoverInterval]（默认 500 ms，时钟可注入），间隔内的失败直接返回 502，避免崩溃循环里反复拉起；
//   - 恢复成功后，可安全重放的请求重试一次：非流式（请求 Content-Type 不是 application/connect+* 或 application/grpc*）且请求体已缓冲
//     （上限 [MaxBodyBytes]），并且失败发生在拨号阶段（请求一定没有发出）或方法为 GET / HEAD；重试仍失败不再恢复也不再重试。
//     流式请求与无法确认未送达的请求返回 502（Connect 码 unavailable），由前端重连 / 重新发起；
//   - 内核返回 401 / 403（多半是内核被别人重启、换了 Token 或端口）时只重读 api.json 更新目标，不拉起内核，也不重试当次请求（原响应原样返回），下一次请求使用新目标。
//     新目标若不是同一个内核（PID 或启动时刻不同），就不再算本外壳拉起的，之后的崩溃不会自动恢复。
//
// # 错误与保密
//
// 代理自己产生的错误一律是 Connect 风格 JSON（{"code":"unavailable","message":"..."}），文案固定，不含 Token、数据目录路径或底层错误文本
// （那些只写日志，而日志同样不含 Token）。内核自己的响应（含 401 / 403）原样透传。
package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

const (
	// APIPrefix 是页面同源下被反向代理到内核的路径前缀；转发时去掉 "/api"（保留其后的斜杠）。
	APIPrefix = "/api/"
	// MaxBodyBytes 是非流式请求体的缓冲上限（与内核的请求消息上限一致）；超过返回 413。
	MaxBodyBytes = 1 << 20
	// DefaultMinRecoverInterval 是两次恢复尝试之间的默认最小间隔。
	DefaultMinRecoverInterval = 500 * time.Millisecond
	// DefaultRecoverTimeout 是单次恢复（daemonctl.Ensure）的默认总期限。
	DefaultRecoverTimeout = 30 * time.Second
)

// EnsureFunc 保证有可连接的内核并返回它的状态（生产里是 [DaemonEnsure]，测试里可注入）。
type EnsureFunc func(ctx context.Context) (daemonctl.Result, error)

// DaemonEnsure 返回调用 daemonctl.Ensure 的 [EnsureFunc]。
func DaemonEnsure(opts daemonctl.Options) EnsureFunc {
	return func(ctx context.Context) (daemonctl.Result, error) { return daemonctl.Ensure(ctx, opts) }
}

// Options 是 [New] 的参数。
type Options struct {
	// DataDir 是数据目录，401 / 403 后据此重读 api.json；空表示 [apistate.DefaultDataDir]，纯空白是错误。
	DataDir string
	// Initial 是外壳启动时 daemonctl.Ensure 的结果，作为初始目标；零值表示还没有目标（请求返回 503，直到 [Proxy.Ensure] 成功）。
	Initial daemonctl.Result
	// Ensure 用于崩溃恢复与 [Proxy.Ensure]；nil 表示不做任何恢复。
	Ensure EnsureFunc
	// Clock 是恢复节流使用的时钟；nil 为 [SystemClock]。
	Clock Clock
	// MinRecoverInterval 是两次恢复尝试之间的最小间隔，0 表示 [DefaultMinRecoverInterval]，负数是错误。
	MinRecoverInterval time.Duration
	// RecoverTimeout 是单次恢复的总期限，0 表示 [DefaultRecoverTimeout]，负数是错误。
	RecoverTimeout time.Duration
	// Logger 记录恢复与切换（不含 Token）；nil 表示 slog.Default()。
	Logger *slog.Logger

	// 以下字段只供测试注入。
	//
	// transport 替换上游传输；nil 表示 netguard.NewTransport()。
	transport http.RoundTripper
	// readState 替换 401 / 403 后重读状态文件用的 apistate.Read。
	readState func(dir string) (apistate.State, error)
	// onWait 在自动恢复的请求即将等待一次恢复完成（自己发起或加入别人的）之前调用，测试用它确定性地等到所有并发请求都已就位。
	onWait func()
}

// target 是当前的内核目标。
type target struct {
	ok    bool
	state apistate.State
	owned bool // 内核由本外壳拉起
}

// Status 是代理当前状态的快照（不含 Token 与地址），供外壳决定状态栏如何显示。
type Status struct {
	Connected   bool   // 有可用的目标
	Owned       bool   // 当前内核由本外壳拉起（崩溃时允许自动恢复）
	UserStopped bool   // 已收到用户停机意图（自动恢复被禁用，直到 [Proxy.Ensure] 成功）
	Recovering  bool   // 正在恢复
	Generation  uint64 // 目标代际：每次更换目标加一
}

// Proxy 是同源 /api/ 反向代理，实现 http.Handler，可并发使用。用完调用 [Proxy.Close]。
type Proxy struct {
	dataDir        string
	ensure         EnsureFunc
	clock          Clock
	minInterval    time.Duration
	recoverTimeout time.Duration
	log            *slog.Logger
	rt             http.RoundTripper
	readState      func(string) (apistate.State, error)
	onWait         func()
	rp             *httputil.ReverseProxy

	baseCtx context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup

	mu          sync.Mutex
	cur         target
	gen         uint64
	userStopped bool
	closed      bool
	flight      *flight   // 正在进行的恢复
	attempted   bool      // 是否已有过恢复尝试
	lastEnd     time.Time // 上一次恢复尝试的结束时刻
	lastErr     error     // 上一次恢复尝试的结果（成功为 nil）
}

// New 构造代理。
func New(opts Options) (*Proxy, error) {
	switch {
	case opts.MinRecoverInterval < 0:
		return nil, errors.New("proxy: MinRecoverInterval 不能为负")
	case opts.RecoverTimeout < 0:
		return nil, errors.New("proxy: RecoverTimeout 不能为负")
	case opts.DataDir != "" && strings.TrimSpace(opts.DataDir) == "":
		return nil, errors.New("proxy: 数据目录不能为空白")
	}
	p := &Proxy{
		dataDir: opts.DataDir, ensure: opts.Ensure, clock: opts.Clock, log: opts.Logger,
		minInterval: opts.MinRecoverInterval, recoverTimeout: opts.RecoverTimeout,
		rt: opts.transport, readState: opts.readState, onWait: opts.onWait,
	}
	if p.dataDir == "" {
		dir, err := apistate.DefaultDataDir()
		if err != nil {
			return nil, err
		}
		p.dataDir = dir
	}
	if p.clock == nil {
		p.clock = SystemClock
	}
	if p.minInterval == 0 {
		p.minInterval = DefaultMinRecoverInterval
	}
	if p.recoverTimeout == 0 {
		p.recoverTimeout = DefaultRecoverTimeout
	}
	if p.log == nil {
		p.log = slog.Default()
	}
	if p.rt == nil {
		p.rt = netguard.NewTransport()
	}
	if p.readState == nil {
		p.readState = apistate.Read
	}
	if opts.Initial.Outcome != 0 || opts.Initial.State != (apistate.State{}) {
		if err := opts.Initial.State.Validate(); err != nil {
			return nil, fmt.Errorf("proxy: 初始目标不合规: %w", err)
		}
		p.cur = target{ok: true, state: opts.Initial.State, owned: opts.Initial.Outcome == daemonctl.Started}
		p.gen = 1
	}
	p.baseCtx, p.cancel = context.WithCancel(context.Background())
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Path = strings.TrimPrefix(pr.In.URL.Path, "/api") // 校验过前缀是 /api/，结果以 "/" 开头
			pr.Out.URL.RawPath = ""
		},
		Transport:     &upstream{p: p},
		FlushInterval: -1, // 每次写入立即 Flush：已知 Content-Length 的响应也不会被攒着
		ErrorLog:      slog.NewLogLogger(p.log.Handler(), slog.LevelWarn),
		ErrorHandler:  p.handleError,
	}
	return p, nil
}

// Close 停止后台恢复并等待它退出。之后的请求不再触发恢复。
func (p *Proxy) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
	if c, ok := p.rt.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// Status 返回当前状态的快照。
func (p *Proxy) Status() Status {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Status{Connected: p.cur.ok, Owned: p.cur.ok && p.cur.owned, UserStopped: p.userStopped, Recovering: p.flight != nil, Generation: p.gen}
}

// MarkUserStop 记录用户主动停机的意图：此后崩溃不再自动恢复，直到 [Proxy.Ensure] 成功。
func (p *Proxy) MarkUserStop() {
	p.mu.Lock()
	p.userStopped = true
	p.mu.Unlock()
}

// ServeHTTP 只处理 /api/ 下的请求。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case !strings.HasPrefix(r.URL.Path, APIPrefix):
		writeError(w, errNotAPIPath)
		return
	case hasDotSegment(r.URL.Path):
		writeError(w, errBadPath)
		return
	case r.Header.Get("Upgrade") != "":
		writeError(w, errUpgrade)
		return
	}
	replayable := false
	if !isStreaming(r) {
		// 非流式请求的请求体先读进内存（Connect 一元请求都很小）：恢复内核后要把同一个请求重发一次。
		if r.Body != nil && r.Body != http.NoBody {
			body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxBodyBytes))
			if err != nil {
				if _, tooLarge := errors.AsType[*http.MaxBytesError](err); tooLarge {
					writeError(w, errBodyTooLarge)
				} else {
					writeError(w, errBodyUnreadable)
				}
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		}
		replayable = true
	}
	p.rp.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), replayKey{}, replayable)))
}

func (p *Proxy) handleError(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil { // 页面自己取消（关页面、abort）：没有人在读响应，也不是内核的问题
		w.WriteHeader(499)
		return
	}
	pe, ok := errors.AsType[*proxyError](err)
	if !ok {
		p.log.Warn("转发失败", "error", p.scrub(err.Error()))
		pe = errUpstreamDown
	}
	writeError(w, pe)
}

type replayKey struct{}

// isStreaming 判断请求是否是流式的（Connect 流式或 gRPC / gRPC-Web）：它们的请求体不缓冲，失败后也不重放。
func isStreaming(r *http.Request) bool {
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	return strings.HasPrefix(ct, "application/connect+") || strings.HasPrefix(ct, "application/grpc")
}

func hasDotSegment(p string) bool {
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// stripped 是转发前必须删除的请求头（精确名，不区分大小写）；Sec-Fetch-* 按前缀另行处理。
// DuoHelm-Client 与 Authorization 也在其中：它们之后由代理重新注入。
var stripped = []string{"Origin", "Referer", "Cookie", "Authorization", "Proxy-Authorization", client.ClientHeader}

// sanitize 删除客户端带来的凭证与来源信息。按小写比较每个键，所以 h 里非规范大小写的键（HTTP/2、手工构造）也会被删掉。
func sanitize(h http.Header) {
	for k := range h {
		lk := strings.ToLower(k)
		drop := strings.HasPrefix(lk, "sec-fetch-")
		for _, s := range stripped {
			if lk == strings.ToLower(s) {
				drop = true
			}
		}
		if drop {
			delete(h, k)
		}
	}
}

// upstream 是 ReverseProxy 的传输层：每次往返读取最新目标并注入凭证，传输失败时触发恢复，401 / 403 时刷新目标。
type upstream struct{ p *Proxy }

func (u *upstream) once(req *http.Request) (*http.Response, uint64, error) {
	st, gen, ok := u.p.snapshot()
	if !ok {
		return nil, gen, errNoTarget
	}
	if err := st.Validate(); err != nil { // Fail-Closed：Token 不会发往不合规的地址
		u.p.log.Error("代理目标不合规，拒绝转发", "error", err.Error())
		return nil, gen, errBadTarget
	}
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = "http", st.Addr, st.Addr // 内核要求 Host 等于它绑定的回环地址
	sanitize(out.Header)
	out.Header.Set(client.AuthorizationHeader, "Bearer "+st.Token)
	out.Header.Set(client.ClientHeader, client.TypeDesktop)
	resp, err := u.p.rt.RoundTrip(out)
	return resp, gen, err
}

func (u *upstream) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, gen, err := u.once(req)
	if err == nil {
		u.p.checkAuthRejected(resp, gen)
		return resp, nil
	}
	if _, local := errors.AsType[*proxyError](err); local || req.Context().Err() != nil {
		return nil, err
	}
	if errors.Is(err, netguard.ErrNotLoopback) {
		u.p.log.Error("上游拨号被 netguard 拒绝")
		return nil, errBadTarget
	}
	u.p.log.Warn("上游请求失败", "error", u.p.scrub(err.Error()))

	if !u.p.autoRecover() {
		return nil, errUpstreamDown
	}
	if rerr := u.p.recoverFrom(req.Context(), gen); rerr != nil {
		return nil, errRecoveryFailed
	}
	replayable, _ := req.Context().Value(replayKey{}).(bool)
	if !replayable || !safeToReplay(req, err) {
		return nil, errRetryStream
	}
	retry := req.Clone(req.Context())
	if req.GetBody != nil {
		body, gerr := req.GetBody()
		if gerr != nil {
			return nil, errRetryStream
		}
		retry.Body = body
	}
	resp, gen, err = u.once(retry)
	if err != nil {
		if _, local := errors.AsType[*proxyError](err); local {
			return nil, err
		}
		u.p.log.Warn("恢复后重试仍失败", "error", u.p.scrub(err.Error()))
		return nil, errRecoveryFailed
	}
	u.p.checkAuthRejected(resp, gen)
	return resp, nil
}

// safeToReplay 判断失败的请求能否安全重发：拨号阶段失败说明请求一定没有发出；其余传输错误（连接中断）无法确认内核是否已处理，
// 只有 GET / HEAD 这类不改状态的方法才重发。
func safeToReplay(req *http.Request, err error) bool {
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
		return true
	}
	return req.Method == http.MethodGet || req.Method == http.MethodHead
}
