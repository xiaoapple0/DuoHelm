package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

// resumeConfirmWord 是交互确认时用户必须输入的词（区分大小写，忽略首尾空白）。
const resumeConfirmWord = "resume"

// haltDetailLines 输出急停状态的“自 / 原因 / 发起方”缩进行（没有的字段不输出）；原因与发起方来自内核乃至其他客户端，经 [cell] 转义。
func haltDetailLines(h *kernelv1.HaltState) string {
	var b strings.Builder
	if h.GetSinceNs() > 0 {
		fmt.Fprintf(&b, "  自：%s\n", formatTimeNs(h.GetSinceNs()))
	}
	if h.GetReason() != "" {
		fmt.Fprintf(&b, "  原因：%s\n", cell(h.GetReason()))
	}
	if h.GetByClient() != "" {
		fmt.Fprintf(&b, "  发起方：%s\n", cell(h.GetByClient()))
	}
	return b.String()
}

func newHaltCmd(g *globals, env *Env) *cobra.Command {
	var reason string
	cmd := &cobra.Command{
		Use:   "halt",
		Short: "全局急停：调度器不再触发任务（立即执行，不需要确认）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.Halt(ctx, connect.NewRequest(&kernelv1.HaltRequest{Reason: reason}))
				if err != nil {
					return fmt.Errorf("急停: %w", err)
				}
				// 契约：Halt 成功后一定处于急停。内核返回别的状态说明两端对不上，不能向用户报“已急停”。
				if !resp.Msg.GetHalt().GetHalted() {
					return errors.New("急停: 内核返回的状态不是已急停（契约不一致），请用 duohelm status 核对")
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				_, err = io.WriteString(env.Stdout, "急停：!!! 已急停 !!!（调度器不会触发任务，用 duohelm resume 解除）\n"+haltDetailLines(resp.Msg.GetHalt()))
				return err
			})
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "急停原因（可选，最长 256 字节，由内核校验）")
	return cmd
}

func newResumeCmd(g *globals, env *Env) *cobra.Command {
	var (
		reason string
		yes    bool
	)
	cmd := &cobra.Command{
		Use:   "resume",
		Short: "解除全局急停（需要确认：终端里输入 resume，或加 --yes）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := g.checkDataDir(cmd); err != nil {
				return err
			}
			if !yes {
				if err := confirmResume(cmd.Context(), env); err != nil {
					return err
				}
			}
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.Resume(ctx, connect.NewRequest(&kernelv1.ResumeRequest{Reason: reason}))
				if err != nil {
					return fmt.Errorf("解除急停: %w", err)
				}
				if resp.Msg.GetHalt().GetHalted() {
					return errors.New("解除急停: 内核返回的状态仍是已急停（契约不一致），请用 duohelm status 核对")
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				_, err = io.WriteString(env.Stdout, "急停：已解除（调度器恢复触发任务）\n")
				return err
			})
		},
	}
	cmd.Flags().StringVar(&reason, "reason", "", "解除原因（可选，最长 256 字节，由内核校验）")
	cmd.Flags().BoolVar(&yes, "yes", false, "跳过确认（脚本与非终端环境必须显式给出）")
	return cmd
}

// confirmResume 在没有 --yes 时要求人工确认：标准输入是终端才提示并等待输入 resume；
// 不是终端（或没有注入终端检测 / 标准输入，Fail-Closed）直接以用法错误拒绝，绝不静默执行。
// 提示写 stderr，保证 --json 时 stdout 只有结果文档。
func confirmResume(ctx context.Context, env *Env) error {
	if env.Stdin == nil || env.IsTerminal == nil || !env.IsTerminal(env.Stdin) {
		return Usagef("解除急停需要确认：标准输入不是终端，请加 --yes 显式确认")
	}
	if _, err := fmt.Fprintf(env.Stderr, "解除急停后调度器会恢复触发任务。确认请输入 %s 并回车：", resumeConfirmWord); err != nil {
		return err
	}
	// 读标准输入可能一直阻塞：放进 goroutine，让收到停止请求（Ctrl+C）时能及时返回。
	type line struct {
		s   string
		err error
	}
	ch := make(chan line, 1)
	go func() {
		s, err := bufio.NewReader(env.Stdin).ReadString('\n')
		ch <- line{s, err}
	}()
	select {
	case <-ctx.Done():
		return fmt.Errorf("已取消，未解除急停: %w", ctx.Err())
	case l := <-ch:
		// 输入到 EOF 但没有换行时，已读到的内容仍按输入处理；什么都没读到（l.s 为空）自然不等于确认词。
		if strings.TrimSpace(l.s) != resumeConfirmWord {
			return errors.New("没有输入 " + resumeConfirmWord + "，已取消，未解除急停")
		}
		return nil
	}
}
