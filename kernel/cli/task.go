package cli

import (
	"context"
	"fmt"
	"io"

	"connectrpc.com/connect"
	"github.com/spf13/cobra"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

func newTaskCmd(g *globals, env *Env) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "task",
		Short:         "查看调度任务与运行记录（list、runs）",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(*cobra.Command, []string) error {
			return Usagef("缺少子命令 list 或 runs（用 duohelm task --help 查看用法）")
		},
	}
	cmd.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "列出调度器里注册的全部任务（按 ID 升序）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.ListTasks(ctx, connect.NewRequest(&kernelv1.ListTasksRequest{}))
				if err != nil {
					return fmt.Errorf("列出任务: %w", err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printTasks(env.Stdout, resp.Msg.GetTasks())
			})
		},
	})
	var limit int32
	runs := &cobra.Command{
		Use:   "runs <任务ID>",
		Short: "列出某个任务最近的运行记录（最新在前）",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := args[0]
			if err := requireName("任务 ID", id); err != nil {
				return err
			}
			return g.withClient(cmd, env, rpcTimeout, func(ctx context.Context, c *client.Client) error {
				resp, err := c.ListTaskRuns(ctx, connect.NewRequest(&kernelv1.ListTaskRunsRequest{TaskId: id, Limit: limit}))
				if err != nil {
					return fmt.Errorf("列出任务 %s 的运行记录: %w", cell(id), err)
				}
				if g.json {
					return writeJSON(env.Stdout, resp.Msg)
				}
				return printTaskRuns(env.Stdout, resp.Msg.GetRuns())
			})
		},
	}
	// 范围（默认 50、上限 500）由内核裁决，越界得到 InvalidArgument；客户端不重复这套边界，避免两处漂移。
	runs.Flags().Int32Var(&limit, "limit", 0, "最多返回的条数（0 表示内核默认值，越界由内核拒绝）")
	cmd.AddCommand(runs)
	return cmd
}

func printTasks(w io.Writer, tasks []*kernelv1.TaskInfo) error {
	if len(tasks) == 0 {
		_, err := io.WriteString(w, "没有任务\n")
		return err
	}
	rows := make([][]string, 0, len(tasks))
	for _, t := range tasks {
		rows = append(rows, []string{cell(t.GetId()), cell(t.GetHandler()), yesNo(t.GetEnabled()), formatOptTimeNs(t.NextRunNs), cell(t.GetTriggerSummary())})
	}
	return writeTable(w, []string{"ID", "HANDLER", "ENABLED", "NEXT RUN", "TRIGGER"}, rows)
}

func printTaskRuns(w io.Writer, runs []*kernelv1.TaskRun) error {
	if len(runs) == 0 {
		_, err := io.WriteString(w, "没有运行记录\n")
		return err
	}
	rows := make([][]string, 0, len(runs))
	for _, r := range runs {
		rows = append(rows, []string{
			cell(r.GetRunId()), cell(r.GetStatus()), formatTimeNs(r.GetScheduledForNs()),
			formatOptTimeNs(r.StartedAtNs), formatOptTimeNs(r.FinishedAtNs), cell(r.GetReason()),
		})
	}
	return writeTable(w, []string{"RUN ID", "STATUS", "SCHEDULED", "STARTED", "FINISHED", "REASON"}, rows)
}
