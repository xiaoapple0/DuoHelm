package cli

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// defaultAuditTailLimit 是 `audit tail` 省略 --limit 时请求的条数（M3.4b 规格：最新 20 条）。
const defaultAuditTailLimit int32 = 20

func newAuditCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "audit",
		Short:         "查看与校验审计链（tail、verify）",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 tail 或 verify（用 duohelm audit --help 查看用法）")
		},
	}
	var limit int32
	tail := &cobra.Command{
		Use:   "tail",
		Short: "显示审计链最新的若干条记录（按 seq 升序，最新在最后）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				// descending=true 取链尾最新的 limit 条且最新在前；这里反转成按 seq 升序（与 tail 的阅读习惯一致）。
				resp, err := c.ListAudit(ctx, connect.NewRequest(&kernelv1.ListAuditRequest{Limit: limit, Descending: true}))
				if err != nil {
					return fmt.Errorf("读取审计记录: %w", err)
				}
				slices.Reverse(resp.Msg.Records)
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printAudit(env.Stdout, resp.Msg.GetRecords())
			})
		},
	}
	// 省略 --limit 时取 CLI 自己的默认 20（Issue #63：最新 20 条，区别于 ListAudit 面向通用分页的默认 100）；
	// 显式给出的任何值（含 0、负数、超上限）都原样交内核裁决，越界得到 InvalidArgument；客户端不重复内核的 1..1000 边界。
	tail.Flags().Int32Var(&limit, "limit", defaultAuditTailLimit, "最多显示的最新记录条数（越界由内核拒绝）")
	cmd.AddCommand(tail, &cobra.Command{
		Use:   "verify",
		Short: "校验审计链完整性；不通过时退出码为 1，并输出首个出错的 seq 与原因",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.VerifyAudit(ctx, connect.NewRequest(&kernelv1.VerifyAuditRequest{}))
				if err != nil {
					return fmt.Errorf("校验审计链: %w", err)
				}
				v := resp.Msg
				// 校验不通过是正常响应而不是 RPC 错误：先把结果完整输出（--json 时是响应文档），再以运行期错误退出（退出码 1）。
				if g.json {
					if err := writeJSON(env.Stdout, v); err != nil {
						return err
					}
				} else if err := printVerify(env.Stdout, v); err != nil {
					return err
				}
				if !v.GetValid() {
					return fmt.Errorf("审计链校验失败：首个出错 seq %d：%s", v.GetFailedSeq(), cell(v.GetReason()))
				}
				return nil
			})
		},
	})
	return cmd
}

func printAudit(w io.Writer, records []*kernelv1.AuditRecord) error {
	if len(records) == 0 {
		_, err := io.WriteString(w, "审计链为空\n")
		return err
	}
	rows := make([][]string, 0, len(records))
	for _, r := range records {
		rows = append(rows, []string{strconv.FormatInt(r.GetSeq(), 10), formatTimeNs(r.GetTsNs()), cell(r.GetActor()), cell(r.GetAction()), cell(r.GetPayloadJson())})
	}
	return writeTable(w, []string{"SEQ", "TIME", "ACTOR", "ACTION", "PAYLOAD"}, rows)
}

func printVerify(w io.Writer, v *kernelv1.VerifyAuditResponse) error {
	res := "通过"
	if !v.GetValid() {
		res = "失败"
	}
	out := fmt.Sprintf("审计链校验：%s\n记录数：%d\n链尾 seq：%d\n链尾哈希：%s\n", res, v.GetRecordCount(), v.GetTailSeq(), cell(v.GetTailHashHex()))
	if !v.GetValid() {
		out += fmt.Sprintf("首个出错 seq：%d\n原因：%s\n", v.GetFailedSeq(), cell(v.GetReason()))
	}
	_, err := io.WriteString(w, out)
	return err
}
