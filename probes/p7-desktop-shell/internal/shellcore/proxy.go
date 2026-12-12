package shellcore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

// APIPrefix 是页面同源下被反向代理到内核的路径前缀；转发时去掉它。
const APIPrefix = "/api/"

const (
	maxProxyBody  = 1 << 20
	reviveTimeout = 30 * time.Second
	reviveBackoff = 500 * time.Millisecond // 上一次拉起失败后，短时间内不再重复尝试
)

// EnsureFunc 保证有可连接的内核并返回它的状态（生产里是 EnsureDaemon，测试里可注入）。
type EnsureFunc func(ctx context.Context) (Result, error)

// Proxy 把 /api/ 反向代理到内核：每次转发前从内存读取当前的地址与 Token（可热更新），注入 Authorization，
// 去掉页面带来的 Origin / Cookie 等头；流式响应逐帧转发（立即 Flush）。Token 只在这里，不进入页面。
// 转发失败（连接被拒、连接中断）时检查内核是否还活着：没有就重新拉起，读取新的 api.json 替换代理目标，
// 并把这一次请求重试一遍；页面无需刷新。
type Proxy struct {
	ensure EnsureFunc
	log    *EventLog
	rp     *httputil.ReverseProxy

	mu     sync.RWMutex
	target apistate.State
	gen    uint64   // 目标每更换一次加一：失败的请求据此判断是否已有别的请求完成了恢复
	tokens []string // 见过的所有 Token（探针用它检查页面是否能读到任何一个）

	reviveMu   sync.Mutex
	lastFail   time.Time
	lastFailEr error
}

// NewProxy 返回以 initial 为初始目标的代理。
func NewProxy(initial apistate.State, ensure EnsureFunc, log *EventLog) *Proxy {
	p := &Proxy{ensure: ensure, log: log}
	if initial != (apistate.State{}) { // 零值表示“还没有目标”：第一次请求或 Ensure 会去拉起 / 连接内核
		p.setTarget(initial)
	}
	tr := &http.Transport{
		Proxy:                 nil, // 回环请求不得经过环境里的 HTTP_PROXY
		DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		ResponseHeaderTimeout: 15 * time.Second, // 流式响应头由内核立刻发出，15 秒没有响应头就是内核失联
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Path = "/" + strings.TrimPrefix(pr.In.URL.Path, APIPrefix)
			pr.Out.URL.RawPath = ""
		},
		Transport:     &proxyTransport{p: p, base: tr},
		FlushInterval: -1, // 每写一次就 Flush：已知 Content-Length 的响应不会被攒着，不依赖 ReverseProxy 对分块响应的默认行为
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) { // 页面自己取消（关页面、abort）：不是内核的问题
				w.WriteHeader(499)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"code":"unavailable","message":"内核暂时不可用"}`) // 不回显底层错误：其中可能带内核地址
		},
	}
	return p
}

// Target 返回当前代理目标的快照。
func (p *Proxy) Target() apistate.State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.target
}

// Tokens 返回见过的所有 Token。
func (p *Proxy) Tokens() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]string(nil), p.tokens...)
}

func (p *Proxy) setTarget(st apistate.State) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.target = st
	p.gen++
	if st.Token == "" { // 空串是任何字符串的子串：收进来会让“页面是否读到 Token”恒为真
		return
	}
	for _, t := range p.tokens {
		if t == st.Token {
			return
		}
	}
	p.tokens = append(p.tokens, st.Token)
}

// SetTarget 热更新代理目标；状态不合规（如非回环地址）直接拒绝，Token 不会发往不合规的地址。
func (p *Proxy) SetTarget(st apistate.State) error {
	if err := st.Validate(); err != nil {
		return err
	}
	p.setTarget(st)
	p.log.Emit("proxy-target", map[string]any{"daemon_pid": st.PID, "epoch": st.Epoch})
	return nil
}

// ServeHTTP 只处理 /api/ 下的请求。
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, APIPrefix) {
		http.NotFound(w, r)
		return
	}
	// 请求体先读进内存（Connect 请求都很小）：恢复内核后要把同一个请求重发一次。
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxProxyBody))
	if err != nil {
		http.Error(w, "请求体过大或读取失败", http.StatusRequestEntityTooLarge)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
	p.rp.ServeHTTP(w, r)
}

// proxyTransport 在每次往返时读取最新的代理目标并注入凭证。传输失败时触发恢复并把该请求重试一次；
// 内核返回 401 / 403 时只触发目标刷新，当次响应原样返回，由下一次请求使用新目标。
type proxyTransport struct {
	p    *Proxy
	base http.RoundTripper
}

func (t *proxyTransport) once(req *http.Request) (*http.Response, uint64, error) {
	t.p.mu.RLock()
	st, gen := t.p.target, t.p.gen
	t.p.mu.RUnlock()
	if err := st.Validate(); err != nil {
		return nil, gen, fmt.Errorf("代理目标不合规，拒绝发送 Token: %w", err)
	}
	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host, out.Host = "http", st.Addr, st.Addr // 内核要求 Host 等于它绑定的回环地址
	for _, h := range []string{"Origin", "Referer", "Cookie", "Authorization", "Proxy-Authorization", "Sec-Fetch-Site", "Sec-Fetch-Mode", "Sec-Fetch-Dest", "Sec-Fetch-User"} {
		out.Header.Del(h) // 页面带来的凭证与来源信息一律丢弃，Authorization 由这里重新注入
	}
	out.Header.Set("Authorization", "Bearer "+st.Token)
	resp, err := t.base.RoundTrip(out)
	return resp, gen, err
}

func (t *proxyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, gen, err := t.once(req)
	if err == nil {
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			t.p.log.Emit("proxy-auth-rejected", map[string]any{"status": resp.StatusCode})
			_ = t.p.revive(gen) // 内核换了 Token（被别人重启过）：重读状态文件，下一次请求用新目标
		}
		return resp, nil
	}
	if req.Context().Err() != nil || req.GetBody == nil {
		return nil, err
	}
	t.p.log.Emit("proxy-upstream-error", map[string]any{"error": err.Error()})
	if rerr := t.p.revive(gen); rerr != nil {
		return nil, fmt.Errorf("%w（恢复内核失败: %v）", err, rerr)
	}
	body, gerr := req.GetBody()
	if gerr != nil {
		return nil, gerr
	}
	retry := req.Clone(req.Context())
	retry.Body = body
	resp, _, err = t.once(retry)
	return resp, err
}

// revive 保证有可连接的内核并替换代理目标。gen 是失败请求发出时看到的目标代数：
// 若此后目标已被别的请求更换，说明恢复已经完成，直接返回。拉起不受页面请求取消的影响。
func (p *Proxy) revive(gen uint64) error {
	p.reviveMu.Lock()
	defer p.reviveMu.Unlock()
	p.mu.RLock()
	cur := p.gen
	p.mu.RUnlock()
	if cur != gen {
		return nil
	}
	if !p.lastFail.IsZero() && time.Since(p.lastFail) < reviveBackoff {
		return p.lastFailEr
	}
	_, err := p.ensureLocked(context.Background())
	return err
}

// Ensure 保证有可连接的内核并把它设为代理目标（外壳启动时调用）。与请求触发的恢复共用同一把锁，
// 两条路径同时发生也只会拉起一个内核。
func (p *Proxy) Ensure(ctx context.Context) (Result, error) {
	p.reviveMu.Lock()
	defer p.reviveMu.Unlock()
	return p.ensureLocked(ctx)
}

func (p *Proxy) ensureLocked(parent context.Context) (Result, error) {
	if p.ensure == nil {
		return Result{}, errors.New("没有配置恢复内核的方法")
	}
	ctx, cancel := context.WithTimeout(parent, reviveTimeout)
	defer cancel()
	res, err := p.ensure(ctx)
	if err != nil {
		p.lastFail, p.lastFailEr = time.Now(), err
		p.log.Emit("proxy-revive-failed", map[string]any{"error": err.Error()})
		return res, err
	}
	p.lastFail = time.Time{}
	if err := p.SetTarget(res.State); err != nil {
		return res, err
	}
	p.log.Emit("proxy-revived", map[string]any{"daemon_pid": res.State.PID, "epoch": res.State.Epoch, "spawned": res.Spawned, "reused": res.Reused})
	return res, nil
}
