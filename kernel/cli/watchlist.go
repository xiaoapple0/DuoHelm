package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// 本文件是 duohelm watchlist 子命令：自选名单的查看、添加与删除，全部只是内核控制 API 的客户端。
// 代码格式由内核判断，命令行只检查有没有给参数、是不是空白。

const watchlistCodeHelp = "代码写作 6 位数字加交易所后缀，例如 600000.SH、510300.SH；只接受沪深股票与 ETF。"

func newWatchlistCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "watchlist",
		Short:         "管理自选名单（list、add、remove）",
		Long:          "查看与修改自选名单。" + watchlistCodeHelp,
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 list、add 或 remove（用 duohelm watchlist --help 查看用法）")
		},
	}
	cmd.AddCommand(newWatchlistListCmd(g, env),
		watchlistUpdateCmd(g, env, "add", "添加自选证券", "添加自选", "已添加", "原本就在名单里",
			func(codes []string) *kernelv1.UpdateWatchlistRequest {
				return &kernelv1.UpdateWatchlistRequest{Add: codes}
			},
			(*kernelv1.UpdateWatchlistResponse).GetAdded),
		watchlistUpdateCmd(g, env, "remove", "删除自选证券", "删除自选", "已删除", "原本就不在名单里",
			func(codes []string) *kernelv1.UpdateWatchlistRequest {
				return &kernelv1.UpdateWatchlistRequest{Remove: codes}
			},
			(*kernelv1.UpdateWatchlistResponse).GetRemoved),
	)
	return cmd
}

func newWatchlistListCmd(g *globals, env *Env) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "列出自选名单（按代码升序）与当前数量、上限",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.ListWatchlist(ctx, connect.NewRequest(&kernelv1.ListWatchlistRequest{}))
				if err != nil {
					return fmt.Errorf("列出自选: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printWatchlist(env.Stdout, resp.Msg.GetSymbols(), resp.Msg.GetLimit())
			})
		},
	}
}

// watchlistUpdateCmd 构造 watchlist add|remove <代码>...：两者只在请求字段与文案上不同。
// --json 输出响应消息；人类输出先说明哪些真的变了、哪些原本就在或不在，再列出操作后的名单。
func watchlistUpdateCmd(g *globals, env *Env, use, short, verb, done, unchanged string,
	request func([]string) *kernelv1.UpdateWatchlistRequest,
	applied func(*kernelv1.UpdateWatchlistResponse) []string) *cobra.Command {
	return &cobra.Command{
		Use:   use + " <代码>...",
		Short: short,
		Long:  short + "。整个请求全部成功或全部不生效。" + watchlistCodeHelp,
		Args:  cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			for _, code := range args {
				if err := requireName("证券代码", code); err != nil {
					return err
				}
			}
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.UpdateWatchlist(ctx, connect.NewRequest(request(args)))
				if err != nil {
					return fmt.Errorf("%s: %w", verb, err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				changed := applied(resp.Msg)
				var rest []string
				for _, code := range args {
					if !slices.Contains(changed, code) && !slices.Contains(rest, code) {
						rest = append(rest, code)
					}
				}
				for _, line := range []struct {
					label string
					codes []string
				}{{done, changed}, {unchanged, rest}} {
					if len(line.codes) == 0 {
						continue
					}
					if _, err := fmt.Fprintf(env.Stdout, "%s: %s\n", line.label, cell(strings.Join(line.codes, " "))); err != nil {
						return err
					}
				}
				return printWatchlist(env.Stdout, resp.Msg.GetSymbols(), resp.Msg.GetLimit())
			})
		},
	}
}

// printWatchlist 每行一只地输出名单，末行是“当前数量/上限”；空名单输出一行说明。
func printWatchlist(w io.Writer, symbols []string, limit int32) error {
	if len(symbols) == 0 {
		_, err := fmt.Fprintf(w, "自选名单是空的（0/%d）\n", limit)
		return err
	}
	for _, s := range symbols {
		if _, err := fmt.Fprintln(w, cell(s)); err != nil {
			return err
		}
	}
	_, err := fmt.Fprintf(w, "共 %d/%d 只\n", len(symbols), limit)
	return err
}
