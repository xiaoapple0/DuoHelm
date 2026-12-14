package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/gateway/internal/admin"
	"github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1/gatewayv1connect"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// rpcTimeout 是一次管理调用的超时（经 context 控制，http.Client 本身没有整体超时）。
const rpcTimeout = 10 * time.Second

// unreachableError 表示无法连接本机运行中的网关：没有状态文件、状态文件不可信、连接被拒绝或 Token 被拒绝（退出码 3）。
// Msg 是给人看的说明，Err 是底层原因（仅供 Unwrap，不参与 Error()）；两者都不含 Token。
type unreachableError struct {
	msg string
	err error
}

func (e *unreachableError) Error() string { return e.msg }
func (e *unreachableError) Unwrap() error { return e.err }

// adminClient 是本机管理服务的客户端：每个请求都带 Token。它不实现任何格式化，Token 只存在于拦截器闭包里，
// 不会随 %v / %+v 输出。
type adminClient struct {
	gatewayv1connect.GatewayAdminServiceClient
	hc   *http.Client
	path string
}

func (c *adminClient) close() { c.hc.CloseIdleConnections() }

// dialAdmin 读取 <dir>/gateway-api.json 并构造客户端；它不发任何请求。状态文件不存在或不可信都返回
// [*unreachableError] 且不尝试连接（Fail-Closed）：不可信的状态文件里的地址与 Token 不能被使用。
func dialAdmin(dir string) (*adminClient, error) {
	path := filepath.Join(dir, admin.StateFileName)
	stt, err := apistate.ReadFile(dir, admin.StateFileName)
	switch {
	case errors.Is(err, apistate.ErrNotRunning):
		return nil, &unreachableError{err: err,
			msg: fmt.Sprintf("网关未运行：找不到状态文件 %s（请先启动 duohelm-gateway serve，或用 --data-dir 指定数据目录）", path)}
	case errors.Is(err, apistate.ErrInvalid):
		return nil, &unreachableError{err: err, msg: fmt.Sprintf("状态文件 %s 无效，拒绝连接: %v", path, err)}
	case err != nil:
		return nil, fmt.Errorf("读取状态文件 %s: %w", path, err)
	}
	auth := "Bearer " + stt.Token
	ic := connect.UnaryInterceptorFunc(func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			req.Header().Set("Authorization", auth)
			return next(ctx, req)
		}
	})
	hc := &http.Client{Transport: netguard.NewTransport()} // 只能拨回环、不读代理环境变量；Timeout 为 0，超时由 context 控制
	return &adminClient{
		GatewayAdminServiceClient: gatewayv1connect.NewGatewayAdminServiceClient(hc, "http://"+stt.Addr, connect.WithInterceptors(ic)),
		hc:                        hc,
		path:                      path,
	}, nil
}

// classify 把一次调用的错误分类：Token 被拒绝与连接被拒绝是 [*unreachableError]，其余带上操作名原样返回。
func (c *adminClient) classify(op string, err error) error {
	switch {
	case err == nil:
		return nil
	case connect.CodeOf(err) == connect.CodeUnauthenticated:
		return &unreachableError{err: err,
			msg: fmt.Sprintf("网关拒绝了请求的鉴权：状态文件 %s 里的 Token 与运行中的网关不一致（可能已重启，请重试）", c.path)}
	case isConnRefused(err):
		return &unreachableError{err: err,
			msg: fmt.Sprintf("无法连接网关：连接被拒绝，状态文件 %s 可能残留自已退出的网关", c.path)}
	}
	return fmt.Errorf("%s: %w", op, err)
}

// wsaeconnrefused 是 Windows 的 WSAECONNREFUSED：Go 的 syscall.ECONNREFUSED 在 Windows 上是另一个常量，errors.Is 对不上。
const wsaeconnrefused = 10061

func isConnRefused(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	var errno syscall.Errno
	return runtime.GOOS == "windows" && errors.As(err, &errno) && uintptr(errno) == wsaeconnrefused
}

// withAdmin 连接本机网关并在 rpcTimeout 内执行 fn，结束后关闭连接。fn 返回的错误由 fn 内的 [adminClient.classify] 分类。
func (g *globals) withAdmin(cmd *cobra.Command, env *Env, fn func(ctx context.Context, c *adminClient) error) error {
	dir, err := g.resolveDataDir(cmd, env)
	if err != nil {
		return err
	}
	c, err := dialAdmin(dir)
	if err != nil {
		return err
	}
	defer c.close()
	ctx, cancel := context.WithTimeout(cmd.Context(), rpcTimeout)
	defer cancel()
	return fn(ctx, c)
}
