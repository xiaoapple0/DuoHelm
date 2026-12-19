package client

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

const (
	// stopPollInterval 是 [Client.WaitStopped] 两次检查之间的间隔（经注入的 Clock 计时）。
	stopPollInterval = 100 * time.Millisecond
	// stopDialTimeout 是 [Client.WaitStopped] 探测端口是否已关闭时单次拨号的上限。Windows 对已关闭回环端口的 SYN 重试约 2 秒才返回
	// “拒绝连接”，上限短于它会先超时而被判为“尚未确认”，一直等到 --wait 耗尽；与 desktop 的 DefaultProbeTimeout（5 秒）取同一口径。
	// 拨号的 ctx 派生自调用方，更短的 --wait 仍会立即生效。
	stopDialTimeout = 5 * time.Second
)

// ShutdownOptions 是 [Client.RequestShutdown] 的参数；全部可选，含义与 ShutdownRequest 一致，由内核校验。
type ShutdownOptions struct {
	// Reason 是停机原因，写入 kernel.shutdown 审计。
	Reason string
	// UpdateToVersion 与 ArtifactSHA256 只在更新场景给出：即将更新到的版本与新版本安装包的 SHA-256（64 位小写十六进制），
	// 写入同一条 kernel.shutdown 审计，供更新追溯；给出 ArtifactSHA256 时必须同时给出 UpdateToVersion。
	UpdateToVersion string
	ArtifactSHA256  string
}

// RequestShutdown 请求本机内核有序停机（KernelService.Shutdown）：内核先写 kernel.shutdown 审计，再走与 SIGTERM 相同的停机流程。
// 返回 nil 只表示内核已受理，不表示它已经退出：需要确认退出时再调用 [Client.WaitStopped]。
// 只有经本机回环控制 API 才能调用；参数不合法返回 InvalidArgument，审计写入失败返回 Internal（内核不会停机）。
func (c *Client) RequestShutdown(ctx context.Context, opts ShutdownOptions) (*kernelv1.ShutdownResponse, error) {
	resp, err := c.Shutdown(ctx, connect.NewRequest(&kernelv1.ShutdownRequest{
		Reason: opts.Reason, UpdateToVersion: opts.UpdateToVersion, ArtifactSha256: opts.ArtifactSHA256,
	}))
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}

// WaitStopped 阻塞到本客户端连接的那个内核实例确实退出：状态文件 api.json 已不存在（或已被另一个实例的状态替换），
// 并且状态文件记录的端口已不再接受连接。ctx 到期返回的错误包装了 ctx.Err() 并写明最后一次观察到的状态，
// 绝不把“还没等到”当作已退出（Fail-Closed）：状态文件读取失败（权限、内容无效）与端口探测的非“拒绝连接”错误都视为尚未确认。
// 轮询间隔经注入的 [Clock] 计时。
func (c *Client) WaitStopped(ctx context.Context) error {
	dir := filepath.Dir(c.path)
	var last string
	for {
		stopped, why := c.stopped(ctx, dir)
		if stopped {
			return nil
		}
		last = why
		timer := c.clock.NewTimer(c.clock.Now().Add(stopPollInterval))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("等待内核退出被中断（%s）: %w", last, ctx.Err())
		case <-timer.C():
		}
	}
}

// stopped 做一次检查，返回是否已确认退出；未确认时 why 是人类可读的最后观察。
func (c *Client) stopped(ctx context.Context, dir string) (stopped bool, why string) {
	st, err := apistate.Read(dir)
	switch {
	case errors.Is(err, apistate.ErrNotRunning):
		// 状态文件已删除：再确认端口真的关了（文件由内核在关闭控制 API 之后删除，但不同平台的监听套接字释放时机不同）。
	case err != nil:
		return false, fmt.Sprintf("状态文件 %s 读取失败: %v", c.path, err)
	case st.Token != c.state.Token || st.StartedAtNs != c.state.StartedAtNs || st.PID != c.state.PID:
		return true, "" // 状态文件已被另一个内核实例替换：我们连接的那个实例已经退出
	default:
		return false, fmt.Sprintf("状态文件 %s 仍然存在", c.path)
	}
	dctx, cancel := context.WithTimeout(ctx, stopDialTimeout)
	defer cancel()
	conn, err := netguard.DialContext(dctx, "tcp", c.state.Addr)
	switch {
	case err == nil:
		_ = conn.Close()
		return false, fmt.Sprintf("状态文件已删除，但 %s 仍在接受连接", c.state.Addr)
	case isConnRefused(err):
		return true, ""
	}
	return false, fmt.Sprintf("状态文件已删除，探测端口 %s 未得到“拒绝连接”: %v", c.state.Addr, err)
}
