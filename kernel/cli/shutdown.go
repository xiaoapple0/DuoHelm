package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/spf13/cobra"

	"github.com/xiaoapple0/duohelm/kernel/client"
)

// defaultShutdownWait 是 duohelm shutdown 等待内核退出的默认时限：内核停机时每个插件各有最长 30 秒的有序退出时限，
// 且各插件并发停用，所以 30 秒覆盖正常停机；仍然超时说明有插件卡住，由进程树强杀兜底，用户可用 --wait 调大。
const defaultShutdownWait = 30 * time.Second

// shutdownResult 是 duohelm shutdown --json 的输出文档（与 update 命令一样，这是本 CLI 里不是 protojson 的 --json 输出：
// “是否已确认退出”是客户端观察到的事实，不在 ShutdownResponse 里）。字段名固定，只追加不改名。
type shutdownResult struct {
	// Accepted 为 true 表示内核已受理停机请求（已写 kernel.shutdown 审计）。
	Accepted bool `json:"accepted"`
	// AlreadyInProgress 为 true 表示停机此前已被受理，本次没有重复写审计。
	AlreadyInProgress bool `json:"already_in_progress"`
	// Stopped 为 true 表示已确认内核退出：状态文件 api.json 已消失且端口不再接受连接；--wait 0 时恒为 false（没有等待）。
	Stopped bool `json:"stopped"`
}

func newShutdownCmd(g *globals, env *Env) *cobra.Command {
	var (
		reason string
		wait   time.Duration
	)
	cmd := &cobra.Command{
		Use:   "shutdown",
		Short: "请求本机内核有序停机：写 kernel.shutdown 审计，停用全部插件，等待内核退出",
		Long: "请求本机内核有序停机（与向 daemon 发送 SIGTERM 走同一条停机路径），先写 kernel.shutdown 审计。\n" +
			"默认等待内核真正退出（状态文件 api.json 消失且端口关闭）；--wait 0 只确认内核已受理、不等待退出。\n" +
			"只能经本机回环控制 API 调用。退出码：0 已受理且（若等待）已退出；1 被拒绝、等待超时或其他失败；3 内核未运行。",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if wait < 0 {
				return Usagef("--wait 不能为负数")
			}
			c, err := g.dial(cmd, env)
			if err != nil {
				return err
			}
			defer c.Close()
			rctx, cancel := context.WithTimeout(cmd.Context(), rpcTimeout)
			resp, err := c.RequestShutdown(rctx, client.ShutdownOptions{Reason: reason})
			cancel()
			if err != nil {
				return fmt.Errorf("请求停机: %w", err)
			}
			res := shutdownResult{Accepted: true, AlreadyInProgress: resp.GetAlreadyInProgress()}
			if wait > 0 {
				wctx, wcancel := context.WithTimeout(cmd.Context(), wait)
				defer wcancel()
				if err := c.WaitStopped(wctx); err != nil {
					return fmt.Errorf("内核已受理停机，但 %s 内没有确认退出: %w", wait, err)
				}
				res.Stopped = true
			}
			if g.json {
				raw, err := json.MarshalIndent(res, "", "  ")
				if err != nil {
					return err
				}
				_, err = fmt.Fprintf(env.Stdout, "%s\n", raw)
				return err
			}
			return writeShutdownHuman(env.Stdout, res)
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "停机原因（可选，最长 256 字节，由内核校验并写入 kernel.shutdown 审计）")
	cmd.Flags().DurationVar(&wait, "wait", defaultShutdownWait, "等待内核退出的时限；0 表示只确认已受理、不等待")
	return cmd
}

func writeShutdownHuman(w io.Writer, res shutdownResult) error {
	msg := "停机：内核已受理停机请求"
	if res.AlreadyInProgress {
		msg = "停机：内核此前已受理停机请求，正在停机"
	}
	switch {
	case res.Stopped:
		msg += "，已退出（状态文件已移除，端口已关闭）\n"
	default:
		msg += "（没有等待退出：--wait 0）\n"
	}
	_, err := io.WriteString(w, msg)
	return err
}
