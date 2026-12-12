package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

func newStatusCmd(g *globals, env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "显示内核状态：版本、已运行时长、急停、插件与任务计数",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := g.dial(cmd.Context(), env)
			if err != nil {
				return err
			}
			defer c.Close()
			ctx, cancel := context.WithTimeout(cmd.Context(), rpcTimeout)
			defer cancel()
			resp, err := c.GetStatus(ctx, connect.NewRequest(&kernelv1.GetStatusRequest{}))
			if err != nil {
				return fmt.Errorf("查询内核状态: %w", err)
			}
			if g.json {
				return writeJSON(env.Stdout, resp.Msg)
			}
			return printStatus(env.Stdout, resp.Msg, env.Clock.Now())
		},
	}
}

// printStatus 输出面向人阅读的状态（不保证稳定）。急停状态单独成块并醒目标出。
func printStatus(w io.Writer, st *kernelv1.GetStatusResponse, now time.Time) error {
	var b strings.Builder
	fmt.Fprintf(&b, "内核版本：%s\n", st.GetKernelVersion())
	fmt.Fprintf(&b, "API 版本：%d\n", st.GetApiVersion())
	fmt.Fprintf(&b, "已运行：%s\n", formatUptime(now.Sub(time.Unix(0, st.GetStartedAtNs()))))
	if h := st.GetHalt(); h.GetHalted() {
		b.WriteString("急停：!!! 已急停 !!!（调度器不会触发任务，用 duohelm resume 解除）\n")
		if h.GetSinceNs() > 0 {
			fmt.Fprintf(&b, "  自：%s\n", time.Unix(0, h.GetSinceNs()).Format("2006-01-02 15:04:05 -07:00"))
		}
		if h.GetReason() != "" {
			fmt.Fprintf(&b, "  原因：%s\n", h.GetReason())
		}
		if h.GetByClient() != "" {
			fmt.Fprintf(&b, "  发起方：%s\n", h.GetByClient())
		}
	} else {
		b.WriteString("急停：未急停\n")
	}
	fmt.Fprintf(&b, "插件：%s\n", formatPluginCounts(st.GetPlugins()))
	fmt.Fprintf(&b, "任务：%d\n", st.GetTaskCount())
	_, err := io.WriteString(w, b.String())
	return err
}

// formatPluginCounts 输出“共 N（active 2，off 1）”，只列出非零状态，状态顺序固定。
func formatPluginCounts(p *kernelv1.PluginCounts) string {
	parts := []struct {
		name string
		n    int32
	}{
		{"active", p.GetActive()}, {"starting", p.GetStarting()}, {"paused", p.GetPaused()},
		{"off", p.GetOff()}, {"failed", p.GetFailed()}, {"incompatible", p.GetIncompatible()},
	}
	var total int32
	var nz []string
	for _, x := range parts {
		total += x.n
		if x.n > 0 {
			nz = append(nz, fmt.Sprintf("%s %d", x.name, x.n))
		}
	}
	if len(nz) == 0 {
		return fmt.Sprintf("共 %d", total)
	}
	return fmt.Sprintf("共 %d（%s）", total, strings.Join(nz, "，"))
}

// formatUptime 输出“1 天 2 小时 3 分 4 秒”，省略高位的零；负值（时钟回拨）按 0 秒显示。
func formatUptime(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	secs := int64(d / time.Second)
	days, hours, mins, s := secs/86400, secs%86400/3600, secs%3600/60, secs%60
	var parts []string
	if days > 0 {
		parts = append(parts, fmt.Sprintf("%d 天", days))
	}
	if days > 0 || hours > 0 {
		parts = append(parts, fmt.Sprintf("%d 小时", hours))
	}
	if days > 0 || hours > 0 || mins > 0 {
		parts = append(parts, fmt.Sprintf("%d 分", mins))
	}
	parts = append(parts, fmt.Sprintf("%d 秒", s))
	return strings.Join(parts, " ")
}
