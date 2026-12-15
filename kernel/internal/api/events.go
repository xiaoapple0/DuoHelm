package api

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const (
	// EventBufferSize 是每条 WatchEvents 流订阅缓冲区的建议容量；适配器调用事件总线的 Subscribe("", EventBufferSize)。
	EventBufferSize = 256
	// HeartbeatInterval 是服务端在事件流里发送 Heartbeat 的间隔（经注入时钟）。客户端 90 秒内没有收到任何消息即视为断开。
	HeartbeatInterval = 30 * time.Second
)

// 服务端认识的事件总线 Topic。其余 Topic 的事件不转发。
const (
	// TopicPluginState 的 Payload 必须是 [PluginStateEvent]。
	TopicPluginState = "plugin.state"
	// TopicHalt 的 Payload 必须是 [HaltState]。
	TopicHalt = "kernel.halt"
	// TopicRunPrefix 是调度器运行事件的 Topic 前缀（scheduler.run.started / finished / skipped / missed 等），Payload 必须是 [TaskRunEvent]。
	TopicRunPrefix = "scheduler.run"
	// TopicGatewayState 的 Payload 必须是 [GatewayStateEvent]（Issue #85 G3b-1）。
	TopicGatewayState = "gateway.state"
)

// EventSource 为每条 WatchEvents 流提供一个事件订阅。daemon（M3.3，`kernel/cmd/duohelm/controlapi.go` 的 `eventAdapter`）的适配器在这里调用事件总线的 Subscribe("", [EventBufferSize])：
// 只订阅空前缀，按客户端请求的前缀过滤在流内完成，这样客户端传来的字符串永远不会到达会对非法前缀 panic 的总线。
type EventSource interface {
	// SubscribeEvents 创建一个新订阅；调用方负责 Close。
	SubscribeEvents() EventSubscription
}

// EventSubscription 是一条流的事件订阅，语义与事件总线的订阅一致。
type EventSubscription interface {
	// C 返回事件通道；订阅或总线关闭后，缓冲事件读完后通道关闭。
	C() <-chan SourceEvent
	// Dropped 返回因缓冲区满而被丢弃的事件累计数，单调不减，关闭之后仍可读取。
	Dropped() uint64
	// Close 取消订阅并关闭通道，可重复调用。
	Close()
}

// SourceEvent 是订阅收到的一条事件。适配器把总线事件的 Payload 转成本包定义的值类型（按值）；
// 无法转换的 Payload 原样放进来，由服务端丢弃并记日志，不中断流。
type SourceEvent struct {
	Topic   string
	TsNs    int64
	Payload any
}

// PluginStateEvent 是 [TopicPluginState] 事件的 Payload，字段与契约中的 PluginStateChanged 对应。
type PluginStateEvent struct {
	Name     string
	PluginID string
	From, To PluginState
	Reason   string
}

// GatewayStateEvent 是 [TopicGatewayState] 事件的 Payload，字段与契约中的 GatewayStateChanged 对应。
type GatewayStateEvent struct {
	GatewayID string
	From, To  GatewayState
	Reason    string
}

// TaskRunEvent 是 [TopicRunPrefix] 下事件的 Payload，字段与契约中的 TaskRunEvent 对应。
type TaskRunEvent struct {
	TaskID         string
	RunID          string
	Status         string
	Reason         string
	ScheduledForNs int64
}

// validTopicPrefix 报告 s 是否是合法的订阅前缀：空串（表示全部），或用 '.' 分隔的非空段，每段以小写 ASCII 字母开头，
// 其后只含小写字母、数字与下划线。规则与事件总线的 Topic 命名一致（总线对非法前缀 panic，所以必须在这里先拦住）。
func validTopicPrefix(s string) bool {
	if s == "" {
		return true
	}
	segStart := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '.':
			if segStart {
				return false
			}
			segStart = true
		case c >= 'a' && c <= 'z':
			segStart = false
		case (c >= '0' && c <= '9') || c == '_':
			if segStart {
				return false
			}
		default:
			return false
		}
	}
	return !segStart
}

// topicMatches 报告 topic 是否匹配前缀 prefix：prefix 为空匹配全部；否则 topic 必须等于 prefix，或以 prefix + "." 开头
// （只在 '.' 边界上匹配，"plugin" 匹配 "plugin.state"，不匹配 "plugins.x"）。两个参数都须已通过校验。
func topicMatches(prefix, topic string) bool {
	if prefix == "" {
		return true
	}
	if len(topic) < len(prefix) || topic[:len(prefix)] != prefix {
		return false
	}
	return len(topic) == len(prefix) || topic[len(prefix)] == '.'
}

// matchesAny 报告 topic 是否匹配 prefixes 中的任意一个；prefixes 为空表示全部。
func matchesAny(prefixes []string, topic string) bool {
	if len(prefixes) == 0 {
		return true
	}
	for _, p := range prefixes {
		if topicMatches(p, topic) {
			return true
		}
	}
	return false
}

// mapResult 是 [mapSourceEvent] 的结果类别。
type mapResult int

const (
	mapOK       mapResult = iota // 已映射
	mapUnknown                   // Topic 不认识，静默忽略
	mapMismatch                  // Topic 认识但 Payload 类型不符，丢弃并记日志
)

// mapSourceEvent 把总线事件映射为契约事件（不含 seq）。unknownState 为 true 表示插件或网关状态里有服务端不认识的取值（已映射为 UNSPECIFIED）。
func mapSourceEvent(se SourceEvent) (ev *kernelv1.Event, res mapResult, unknownState bool) {
	ev = &kernelv1.Event{TsNs: se.TsNs, Topic: se.Topic}
	switch {
	case se.Topic == TopicPluginState:
		p, ok := se.Payload.(PluginStateEvent)
		if !ok {
			return nil, mapMismatch, false
		}
		from, okFrom := pluginStateToProto(p.From)
		to, okTo := pluginStateToProto(p.To)
		ev.Payload = &kernelv1.Event_PluginStateChanged{PluginStateChanged: &kernelv1.PluginStateChanged{
			Name: p.Name, PluginId: p.PluginID, From: from, To: to, Reason: p.Reason,
		}}
		return ev, mapOK, !okFrom || !okTo
	case se.Topic == TopicGatewayState:
		p, ok := se.Payload.(GatewayStateEvent)
		if !ok {
			return nil, mapMismatch, false
		}
		from, okFrom := gatewayStateToProto(p.From)
		to, okTo := gatewayStateToProto(p.To)
		ev.Payload = &kernelv1.Event_GatewayStateChanged{GatewayStateChanged: &kernelv1.GatewayStateChanged{
			GatewayId: p.GatewayID, From: from, To: to, Reason: p.Reason,
		}}
		return ev, mapOK, !okFrom || !okTo
	case se.Topic == TopicHalt:
		p, ok := se.Payload.(HaltState)
		if !ok {
			return nil, mapMismatch, false
		}
		ev.Payload = &kernelv1.Event_HaltChanged{HaltChanged: &kernelv1.HaltChanged{Halt: haltToProto(p)}}
		return ev, mapOK, false
	case topicMatches(TopicRunPrefix, se.Topic) && se.Topic != TopicRunPrefix:
		p, ok := se.Payload.(TaskRunEvent)
		if !ok {
			return nil, mapMismatch, false
		}
		ev.Payload = &kernelv1.Event_TaskRun{TaskRun: &kernelv1.TaskRunEvent{
			TaskId: p.TaskID, RunId: p.RunID, Status: p.Status, Reason: p.Reason, ScheduledForNs: p.ScheduledForNs,
		}}
		return ev, mapOK, false
	}
	return nil, mapUnknown, false
}

// WatchEvents 订阅内核事件（服务端流）：校验前缀 → 订阅 → 循环转发。每条流各自维护从 1 起的 seq；
// 订阅的 Dropped 增长时先发 EventsDropped；每 [HeartbeatInterval] 发一条 Heartbeat。
// 流在客户端断开、服务端 Shutdown（流级 context）、订阅通道被关闭时结束，结束前一定 Close 订阅并停止定时器。
func (h *kernelHandler) WatchEvents(ctx context.Context, req *connect.Request[kernelv1.WatchEventsRequest], stream *connect.ServerStream[kernelv1.WatchEventsResponse]) error {
	prefixes := req.Msg.GetTopicPrefixes()
	for i, p := range prefixes {
		if !validTopicPrefix(p) {
			// 不回显客户端传来的字符串（可能很长或含控制字符）。
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("topic_prefixes[%d] 不合法：须为空串，或用 '.' 分隔的小写标识（每段以字母开头，只含小写字母、数字与下划线）", i))
		}
	}

	sctx, cancel := h.s.StreamContext(ctx)
	defer cancel()
	sub := h.s.opts.Events.SubscribeEvents()
	defer sub.Close()
	clock := h.s.opts.Clock
	timer := clock.NewTimer(clock.Now().Add(HeartbeatInterval))
	defer func() { timer.Stop() }() // 闭包：循环里会替换 timer

	var (
		seq         int64
		lastDropped uint64
		mismatched  int64
	)
	defer func() {
		if mismatched > 0 {
			h.s.log.Warn("事件流丢弃了 Payload 类型不符的事件", "count", mismatched)
		}
	}()
	send := func(ev *kernelv1.Event) error {
		seq++
		ev.Seq = seq
		return stream.Send(&kernelv1.WatchEventsResponse{Event: ev})
	}
	// reportDropped 在订阅的丢弃计数增长时发送 EventsDropped。丢弃的事件不一定匹配本流的前缀（过滤在订阅之后），
	// 所以它是保守的“可能丢了事件”信号，客户端据此重新取快照。
	reportDropped := func() error {
		d := sub.Dropped()
		if d <= lastDropped {
			return nil
		}
		n := d - lastDropped
		lastDropped = d
		return send(&kernelv1.Event{
			TsNs:    clock.Now().UnixNano(),
			Payload: &kernelv1.Event_EventsDropped{EventsDropped: &kernelv1.EventsDropped{Dropped: int64(min(n, 1<<63-1))}},
		})
	}

	for {
		select {
		case <-sctx.Done():
			return nil
		case se, ok := <-sub.C():
			if !ok {
				return nil // 订阅或总线已关闭（内核停机中）：正常结束，客户端按“断线”处理
			}
			if err := reportDropped(); err != nil {
				return streamSendError(sctx, err)
			}
			if !matchesAny(prefixes, se.Topic) {
				continue
			}
			ev, res, unknownState := mapSourceEvent(se)
			switch res {
			case mapUnknown:
				continue
			case mapMismatch:
				if mismatched == 0 {
					h.s.log.Warn("事件流收到 Payload 类型不符的事件，已丢弃", "topic", se.Topic, "payload_type", fmt.Sprintf("%T", se.Payload))
				}
				mismatched++
				continue
			}
			if unknownState {
				h.s.log.Error("事件里的插件或网关状态不认识，已映射为 UNSPECIFIED", "topic", se.Topic)
			}
			if err := send(ev); err != nil {
				return streamSendError(sctx, err)
			}
		case <-timer.C():
			if err := reportDropped(); err != nil {
				return streamSendError(sctx, err)
			}
			now := clock.Now()
			if err := send(&kernelv1.Event{TsNs: now.UnixNano(), Payload: &kernelv1.Event_Heartbeat{Heartbeat: &kernelv1.Heartbeat{}}}); err != nil {
				return streamSendError(sctx, err)
			}
			timer = clock.NewTimer(now.Add(HeartbeatInterval))
		}
	}
}

// streamSendError 处理 Send 失败：流 context 已结束（客户端断开或 Shutdown）时视为正常结束，否则返回原错误。
func streamSendError(sctx context.Context, err error) error {
	if sctx.Err() != nil || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}
