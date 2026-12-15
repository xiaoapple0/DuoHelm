package server

import (
	"context"

	"google.golang.org/grpc"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
)

// Backend 是网关转发调用的后端：它提供到托管插件的 gRPC 连接。网关对转发的方法不做任何协议解析，
// 只把字节原样交给 Conn 返回的连接，所以同一个插件在本地运行和装进网关时，对内核暴露的契约完全一致。
// 真实子进程后端由 gateway/internal/host 实现（G2e，serve --plugin-dir 选用）；本包提供进程内模拟回声后端 [EchoBackend]（不带 --plugin-dir 时使用）。实现必须并发安全。
type Backend interface {
	// Conn 返回到托管插件的连接；插件不可用时返回错误（转发层对客户端只报告固定的 Unavailable，不回显该错误）。
	// 调用方不得关闭返回的连接，其生命周期归 Backend 所有。
	Conn(ctx context.Context) (grpc.ClientConnInterface, error)
	// Plugins 返回托管插件的摘要，按 name 升序排列。
	Plugins() []*gatewayv1.HostedPlugin
}
