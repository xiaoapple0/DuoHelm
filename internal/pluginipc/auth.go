package pluginipc

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

const (
	authKey      = "authorization"
	bearerPrefix = "Bearer "
)

// errUnauthenticated 是服务端对一切鉴权失败返回的统一错误：不区分“缺失”与“错误”，也不含任何 Token 内容。
var errUnauthenticated = status.Error(codes.Unauthenticated, "pluginipc: 缺少或无效的会话 Token")

// withToken 返回附加了 authorization: Bearer <token> 的出站 ctx。调用方 ctx 里已有的 authorization 会被覆盖
// （而不是追加成两条——服务端拒绝多条 authorization），保证本包的 Token 总是唯一的那一条。
func withToken(ctx context.Context, tok Token) context.Context {
	md, _ := metadata.FromOutgoingContext(ctx)
	md = md.Copy()
	md.Set(authKey, bearerPrefix+tok.Reveal())
	return metadata.NewOutgoingContext(ctx, md)
}

// ClientUnaryInterceptor 给一元 RPC 附加会话 Token。Token 无效时返回错误（fail closed）。
func ClientUnaryInterceptor(tok Token) (grpc.UnaryClientInterceptor, error) {
	if !tok.Valid() {
		return nil, ErrInvalidToken
	}
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		return invoker(withToken(ctx, tok), method, req, reply, cc, opts...)
	}, nil
}

// ClientStreamInterceptor 给流式 RPC（含双向流）附加会话 Token。Token 无效时返回错误（fail closed）。
func ClientStreamInterceptor(tok Token) (grpc.StreamClientInterceptor, error) {
	if !tok.Valid() {
		return nil, ErrInvalidToken
	}
	return func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
		return streamer(withToken(ctx, tok), desc, cc, method, opts...)
	}, nil
}

// tokenMatches 用 crypto/subtle.ConstantTimeCompare 比较。先各取 SHA-256 再比较：
// ConstantTimeCompare 对长度不同的输入直接返回 0，取摘要后长度恒定，不泄露期望 Token 的长度；
// 同时 ConstantTimeCompare(nil, nil) == 1，空 Token 在上游已被拒绝，这里不依赖它。
func tokenMatches(want Token, got string) bool {
	if !want.Valid() || got == "" {
		return false
	}
	a, b := sha256.Sum256([]byte(want.Reveal())), sha256.Sum256([]byte(got))
	return subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

// authorize 校验入站元数据：authorization 必须恰好一条且严格以 "Bearer " 开头，Token 必须匹配。
func authorize(ctx context.Context, want Token) error {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return errUnauthenticated
	}
	vals := md.Get(authKey)
	if len(vals) != 1 {
		return errUnauthenticated
	}
	got, ok := strings.CutPrefix(vals[0], bearerPrefix)
	if !ok || !tokenMatches(want, got) {
		return errUnauthenticated
	}
	return nil
}

// ServerUnaryInterceptor 是一元 RPC 的服务端校验器：不匹配返回 codes.Unauthenticated，业务 handler 不会被调用。
func ServerUnaryInterceptor(tok Token) (grpc.UnaryServerInterceptor, error) {
	if !tok.Valid() {
		return nil, ErrInvalidToken
	}
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := authorize(ctx, tok); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}, nil
}

// ServerStreamInterceptor 是流式 RPC（含双向流）的服务端校验器：不匹配返回 codes.Unauthenticated，业务 handler 不会被调用。
func ServerStreamInterceptor(tok Token) (grpc.StreamServerInterceptor, error) {
	if !tok.Valid() {
		return nil, ErrInvalidToken
	}
	return func(srv any, ss grpc.ServerStream, _ *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := authorize(ss.Context(), tok); err != nil {
			return err
		}
		return handler(srv, ss)
	}, nil
}

// NewServer 创建已装好服务端校验器的 gRPC Server（一元与流式都覆盖），调用方只需注册服务并 Serve。Token 无效返回错误。
//
// 校验器占用 grpc.UnaryInterceptor / grpc.StreamInterceptor 这两个“单拦截器”槽位：grpc 保证它们恒先于所有
// grpc.ChainUnaryInterceptor / ChainStreamInterceptor 执行，所以调用方经 opts 追加的 Chain* 拦截器一定排在鉴权之后，
// 未鉴权请求到不了它们。调用方若自己再传 grpc.UnaryInterceptor / grpc.StreamInterceptor，grpc 会 panic
// （“已设置，不能重置”），这是有意为之：比静默把调用方拦截器排到鉴权之前更安全。需要追加拦截器时请用 Chain* 选项。
func NewServer(tok Token, opts ...grpc.ServerOption) (*grpc.Server, error) {
	unary, err := ServerUnaryInterceptor(tok)
	if err != nil {
		return nil, err
	}
	stream, err := ServerStreamInterceptor(tok)
	if err != nil {
		return nil, err
	}
	all := append([]grpc.ServerOption{grpc.UnaryInterceptor(unary), grpc.StreamInterceptor(stream)}, opts...)
	return grpc.NewServer(all...), nil
}
