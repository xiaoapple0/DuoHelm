package admin

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"sync"
	"time"

	"connectrpc.com/connect"

	"github.com/xiaoapple0/duohelm/gateway/internal/auth"
	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/gateway/internal/server"
	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1/gatewayv1connect"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

const (
	// StateFileName 是状态文件在网关数据目录下的固定文件名。
	StateFileName = "gateway-api.json"
	// ListenAddr 是管理服务的监听地址：回环地址上的随机端口。没有任何配置项可以改它。
	ListenAddr = "127.0.0.1:0"

	readHeaderTimeout = 10 * time.Second
	maxHeaderBytes    = 32 << 10
	// maxRequestBytes 限制单个请求消息的大小；最大的请求是 256 项方法白名单，远小于此。
	maxRequestBytes = 256 << 10
	// maxTTLSeconds 是 CreatePairingCode 的 ttl_seconds 上限（与 gateway.proto 一致）。
	maxTTLSeconds = 3600
)

// Pairing 是管理服务依赖的配对会话，*auth.Pairing 满足它。
type Pairing interface {
	// CreatePairingCode 生成新的一次性配对码；已配对内核时返回 auth.ErrAlreadyPaired。
	CreatePairingCode(ttl time.Duration) (auth.Issued, error)
	// Cancel 作废当前配对会话，并等待在途的 Pair 结束。
	Cancel()
	// Active 报告当前是否有未过期、未使用的配对会话。
	Active() bool
}

// Peers 是管理服务依赖的已配对内核白名单，*state.Store 满足它。
type Peers interface {
	Peers() []state.PairedKernel
	// ClearPeers 清空白名单并原子写盘，返回被移除的数量；落盘失败时白名单不变。
	ClearPeers() (int, error)
}

// Guard 是管理服务依赖的兜底限额，*guard.Guard 满足它。
type Guard interface {
	Config() state.Config
	Lower(guard.Lowering) (state.Config, error)
	SetExecutionDisabled(bool) error
	ExecutionDisabled() bool
}

// Safety 是管理服务读取的安全状态与拒绝计数，*server.Safety 满足它。
type Safety interface {
	Snapshot() server.Snapshot
	Rejections() server.Rejections
}

// Isolator 在 Unpair 之后立即断开已建立的跨机连接并进入失联保护，*server.Server 满足它。
type Isolator interface {
	Isolate()
}

// PluginLister 提供托管插件摘要，server.Backend 满足它。
type PluginLister interface {
	Plugins() []*gatewayv1.HostedPlugin
}

// Options 是 [Serve] 的参数，除 Clock、Logger、LastHeartbeat 外全部必填。
type Options struct {
	// DataDir 是网关私有数据目录，状态文件写在 <DataDir>/gateway-api.json。目录必须已存在（由 state.Open 创建）。
	DataDir string

	// 管理操作的执行方。
	Pairing Pairing
	Peers   Peers
	Guard   Guard
	Safety  Safety
	Plugins PluginLister
	// Isolator 在 Unpair 后断开跨机连接。
	Isolator Isolator

	// 网关自身的只读信息，原样出现在 GetLocalStatus 与 CreatePairingCode 的响应里。
	GatewayID string
	// ServerFingerprint 是服务端叶证书的完整 SHA-256 指纹（64 位小写十六进制）。
	ServerFingerprint string
	// ServerCertNotAfter 是服务端叶证书的过期时刻。
	ServerCertNotAfter time.Time
	// CrossMachineAddr 是跨机 mTLS 监听地址（host:port），仅供展示。
	CrossMachineAddr string
	// Version 是网关版本号，空为 "dev"。
	Version string

	// LastHeartbeat 返回最近一次收到内核心跳的时刻；nil 或返回 false 表示从未收到过（GetLocalStatus 不设置该字段）。
	LastHeartbeat func() (time.Time, bool)
	// Clock 取当前时间；nil 为系统时间。
	Clock gwcrypto.Clock
	// Logger 记录服务日志；nil 丢弃全部日志。日志里不会出现 Token 与配对码。
	Logger *slog.Logger

	// tokenSource 是 Token 随机源，nil 为 crypto/rand.Reader；仅供测试注入失败。
	tokenSource io.Reader
}

// Server 是运行中的管理服务。用 [Serve] 创建，用 [Server.Shutdown] 停止。
type Server struct {
	opts  Options
	log   *slog.Logger
	state apistate.State
	hosts map[string]bool

	httpSrv *http.Server

	// adminMu 串行化会修改配对 / 白名单的管理操作（CreatePairingCode 与 Unpair），避免交错。
	adminMu sync.Mutex

	serveDone chan struct{}
	serveErr  error // 在 serveDone 关闭之前写入

	shutdownOnce sync.Once
	shutdownErr  error
}

// Serve 在 127.0.0.1 上监听、生成会话 Token、写状态文件并开始服务，成功返回后即可接受请求。
// 任何一步失败都不会留下监听端口或状态文件。调用方必须在退出前调用 [Server.Shutdown]。
func Serve(opts Options) (*Server, error) {
	if err := validateOptions(&opts); err != nil {
		return nil, err
	}
	token, err := newToken(opts.tokenSource)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("admin: 监听 %s: %w", ListenAddr, err)
	}
	// 监听成功后只在回环上：再核对一次实际地址，防止 Listen 的结果与预期不一致。
	actual, err := netip.ParseAddrPort(ln.Addr().String())
	if err != nil || !actual.Addr().IsLoopback() {
		_ = ln.Close()
		return nil, fmt.Errorf("admin: 实际监听地址 %s 不是回环地址", ln.Addr())
	}

	s := &Server{
		opts:      opts,
		log:       opts.Logger,
		serveDone: make(chan struct{}),
		state:     apistate.State{Addr: actual.String(), Token: token, PID: os.Getpid(), StartedAtNs: opts.Clock.Now().UnixNano()},
		hosts:     allowedHosts(actual.Port()),
	}

	mux := http.NewServeMux()
	path, h := gatewayv1connect.NewGatewayAdminServiceHandler(&handler{s: s}, connect.WithReadMaxBytes(maxRequestBytes))
	mux.Handle(path, h)

	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	s.httpSrv = &http.Server{
		Handler:           s.guard(mux),
		ReadHeaderTimeout: readHeaderTimeout,
		MaxHeaderBytes:    maxHeaderBytes,
		Protocols:         &protocols,
		ErrorLog:          slog.NewLogLogger(s.log.Handler(), slog.LevelWarn),
	}

	if err := apistate.WriteFile(opts.DataDir, StateFileName, s.state); err != nil {
		_ = ln.Close()
		return nil, fmt.Errorf("admin: 写状态文件: %w", err)
	}
	go func() {
		defer close(s.serveDone)
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = err
			s.log.Error("网关管理服务异常退出", "err", err)
		}
	}()
	s.log.Info("网关管理服务已启动", "addr", s.state.Addr)
	return s, nil
}

func validateOptions(o *Options) error {
	switch {
	case o.DataDir == "":
		return errors.New("admin: DataDir 不能为空")
	case o.Pairing == nil:
		return errors.New("admin: Pairing 不能为空")
	case o.Peers == nil:
		return errors.New("admin: Peers 不能为空")
	case o.Guard == nil:
		return errors.New("admin: Guard 不能为空")
	case o.Safety == nil:
		return errors.New("admin: Safety 不能为空")
	case o.Plugins == nil:
		return errors.New("admin: Plugins 不能为空")
	case o.Isolator == nil:
		return errors.New("admin: Isolator 不能为空")
	case o.GatewayID == "":
		return errors.New("admin: GatewayID 不能为空")
	}
	fp, err := gwcrypto.ParseFingerprint(o.ServerFingerprint)
	if err != nil {
		return fmt.Errorf("admin: ServerFingerprint 无效: %w", err)
	}
	o.ServerFingerprint = fp // 写回规范化结果（64 位小写十六进制），响应字段才与 gateway.proto 约定一致
	if o.Version == "" {
		o.Version = "dev"
	}
	if o.Clock == nil {
		o.Clock = gwcrypto.SystemClock
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return nil
}

// newToken 生成 [apistate.TokenBytes] 字节随机数的 Base64URL（无填充）编码。
func newToken(src io.Reader) (string, error) {
	if src == nil {
		src = rand.Reader
	}
	b := make([]byte, apistate.TokenBytes)
	if _, err := io.ReadFull(src, b); err != nil {
		return "", fmt.Errorf("admin: 生成会话 Token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// allowedHosts 是允许的 Host 头取值（小写）：只有这三种写法加实际监听端口。
func allowedHosts(port uint16) map[string]bool {
	p := fmt.Sprintf("%d", port)
	return map[string]bool{"127.0.0.1:" + p: true, "localhost:" + p: true, "[::1]:" + p: true}
}

// Addr 返回实际监听地址（如 127.0.0.1:43210）。
func (s *Server) Addr() string { return s.state.Addr }

// State 返回写入状态文件的内容（含 Token）。apistate.State 在任何格式化输出里都会屏蔽 Token，
// 但读取 State.Token 的调用方仍须自行保证不把它写进日志或错误信息。
func (s *Server) State() apistate.State { return s.state }

// Done 在服务循环退出后关闭；之后 [Server.Err] 可读。正常 Shutdown 之后也会关闭。
func (s *Server) Done() <-chan struct{} { return s.serveDone }

// Err 返回服务循环的异常退出原因；仅在 [Server.Done] 关闭之后才可读，正常停机返回 nil。
func (s *Server) Err() error {
	select {
	case <-s.serveDone:
		return s.serveErr
	default:
		return nil
	}
}

// Shutdown 有序停机：先 http.Server.Shutdown(ctx)，ctx 到期仍未结束时强制关闭剩余连接；再删除状态文件（只删自己写的那一份）。
// 两步都会执行，返回各步错误的合并。重复调用返回第一次的结果。
func (s *Server) Shutdown(ctx context.Context) error {
	s.shutdownOnce.Do(func() {
		var errs []error
		if err := s.httpSrv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("admin: 关闭 HTTP 服务: %w", err))
			if cerr := s.httpSrv.Close(); cerr != nil {
				errs = append(errs, fmt.Errorf("admin: 强制关闭 HTTP 服务: %w", cerr))
			}
		}
		<-s.serveDone
		if err := apistate.RemoveFile(s.opts.DataDir, StateFileName, s.state); err != nil {
			errs = append(errs, fmt.Errorf("admin: 删除状态文件: %w", err))
		}
		s.shutdownErr = errors.Join(errs...)
		s.log.Info("网关管理服务已停止")
	})
	return s.shutdownErr
}
