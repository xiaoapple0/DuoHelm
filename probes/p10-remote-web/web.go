package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// 远程端口上的路径与名字（只读取这些约定，不 import 根模块）。
const (
	apiPrefix     = "/api"
	kernelSvc     = "/duohelm.kernel.v1.KernelService/"
	remoteAdmin   = "/duohelm.kernel.v1.RemoteAdminService/" // 本机专用，远程端口不得挂载
	ownSvc        = "/duohelm.remote.v1/"                    // 远程端口自己的接口（会话信息、解锁、二次验证）
	pairPrefix    = "/pair/"
	cookieSecure  = "__Host-duohelm_session" // HTTPS 下的会话 Cookie 名
	jsonType      = "application/json"
	connectStream = "application/connect+json"
	octetType     = "application/octet-stream"
	requestWait   = 15 * time.Second
)

// reply 是一次 HTTP 响应的完整快照（响应体已读完，限长）。
type reply struct {
	Status int
	Header http.Header
	Body   []byte
}

// connectCode 返回 Connect 错误体 {"code": "..."} 里的 code；解析不了返回空串。
func (r reply) connectCode() string {
	var e struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(r.Body, &e) != nil {
		return ""
	}
	return e.Code
}

func (r reply) decode(v any) error { return json.Unmarshal(r.Body, v) }

// setCookies 返回响应里的 Set-Cookie。
func (r reply) setCookies() []*http.Cookie { return (&http.Response{Header: r.Header}).Cookies() }

// opts 是一次请求的可选项。Hdr 的值为空串表示删除该默认头（模拟“浏览器没有发这个头”）。
type opts struct {
	Method   string // 默认 POST
	Body     []byte
	CT       string // Content-Type；Body 非空且为空串时取 application/json
	Host     string // 覆盖 Host 头（TLS 校验仍按连接的地址）
	Hdr      map[string]string
	NoCookie bool
}

// webClient 是带设备 Cookie 的 HTTPS 客户端：信任探针从内核导出的自签 CA，不自动跟随重定向，不用 cookie jar
// （Cookie 由探针显式保管，便于构造“没有 Cookie”“被吊销的 Cookie”等场景）。默认请求头模拟同源浏览器：
// POST 带与当前服务源相同的 Origin，以及 Sec-Fetch-Site: same-origin / Sec-Fetch-Mode: cors / Sec-Fetch-Dest: empty。
type webClient struct {
	addr   string // 被访问的 host:port
	hc     *http.Client
	cookie string // "name=value"；空串表示没有
}

func newWebClient(addr string, pool *x509.CertPool) *webClient {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	tr := &http.Transport{
		TLSClientConfig:   &tls.Config{RootCAs: pool, ServerName: host, MinVersion: tls.VersionTLS12},
		DisableKeepAlives: true, // 每个请求一条连接：探针结束时不留空闲连接与后台 goroutine
	}
	return &webClient{addr: addr, hc: &http.Client{
		Transport:     tr,
		Timeout:       requestWait,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// withCookie 返回共享连接配置、带指定会话 Cookie 值的新客户端。
func (c *webClient) withCookie(value string) *webClient {
	n := *c
	n.cookie = ""
	if value != "" {
		n.cookie = cookieSecure + "=" + value
	}
	return &n
}

// newRequest 按 opts 构造一个请求（默认头模拟同源浏览器，见 webClient 的说明）。
func (c *webClient) newRequest(ctx context.Context, path string, o opts) (*http.Request, error) {
	method := o.Method
	if method == "" {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.addr+path, bytes.NewReader(o.Body))
	if err != nil {
		return nil, redactURLError(err)
	}
	host := c.addr
	if o.Host != "" {
		req.Host, host = o.Host, o.Host
	}
	if method == http.MethodPost {
		ct := o.CT
		if ct == "" && len(o.Body) > 0 {
			ct = jsonType
		}
		if ct != "" {
			req.Header.Set("Content-Type", ct)
		}
		req.Header.Set("Origin", "https://"+host)
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("Sec-Fetch-Mode", "cors")
		req.Header.Set("Sec-Fetch-Dest", "empty")
	}
	if c.cookie != "" && !o.NoCookie {
		req.Header.Set("Cookie", c.cookie)
	}
	for k, v := range o.Hdr {
		if v == "" {
			req.Header.Del(k)
		} else {
			req.Header.Set(k, v)
		}
	}
	return req, nil
}

func (c *webClient) do(path string, o opts) (reply, error) {
	req, err := c.newRequest(context.Background(), path, o)
	if err != nil {
		return reply{}, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return reply{}, redactURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return reply{}, err
	}
	return reply{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// openStream 发起一个长连接请求并在收到响应头后返回响应（调用方负责读取与关闭 Body；ctx 取消即断开）。
// 它用不带总超时的 http.Client：http.Client.Timeout 覆盖整个响应体的读取，会把持续的流在 requestWait 后切断。
func (c *webClient) openStream(ctx context.Context, path string, o opts) (*http.Response, error) {
	req, err := c.newRequest(ctx, path, o)
	if err != nil {
		return nil, err
	}
	hc := *c.hc
	hc.Timeout = 0
	resp, err := hc.Do(req)
	if err != nil {
		return nil, redactURLError(err)
	}
	return resp, nil
}

// get 发一个 GET。
func (c *webClient) get(path string, o opts) (reply, error) {
	o.Method = http.MethodGet
	return c.do(path, o)
}

// call 对 /api 下的方法发一个 JSON 一元请求；body 为空时发 {}。
func (c *webClient) call(method string, body string, o opts) (reply, error) {
	if body == "" {
		body = "{}"
	}
	o.Body = []byte(body)
	return c.do(apiPrefix+method, o)
}

// streamBody 返回一个空 JSON 消息的 Connect 流式请求体（1 字节标志 + 4 字节大端长度 + 消息）。
func streamBody() []byte { return []byte{0, 0, 0, 0, 2, '{', '}'} }

// redactURLError 抹掉传输层错误里 URL 中的配对令牌。*url.Error 的 Error() 会带完整请求 URL，
// 对 /pair/<令牌> 发请求失败时，令牌会随错误文本进入探针报告与日志；这里把 /pair/ 之后的内容换成 <redacted>，保留 Op 与底层错误（超时等判断仍可用）。
func redactURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	redacted := *ue
	redacted.URL = redactPairPath(ue.URL)
	return &redacted
}

// redactPairPath 把 raw 中 /pair/ 之后到结尾的部分换成 <redacted>。raw 无法解析时只保留 /pair/ 之前的文本（宁可多抹也不泄露）。
func redactPairPath(raw string) string {
	if i := strings.Index(raw, pairPrefix); i >= 0 {
		return raw[:i+len(pairPrefix)] + "<redacted>"
	}
	return raw
}

// plainHTTP 向 addr 发一个明文 HTTP 请求（探针用它确认 TLS 端口不接受明文）。传输层错误与任何响应都原样返回，由调用方判定。
func plainHTTP(addr, method, path string, hdr map[string]string, body []byte) (reply, error) {
	hc := &http.Client{
		Transport:     &http.Transport{DisableKeepAlives: true, Proxy: nil},
		Timeout:       requestWait,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	req, err := http.NewRequest(method, "http://"+addr+path, bytes.NewReader(body))
	if err != nil {
		return reply{}, redactURLError(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return reply{}, redactURLError(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	return reply{Status: resp.StatusCode, Header: resp.Header, Body: b}, nil
}

// randToken 返回 n 字节随机数的无填充 base64url 文本（用来构造“格式正确但并不存在”的令牌与 Cookie 值）。
func randToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand 读失败意味着系统不可用，探针没有继续的意义
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// tokenFromPairURL 取出配对链接末尾的令牌；链接必须是 https://<host>/pair/<token>，返回 host:port 与令牌。
func tokenFromPairURL(raw string) (hostPort, token string, err error) {
	rest, ok := strings.CutPrefix(raw, "https://")
	if !ok {
		return "", "", fmt.Errorf("配对链接不是 https:// 开头")
	}
	hostPort, path, ok := strings.Cut(rest, "/")
	if !ok || hostPort == "" {
		return "", "", fmt.Errorf("配对链接没有路径")
	}
	token, ok = strings.CutPrefix("/"+path, pairPrefix)
	if !ok || token == "" || strings.ContainsAny(token, "/?#") {
		return "", "", fmt.Errorf("配对链接的路径不是 /pair/<令牌>")
	}
	return hostPort, token, nil
}

// failures 收集一项检查里的全部不符之处；为空表示通过。
type failures []string

func (f *failures) addf(format string, a ...any) { *f = append(*f, fmt.Sprintf(format, a...)) }

func (f failures) String() string { return strings.Join(f, "；") }

// status 断言一次请求得到了 want 之一的状态码：传输错误、非预期状态都记一条不符，返回是否符合。
func (f *failures) status(what string, rp reply, err error, want ...int) bool {
	if err != nil {
		f.addf("%s：请求失败（%v）", what, err)
		return false
	}
	for _, w := range want {
		if rp.Status == w {
			return true
		}
	}
	f.addf("%s：HTTP %d，期望 %v", what, rp.Status, want)
	return false
}

// noCORS 断言响应没有任何 Access-Control-* 头（被拒绝的请求不得带 CORS 放行头）。
func (f *failures) noCORS(what string, rp reply) {
	for k := range rp.Header {
		if strings.HasPrefix(strings.ToLower(k), "access-control-") {
			f.addf("%s：响应带有 CORS 头 %s", what, k)
		}
	}
}

// connectStreamEnd 解析 Connect 流式响应体（每帧：1 字节标志 + 4 字节大端长度 + 载荷）：返回流尾帧（标志位 0x02）里 error.code
// 与数据帧个数。Connect 协议里流式 RPC 的错误装在流尾帧里、HTTP 状态仍是 200，所以流式接口的“被拒”要看这里而不是状态码。
func connectStreamEnd(body []byte) (code string, dataFrames int, err error) {
	for len(body) > 0 {
		if len(body) < 5 {
			return "", dataFrames, fmt.Errorf("流式响应在帧头处被截断（%d 字节）", len(body))
		}
		flags, n := body[0], binary.BigEndian.Uint32(body[1:5])
		if uint64(n) > uint64(len(body)-5) {
			return "", dataFrames, fmt.Errorf("流式响应的帧长度 %d 超出剩余 %d 字节", n, len(body)-5)
		}
		payload := body[5 : 5+int(n)]
		body = body[5+int(n):]
		if flags&2 == 0 {
			dataFrames++
			continue
		}
		var end struct {
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(payload, &end); err != nil {
			return "", dataFrames, fmt.Errorf("流尾帧不是合法 JSON：%w", err)
		}
		if end.Error != nil {
			code = end.Error.Code
		}
		return code, dataFrames, nil
	}
	return "", dataFrames, errors.New("流式响应没有流尾帧")
}

// streamDenied 断言一次流式请求被以 want 错误码拒绝：HTTP 状态码本身是 wantStatus，或者 HTTP 200 且 Connect 流里只有一个
// 错误码为 want 的流尾帧、没有任何数据帧（被拒的流不得泄露事件）。
func (f *failures) streamDenied(what string, rp reply, err error, wantStatus int, want string) {
	if err != nil {
		f.addf("%s：请求失败（%v）", what, err)
		return
	}
	if rp.Status == wantStatus {
		return
	}
	if rp.Status != http.StatusOK || !strings.HasPrefix(rp.Header.Get("Content-Type"), connectStream) {
		f.addf("%s：HTTP %d（Content-Type %q），期望 %d 或带 %s 错误帧的 Connect 流", what, rp.Status, rp.Header.Get("Content-Type"), wantStatus, want)
		return
	}
	code, data, perr := connectStreamEnd(rp.Body)
	switch {
	case perr != nil:
		f.addf("%s：%v", what, perr)
	case data > 0:
		f.addf("%s：被拒的流里仍有 %d 个数据帧", what, data)
	case code != want:
		f.addf("%s：流尾帧错误码 = %q，期望 %s", what, code, want)
	}
}
