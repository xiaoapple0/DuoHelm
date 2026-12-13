package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/kernel/client"
)

func newEventsCmd(g *globals, env *Env) *cobra.Command {
	var topics []string
	cmd := &cobra.Command{
		Use:   "events",
		Short: "持续打印内核事件，直到 Ctrl+C（--json 为每行一个 JSON）",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			for _, t := range topics {
				// 只拦截会让内核必然拒绝的空白笔误；前缀的命名规则由内核校验（InvalidArgument，退出码 1），客户端不复制它。
				if strings.TrimSpace(t) == "" {
					return Usagef("--topic 不能为空白（不写 --topic 表示订阅全部事件）")
				}
			}
			return runEvents(cmd, g, env, topics)
		},
	}
	cmd.Flags().StringArrayVar(&topics, "topic", nil, "只订阅这个 Topic 前缀（按 . 分段匹配，可重复；默认全部事件）")
	return cmd
}

// runEvents 订阅事件流并持续输出。它不设整体超时（事件流可以无限长），结束原因决定退出码：
// 收到停止请求（Ctrl+C）为 nil（退出码 0）；看门狗超时、连接断开、内核关闭事件流都是运行期错误（退出码 1，不自动重连）；
// 一开始就连不上 / 鉴权失败沿用 [client.Err*] 分类（退出码 3）。
func runEvents(cmd *cobra.Command, g *globals, env *Env, topics []string) error {
	c, err := g.dial(cmd, env)
	if err != nil {
		return err
	}
	defer c.Close()
	ctx := cmd.Context()
	s := c.Watch(ctx, topics)
	defer func() { _ = s.Close() }() // 关闭只是回收资源，流的结束原因已由 Err 给出

	for s.Receive() {
		ev := s.Event()
		if err := writeEvent(env.Stdout, ev, g.json); err != nil {
			return fmt.Errorf("输出事件: %w", err)
		}
	}
	err = s.Err()
	switch {
	case errors.Is(err, client.ErrStreamIdle):
		// 看门狗先置标志再取消流，所以即使同时收到停止请求，也如实报告空闲超时。
		return fmt.Errorf("事件流中断：%w（不会自动重连，请重新运行 duohelm events）", err)
	case ctx.Err() != nil:
		return nil // Ctrl+C / 收到停止信号：正常退出
	case err == nil:
		return errors.New("事件流中断：内核关闭了事件流（内核可能已停机，不会自动重连，请重新运行 duohelm events）")
	}
	var ce *client.Error
	if errors.As(err, &ce) {
		return err // 未运行 / 鉴权失败：退出码 3，信息已带说明
	}
	return fmt.Errorf("事件流中断：%w（不会自动重连，请重新运行 duohelm events）", err)
}

// writeEvent 输出一条事件。Heartbeat 与没有可识别 payload 的事件（旧客户端遇到新类型）不输出：
// 前者只是保活，后者按契约忽略。JSON 模式一行一个事件（JSON Lines），EventsDropped 也只是其中一行，不额外插入提示，
// 让 stdout 始终是纯 JSON Lines；人类模式输出一行可读文本。
func writeEvent(w io.Writer, ev *kernelv1.Event, asJSON bool) error {
	if ev == nil || ev.GetPayload() == nil {
		return nil
	}
	if _, hb := ev.GetPayload().(*kernelv1.Event_Heartbeat); hb {
		return nil
	}
	if asJSON {
		return writeJSONLine(w, ev)
	}
	_, err := io.WriteString(w, formatEvent(ev)+"\n")
	return err
}

// writeJSONLine 把消息写成紧凑的一行 JSON（protojson 会故意随机化空白，这里经 json.Compact 规整为确定输出）。
func writeJSONLine(w io.Writer, m *kernelv1.Event) error {
	raw, err := protojson.MarshalOptions{UseProtoNames: true, EmitUnpopulated: true}.Marshal(m)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return err
	}
	buf.WriteByte('\n')
	_, err = w.Write(buf.Bytes())
	return err
}

// formatEvent 输出一行人类可读的事件（不保证稳定）：时间、序号、Topic、内容；服务端文本经 [cell] 转义，保证一事件一行。
func formatEvent(ev *kernelv1.Event) string {
	head := fmt.Sprintf("%s  #%d  %s  ", formatTimeNs(ev.GetTsNs()), ev.GetSeq(), cell(ev.GetTopic()))
	switch p := ev.GetPayload().(type) {
	case *kernelv1.Event_PluginStateChanged:
		m := p.PluginStateChanged
		s := fmt.Sprintf("插件 %s（%s）：%s → %s", cell(m.GetName()), cell(m.GetPluginId()),
			pluginStateName(&kernelv1.PluginInfo{State: m.GetFrom()}), pluginStateName(&kernelv1.PluginInfo{State: m.GetTo()}))
		if m.GetReason() != "" {
			s += "，原因：" + cell(m.GetReason())
		}
		return head + s
	case *kernelv1.Event_TaskRun:
		m := p.TaskRun
		s := fmt.Sprintf("任务 %s 运行 %s：%s（计划 %s）", cell(m.GetTaskId()), cell(m.GetRunId()), cell(m.GetStatus()), formatTimeNs(m.GetScheduledForNs()))
		if m.GetReason() != "" {
			s += "，原因：" + cell(m.GetReason())
		}
		return head + s
	case *kernelv1.Event_HaltChanged:
		h := p.HaltChanged.GetHalt()
		if !h.GetHalted() {
			return head + "急停已解除"
		}
		s := "!!! 已急停 !!!"
		if h.GetReason() != "" {
			s += "，原因：" + cell(h.GetReason())
		}
		if h.GetByClient() != "" {
			s += "，发起方：" + cell(h.GetByClient())
		}
		return head + s
	case *kernelv1.Event_EventsDropped:
		return head + fmt.Sprintf("!!! 本流因消费过慢丢弃了 %d 条事件，之前的显示可能已过期，请用 duohelm status / plugin list / task list 重新查询 !!!", p.EventsDropped.GetDropped())
	}
	return head + "（未知事件）" // writeEvent 已过滤 payload 缺失；其余未知类型在此兜底
}
