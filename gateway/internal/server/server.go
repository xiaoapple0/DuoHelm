package server

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"slices"
	"strings"
	"sync"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/auth"
	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// maxNonceBytes 是 reconcile_nonce 的长度上限（与 gateway.proto 一致）。
const maxNonceBytes = 64

// controlMethods 是 GatewayControlService 自己的方法：它们在失联保护期间也必须可用（心跳与同步正是解除保护的途径），
// 所以不经 Safety.Admit。必须精确匹配完整方法名：已知服务上的未知方法同样会落入转发层，不能因前缀相同而豁免。
var controlMethods = map[string]struct{}{
	gatewayv1.GatewayControlService_Pair_FullMethodName:             {},
	gatewayv1.GatewayControlService_Heartbeat_FullMethodName:        {},
	gatewayv1.GatewayControlService_SyncSafetyState_FullMethodName:  {},
	gatewayv1.GatewayControlService_GetGatewayStatus_FullMethodName: {},
}

// ServerConfig 是 [NewServer] 的参数，除 Clock、Logger 外全部必填。
type ServerConfig struct {
	// Safety 是失联保护 / 急停安全状态机，转发前由它与它持有的 guard 裁决。
	Safety *Safety
	// Pairing 是一次性配对码会话，Pair 的实现委托给它。
	Pairing *auth.Pairing
	// Peers 是已配对内核白名单；每次调用实时读取，unpair 之后已建立的连接立即失去权限。
	Peers auth.PeerStore
	// Backend 是转发目标。
	Backend Backend
	// TLS 是跨机监听器的 TLS 配置，应由 [auth.NewServerTLSConfig] 构造。nil 被拒绝：服务端不提供明文模式。
	TLS *tls.Config
	// GatewayID 是网关标识（服务端叶证书指纹前 16 字节的小写十六进制）。
	GatewayID string
	// Version 是网关版本号，空为 "dev"。
	Version string
	// Clock 用于 Pong 的发送时刻，nil 为系统时间。
	Clock gwcrypto.Clock
	// Logger 接收运行日志，nil 丢弃。日志绝不含配对码、nonce、证书或底层错误文本。
	Logger *slog.Logger
}

// Server 是网关的跨机 gRPC 服务端，实现 GatewayControlService，并把其余调用经拦截链裁决后转发给 [Backend]。
//
// 拦截链（一元与流式相同，按序执行，任何一环拒绝则后面都不执行）：
//  1. 认证（[auth] 拦截器）：未命中已配对白名单的连接只允许 Pair，其余一律 Unauthenticated；
//  2. 裁决（[Safety.Admit]）：除 GatewayControlService 的四个方法外的所有调用，按“失联保护 → 内核急停 →
//     本地禁止执行 → 白名单 → 频次”的顺序裁决，被拒绝的调用不会触达后端；
//  3. 处理器：控制面方法由本类型实现，其余落入 UnknownServiceHandler 由 [Server.forward] 透传。
//
// 裁决只发生在调用开始时：已经转发出去的长流不会因之后的状态变化被中断。
type Server struct {
	cfg ServerConfig
	log *slog.Logger
	gs  *grpc.Server

	// hbMu 保护 cur，并与 Safety.OpenHeartbeat 一起持有，使“新流取代旧流”的先后顺序与代号一致。
	hbMu sync.Mutex
	cur  *hbSession

	gatewayv1.UnimplementedGatewayControlServiceServer
}

// hbSession 是一条心跳流的取代信号。
type hbSession struct {
	superseded chan struct{}
	once       sync.Once
}

func (h *hbSession) supersede() { h.once.Do(func() { close(h.superseded) }) }

// NewServer 校验配置并创建服务端（尚未监听）。
func NewServer(cfg ServerConfig) (*Server, error) {
	switch {
	case cfg.Safety == nil:
		return nil, errors.New("server: Safety 不能为空")
	case cfg.Pairing == nil:
		return nil, errors.New("server: Pairing 不能为空")
	case cfg.Peers == nil:
		return nil, errors.New("server: Peers 不能为空")
	case cfg.Backend == nil:
		return nil, errors.New("server: Backend 不能为空")
	case cfg.TLS == nil:
		return nil, errors.New("server: TLS 配置不能为空（不提供明文模式）")
	case cfg.GatewayID == "":
		return nil, errors.New("server: GatewayID 不能为空")
	}
	if cfg.Version == "" {
		cfg.Version = "dev"
	}
	if cfg.Clock == nil {
		cfg.Clock = gwcrypto.SystemClock
	}
	s := &Server{cfg: cfg, log: cfg.Logger}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	allowed := cfg.Peers.Fingerprints
	s.gs = grpc.NewServer(
		grpc.Creds(credentials.NewTLS(cfg.TLS)),
		grpc.ForceServerCodecV2(rawCodec{}),
		grpc.ChainUnaryInterceptor(auth.UnaryServerInterceptor(allowed), s.admitUnary),
		grpc.ChainStreamInterceptor(auth.StreamServerInterceptor(allowed), s.admitStream),
		grpc.UnknownServiceHandler(s.forward),
	)
	gatewayv1.RegisterGatewayControlServiceServer(s.gs, s)
	return s, nil
}

// Serve 在 lis 上提供服务，直到 [Server.Stop] 或监听器出错。
func (s *Server) Serve(lis net.Listener) error { return s.gs.Serve(lis) }

// Stop 立即停止服务并断开所有连接，同时进入失联保护。
func (s *Server) Stop() {
	s.Isolate()
	s.gs.Stop()
}

// Isolate 立即进入失联保护并结束当前心跳流（例如 unpair 之后）；内核须重建心跳流并重新同步才能恢复。
func (s *Server) Isolate() {
	s.cfg.Safety.Isolate()
	s.hbMu.Lock()
	if s.cur != nil {
		s.cur.supersede()
	}
	s.hbMu.Unlock()
}

// admit 是拦截链的第二环。
func (s *Server) admit(fullMethod string) error {
	if _, ok := controlMethods[fullMethod]; ok {
		return nil
	}
	return s.cfg.Safety.Admit(fullMethod)
}

func (s *Server) admitUnary(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	if err := s.admit(info.FullMethod); err != nil {
		return nil, err
	}
	return handler(ctx, req)
}

func (s *Server) admitStream(srv any, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
	if err := s.admit(info.FullMethod); err != nil {
		return err
	}
	return handler(srv, ss)
}

// requirePaired 是处理器内的纵深防御：即使拦截链被误配置，控制面的受保护方法也只对已配对内核开放。
func requirePaired(ctx context.Context) (gwcrypto.PeerAuth, error) {
	pa := auth.PeerFromContext(ctx)
	if !pa.Paired {
		return pa, status.Error(codes.Unauthenticated, "gateway: 连接未通过已配对内核认证")
	}
	return pa, nil
}

// Pair 实现 GatewayControlService.Pair，以握手中出示的客户端证书为准，错误经 [auth.StatusError] 固定文案返回。
func (s *Server) Pair(ctx context.Context, req *gatewayv1.PairRequest) (*gatewayv1.PairResponse, error) {
	res, err := s.cfg.Pairing.Pair(req.GetPairingCode(), req.GetKernelId(), auth.PeerFromContext(ctx))
	if err != nil {
		var denied *auth.DeniedError
		if errors.As(err, &denied) {
			s.log.Warn("配对被拒绝", slog.String("reason", string(denied.Reason)))
		} else {
			s.log.Warn("配对失败", slog.Bool("persist_error", errors.Is(err, auth.ErrPersist)))
		}
		return nil, auth.StatusError(err)
	}
	s.log.Info("内核配对成功", slog.String("kernel_id", req.GetKernelId()))
	return &gatewayv1.PairResponse{GatewayId: res.GatewayID, ServerCertFingerprint: res.ServerFingerprint, CaCertPem: res.CACertPEM}, nil
}

type pingMsg struct {
	ping *gatewayv1.HeartbeatPing
	err  error
}

// Heartbeat 实现双向心跳流：对每条 Ping 回一条带安全状态的 Pong。
// 流建立即进入“已建流、未同步”状态（仍是失联保护，直到本流上完成 SyncSafetyState）；流以任何原因结束都立即回到失联保护。
// 新流取代旧流（旧流以 Aborted 结束）；Ping 的 seq 为 0 或没有严格递增返回 InvalidArgument；
// 超时后迟到的心跳不能复活流（结束并要求重建）；已配对白名单在每条 Ping 上重新核对，unpair 后流立即以 Unauthenticated 结束。
func (s *Server) Heartbeat(stream grpc.BidiStreamingServer[gatewayv1.HeartbeatPing, gatewayv1.HeartbeatPong]) error {
	ctx := stream.Context()
	pa, err := requirePaired(ctx)
	if err != nil {
		return err
	}

	s.hbMu.Lock()
	st := s.cfg.Safety.OpenHeartbeat()
	me := &hbSession{superseded: make(chan struct{})}
	if s.cur != nil {
		s.cur.supersede()
	}
	s.cur = me
	s.hbMu.Unlock()
	s.log.Info("心跳流已建立")
	defer func() {
		s.cfg.Safety.Close(st)
		s.hbMu.Lock()
		if s.cur == me {
			s.cur = nil
		}
		s.hbMu.Unlock()
		s.log.Info("心跳流已结束，进入失联保护")
	}()

	msgs := make(chan pingMsg)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			p, err := stream.Recv()
			select {
			case msgs <- pingMsg{p, err}:
			case <-stop:
				return
			}
			if err != nil {
				return
			}
		}
	}()

	var lastSeq uint64
	for {
		select {
		case <-me.superseded:
			return status.Error(codes.Aborted, "gateway: 心跳流已被新流取代或网关已断开它")
		case <-ctx.Done():
			return status.FromContextError(ctx.Err()).Err()
		case m := <-msgs:
			if m.err != nil {
				if errors.Is(m.err, io.EOF) {
					return nil
				}
				return m.err
			}
			if !slices.Contains(s.cfg.Peers.Fingerprints(), pa.Fingerprint) {
				return status.Error(codes.Unauthenticated, "gateway: 内核已不在已配对白名单内")
			}
			seq := m.ping.GetSeq()
			if seq == 0 || seq <= lastSeq {
				return status.Error(codes.InvalidArgument, "gateway: 心跳 seq 必须从 1 开始严格递增")
			}
			lastSeq = seq
			if err := s.cfg.Safety.Beat(st); err != nil {
				return status.Error(codes.Unavailable, "gateway: 心跳已超时或流已失效，请重建心跳流并重新同步")
			}
			pong := &gatewayv1.HeartbeatPong{
				Seq:          seq,
				PingSentAtNs: m.ping.GetSentAtNs(),
				SentAtNs:     s.cfg.Clock.Now().UnixNano(),
				State:        safetyProto(s.cfg.Safety.Snapshot()),
			}
			if err := stream.Send(pong); err != nil {
				return err
			}
		}
	}
}

// SyncSafetyState 实现状态同步：记录内核急停状态，存在存活心跳流时解除失联保护，返回当前快照；nonce 原样回显。
func (s *Server) SyncSafetyState(ctx context.Context, req *gatewayv1.SyncSafetyStateRequest) (*gatewayv1.SyncSafetyStateResponse, error) {
	if _, err := requirePaired(ctx); err != nil {
		return nil, err
	}
	if n := req.GetReconcileNonce(); n == "" || len(n) > maxNonceBytes {
		return nil, status.Error(codes.InvalidArgument, "gateway: reconcile_nonce 必须非空且不超过 64 字节")
	}
	snap := s.cfg.Safety.Sync(req.GetHalted())
	s.log.Info("内核状态已同步", slog.Bool("halted", snap.Halted), slog.Bool("isolated", snap.Isolated))
	return &gatewayv1.SyncSafetyStateResponse{
		ReconcileNonce: req.GetReconcileNonce(),
		State:          safetyProto(snap),
		Rejections:     rejectionsProto(s.cfg.Safety.Rejections()),
		Plugins:        s.plugins(),
	}, nil
}

// GetGatewayStatus 返回对内核可见的只读状态。
func (s *Server) GetGatewayStatus(ctx context.Context, _ *gatewayv1.GetGatewayStatusRequest) (*gatewayv1.GetGatewayStatusResponse, error) {
	if _, err := requirePaired(ctx); err != nil {
		return nil, err
	}
	cfg := s.cfg.Safety.Guard().Config()
	return &gatewayv1.GetGatewayStatusResponse{
		GatewayId: s.cfg.GatewayID,
		Version:   s.cfg.Version,
		State:     safetyProto(s.cfg.Safety.Snapshot()),
		Guard:     &gatewayv1.GuardConfig{AllowedMethods: slices.Clone(cfg.AllowedMethods), MaxCallsPerMinute: cfg.MaxCallsPerMinute},
		Plugins:   s.plugins(),
	}, nil
}

// plugins 返回按 name 升序排列的托管插件摘要副本（不信任后端实现的排序）。
func (s *Server) plugins() []*gatewayv1.HostedPlugin {
	ps := slices.Clone(s.cfg.Backend.Plugins())
	slices.SortStableFunc(ps, func(a, b *gatewayv1.HostedPlugin) int { return strings.Compare(a.GetName(), b.GetName()) })
	return ps
}

func safetyProto(s Snapshot) *gatewayv1.SafetyState {
	return &gatewayv1.SafetyState{Isolated: s.Isolated, ExecutionDisabled: s.ExecutionDisabled, Halted: s.Halted}
}

func rejectionsProto(r Rejections) *gatewayv1.RejectionCounters {
	return &gatewayv1.RejectionCounters{
		Isolated: r.Isolated, Halted: r.Halted, ExecutionDisabled: r.ExecutionDisabled,
		NotAllowed: r.NotAllowed, RateLimited: r.RateLimited,
	}
}
