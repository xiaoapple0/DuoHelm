package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 客户端类型（请求头 DuoHelm-Client 的取值），与服务端接受的集合一致；其他值服务端记为 unknown。
const (
	TypeCLI     = "cli"
	TypeTUI     = "tui"
	TypeDesktop = "desktop"
	TypeWeb     = "web"
)

const (
	// ClientHeader 是携带客户端类型的请求头。
	ClientHeader = "DuoHelm-Client"
	// AuthorizationHeader 是携带会话 Token 的请求头，值为 "Bearer <token>"。
	AuthorizationHeader = "Authorization"
)

// Options 是 [Dial] 的参数。
type Options struct {
	// DataDir 是数据目录，状态文件为 <DataDir>/api.json；空表示 [apistate.DefaultDataDir]。纯空白是错误。
	DataDir string
	// ClientType 是客户端类型，必填，只能是 [TypeCLI]、[TypeTUI]、[TypeDesktop]、[TypeWeb]；内核把它写进操作审计的 client 字段。
	ClientType string
	// Clock 是流空闲看门狗使用的时钟；nil 为 [SystemClock]。
	Clock Clock

	// h2cOnly 只供测试：只启用明文 HTTP/2（prior knowledge），用于证明服务端流在两种协议下都可用。
	h2cOnly bool
}

// Client 是已连接到某个内核实例的客户端：嵌入的 KernelServiceClient 是生成的 Connect 客户端，每个请求都带 Token 与客户端类型。
// RemoteAdmin 是本机专用的远程网页管理服务（Issue #86 R3b）的客户端，只在本机控制 API 上存在，同样带 Token 与客户端类型。
// 零值不可用，经 [Dial] 构造。
type Client struct {
	kernelv1connect.KernelServiceClient
	RemoteAdmin kernelv1connect.RemoteAdminServiceClient

	http  *http.Client
	state apistate.State
	path  string
	clock Clock
}

// Dial 读取数据目录里的状态文件并构造客户端；它不发任何网络请求，内核是否真的在监听要到第一次调用才知道
// （连接被拒绝时那次调用返回 [ErrNotRunning]）。
// 状态文件不存在返回 [ErrNotRunning]，内容不可信返回 [ErrStateInvalid]，都不尝试连接（Fail-Closed）。
func Dial(ctx context.Context, opts Options) (*Client, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	switch opts.ClientType {
	case TypeCLI, TypeTUI, TypeDesktop, TypeWeb:
	default:
		return nil, fmt.Errorf("client: 不支持的客户端类型 %q", opts.ClientType)
	}
	dir := opts.DataDir
	if dir != "" && strings.TrimSpace(dir) == "" {
		return nil, errors.New("client: 数据目录不能为空白")
	}
	if dir == "" {
		def, err := apistate.DefaultDataDir()
		if err != nil {
			return nil, err
		}
		dir = def
	}
	path := apistate.Path(dir)
	st, err := apistate.Read(dir)
	if err != nil {
		return nil, classifyState(path, err)
	}
	clock := opts.Clock
	if clock == nil {
		clock = SystemClock
	}
	hc := newHTTPClient(opts.h2cOnly)
	ic := &interceptor{auth: "Bearer " + st.Token, clientType: opts.ClientType, path: path}
	return &Client{
		KernelServiceClient: kernelv1connect.NewKernelServiceClient(hc, "http://"+st.Addr, connect.WithInterceptors(ic)),
		RemoteAdmin:         kernelv1connect.NewRemoteAdminServiceClient(hc, "http://"+st.Addr, connect.WithInterceptors(ic)),
		http:                hc,
		state:               st,
		path:                path,
		clock:               clock,
	}, nil
}

// newHTTPClient 基于 netguard.NewTransport() 构造 HTTP 客户端：只能拨回环、不读代理环境变量；Timeout 固定为 0
// （服务端流不能被整体超时切断，一元调用的超时由调用方经 context 控制）。
// 对 Transport 返回值直接设置 Protocols：默认同时启用 HTTP/1.1 与明文 HTTP/2；
// Go 在两者同时启用时对 http:// 使用 HTTP/1.1，只启用明文 HTTP/2 时才是 prior knowledge 的 h2c。
func newHTTPClient(h2cOnly bool) *http.Client {
	tr := netguard.NewTransport()
	var p http.Protocols
	p.SetHTTP1(!h2cOnly)
	p.SetUnencryptedHTTP2(true)
	tr.Protocols = &p
	return &http.Client{Transport: tr}
}

// Addr 返回内核监听地址（来自状态文件）。
func (c *Client) Addr() string { return c.state.Addr }

// StartedAtNs 返回状态文件记录的内核启动时刻（Unix 纳秒）。
func (c *Client) StartedAtNs() int64 { return c.state.StartedAtNs }

// StatePath 返回读取的状态文件路径。
func (c *Client) StatePath() string { return c.path }

// Close 关闭空闲连接。进行中的调用不受影响，由它们的 context 控制。
func (c *Client) Close() { c.http.CloseIdleConnections() }

// String 返回不含 Token 的描述。
func (c *Client) String() string {
	return fmt.Sprintf("client.Client{Addr:%q Token:%s}", c.state.Addr, apistate.RedactedToken)
}

// GoString 让 %#v 同样屏蔽 Token。
func (c *Client) GoString() string { return c.String() }

// Format 接管全部 fmt 动词，保证任何格式化路径都不会输出 Token。
func (c *Client) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, c.String()) }

// interceptor 给每个请求注入 Authorization 与 DuoHelm-Client，并把调用错误分类。
// 它持有 Token，所以实现了屏蔽 Token 的格式化。
type interceptor struct {
	auth       string
	clientType string
	path       string
}

func (i *interceptor) String() string { return "client.interceptor{" + apistate.RedactedToken + "}" }

func (i *interceptor) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, i.String()) }

func (i *interceptor) set(h http.Header) {
	h.Set(AuthorizationHeader, i.auth)
	h.Set(ClientHeader, i.clientType)
}

func (i *interceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		i.set(req.Header())
		resp, err := next(ctx, req)
		return resp, classifyCall(i.path, err)
	}
}

func (i *interceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		i.set(conn.RequestHeader())
		return &classifiedConn{StreamingClientConn: conn, path: i.path}
	}
}

func (i *interceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

// classifiedConn 把流上的发送与接收错误分类（io.EOF 是正常结束，原样返回）。
type classifiedConn struct {
	connect.StreamingClientConn
	path string
}

func (c *classifiedConn) Send(msg any) error {
	return classifyCall(c.path, c.StreamingClientConn.Send(msg))
}

func (c *classifiedConn) Receive(msg any) error {
	err := c.StreamingClientConn.Receive(msg)
	if errors.Is(err, io.EOF) {
		return err
	}
	return classifyCall(c.path, err)
}
