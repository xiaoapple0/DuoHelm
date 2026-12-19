package cli

import (
	"context"
	"fmt"
	"io"
	"time"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// pluginOpTimeout 是插件启停暂停的超时：停用要等插件有序退出，清单允许的最长 Shutdown 时限是 30 秒，
// 再留出余量，不能沿用查询用的 10 秒，否则内核还在处理时客户端先报超时。
const pluginOpTimeout = 60 * time.Second

// pluginResponse 是 Start / Stop / PausePlugin 三个响应消息的共同形态：都带操作返回时刻的插件快照。
type pluginResponse interface {
	proto.Message
	GetPlugin() *kernelv1.PluginInfo
}

var pluginTableHeader = []string{"NAME", "PLUGIN ID", "STATE", "DISABLED", "REASON"}

func newPluginCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "plugin",
		Short:         "查看与操作插件（list、start、stop、pause）并准备插件环境（setup）",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 list、start、stop、pause 或 setup（用 duohelm plugin --help 查看用法）")
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "列出全部插件及其状态（按名称升序）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.ListPlugins(ctx, connect.NewRequest(&kernelv1.ListPluginsRequest{}))
				if err != nil {
					return fmt.Errorf("列出插件: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printPlugins(env.Stdout, resp.Msg.GetPlugins())
			})
		},
	})
	cmd.AddCommand(
		pluginOpCmd(g, env, "start", "启动（或恢复）插件，并清除“用户停用”标记", "启动插件",
			func(ctx context.Context, c *client.Client, name string) (pluginResponse, error) {
				r, err := c.StartPlugin(ctx, connect.NewRequest(&kernelv1.StartPluginRequest{Name: name}))
				if err != nil {
					return nil, err
				}
				return r.Msg, nil
			}),
		pluginOpCmd(g, env, "stop", "停用插件，并持久化“用户停用”（内核重启后也不自动启动）", "停用插件",
			func(ctx context.Context, c *client.Client, name string) (pluginResponse, error) {
				r, err := c.StopPlugin(ctx, connect.NewRequest(&kernelv1.StopPluginRequest{Name: name}))
				if err != nil {
					return nil, err
				}
				return r.Msg, nil
			}),
		pluginOpCmd(g, env, "pause", "暂停插件（不自动重启，用 start 恢复；不持久化）", "暂停插件",
			func(ctx context.Context, c *client.Client, name string) (pluginResponse, error) {
				r, err := c.PausePlugin(ctx, connect.NewRequest(&kernelv1.PausePluginRequest{Name: name}))
				if err != nil {
					return nil, err
				}
				return r.Msg, nil
			}),
		newPluginSetupCmd(g, env),
	)
	return cmd
}

// pluginOpCmd 构造 plugin start|stop|pause <name>：三者只在调用的 RPC 上不同。
// --json 输出各自的响应消息（里面是 plugin 快照）；人类输出是只含该插件一行的同一张表。
func pluginOpCmd(g *globals, env *Env, use, short, verb string,
	call func(context.Context, *client.Client, string) (pluginResponse, error)) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <插件名>",
		Short: short,
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := requireName("插件名", name); err != nil {
				return err
			}
			return g.withClient(cmd, env, pluginOpTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := call(ctx, c, name)
				if err != nil {
					return fmt.Errorf("%s %s: %w", verb, cell(name), err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp)
				}
				return printPlugins(env.Stdout, []*kernelv1.PluginInfo{resp.GetPlugin()})
			})
		},
	}
}

// printPlugins 输出插件表；没有插件时输出一行说明而不是只有表头。
func printPlugins(w io.Writer, plugins []*kernelv1.PluginInfo) error {
	if len(plugins) == 0 {
		_, err := io.WriteString(w, "没有插件\n")
		return err
	}
	rows := make([][]string, 0, len(plugins))
	for _, p := range plugins {
		rows = append(rows, []string{cell(p.GetName()), cell(p.GetPluginId()), pluginStateName(p), yesNo(p.GetDisabled()), cell(p.GetReason())})
	}
	return writeTable(w, pluginTableHeader, rows)
}

// pluginStateName 把状态枚举转成小写短名；自动暂停标出 paused(auto)，未知取值原样展示为 unknown。
func pluginStateName(p *kernelv1.PluginInfo) string {
	switch p.GetState() {
	case kernelv1.PluginState_PLUGIN_STATE_OFF:
		return "off"
	case kernelv1.PluginState_PLUGIN_STATE_STARTING:
		return "starting"
	case kernelv1.PluginState_PLUGIN_STATE_ACTIVE:
		return "active"
	case kernelv1.PluginState_PLUGIN_STATE_PAUSED:
		if p.GetAutoPaused() {
			return "paused(auto)"
		}
		return "paused"
	case kernelv1.PluginState_PLUGIN_STATE_FAILED:
		return "failed"
	case kernelv1.PluginState_PLUGIN_STATE_INCOMPATIBLE:
		return "incompatible"
	}
	return "unknown"
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
