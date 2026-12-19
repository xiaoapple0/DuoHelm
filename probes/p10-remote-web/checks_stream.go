package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 本文件是探针 P10 的第 8 项：HTTPS 下 WatchEvents 的持续流式推送与心跳。
//
// 事件流是 Connect 的服务端流：每条消息一帧（1 字节标志 + 4 字节大端长度 + JSON），流内 seq 从 1 起单调递增，
// 服务端每 30 秒发一条 Heartbeat（api.HeartbeatInterval）。探针边读边判定：事件必须在触发后的几秒内到达
// （证明流是被逐帧推送的，而不是缓冲到结束才一次吐出），seq 连续无缺，并且在心跳时限内收到心跳。

const (
	// eventLatency 是一次急停 / 解除后，对应事件必须到达流的时限。回环上正常是毫秒级，留足余量以免 CI 抖动误判。
	eventLatency = 5 * time.Second
	// defaultHeartbeatWait 是流打开后必须收到第一条心跳的时限：服务端间隔 30 秒，留 15 秒余量。
	defaultHeartbeatWait = 45 * time.Second
	// maxStreamTriggers 是等待订阅生效时，最多重复触发急停 / 解除的轮数。
	maxStreamTriggers = 10
)

// streamFrame 是流里读到的一帧（或读流过程中的终止原因）。
type streamFrame struct {
	at        time.Time
	seq       int64
	topic     string
	heartbeat bool
	halted    *bool  // HaltChanged 事件里的急停状态
	endCode   string // 流尾帧（标志位 0x02）里的错误码
	end       bool
	err       error // 读流失败（含上下文取消）
}

// streamMeta 是响应头到达时记录的传输信息。
type streamMeta struct {
	status int
	ct     string
	tls    bool
}

// decodeFrame 解析一帧载荷。数据帧是 {"event":{...}}，流尾帧是 {"error":{...}}。
func decodeFrame(flags byte, payload []byte) (streamFrame, error) {
	fr := streamFrame{at: time.Now()}
	if flags&2 != 0 {
		var end struct {
			Error *struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		if err := json.Unmarshal(payload, &end); err != nil {
			return fr, fmt.Errorf("流尾帧不是合法 JSON：%w", err)
		}
		fr.end = true
		if end.Error != nil {
			fr.endCode = end.Error.Code
		}
		return fr, nil
	}
	var m struct {
		Event struct {
			Seq       string           `json:"seq"`
			Topic     string           `json:"topic"`
			Heartbeat *json.RawMessage `json:"heartbeat"`
			Halt      *struct {
				Halt struct {
					Halted bool `json:"halted"`
				} `json:"halt"`
			} `json:"haltChanged"`
		} `json:"event"`
	}
	if err := json.Unmarshal(payload, &m); err != nil {
		return fr, fmt.Errorf("数据帧不是合法 JSON：%w", err)
	}
	seq, err := strconv.ParseInt(m.Event.Seq, 10, 64)
	if err != nil || seq < 1 {
		return fr, fmt.Errorf("数据帧的 seq = %q，必须是正整数", m.Event.Seq)
	}
	fr.seq, fr.topic, fr.heartbeat = seq, m.Event.Topic, m.Event.Heartbeat != nil
	if m.Event.Halt != nil {
		h := m.Event.Halt.Halt.Halted
		fr.halted = &h
	}
	return fr, nil
}

// readFrames 从 r 逐帧读取并送进 out，直到流结束、出错或 ctx 取消；结束时恰好发送一个 end 或 err 帧。
func readFrames(ctx context.Context, r io.Reader, out chan<- streamFrame) {
	send := func(fr streamFrame) bool {
		select {
		case out <- fr:
			return true
		case <-ctx.Done():
			return false
		}
	}
	var head [5]byte
	for {
		if _, err := io.ReadFull(r, head[:]); err != nil {
			send(streamFrame{at: time.Now(), err: err})
			return
		}
		n := binary.BigEndian.Uint32(head[1:])
		if n > 1<<20 {
			send(streamFrame{at: time.Now(), err: fmt.Errorf("帧长度 %d 超过 1 MiB", n)})
			return
		}
		payload := make([]byte, n)
		if _, err := io.ReadFull(r, payload); err != nil {
			send(streamFrame{at: time.Now(), err: err})
			return
		}
		fr, err := decodeFrame(head[0], payload)
		if err != nil {
			fr = streamFrame{at: time.Now(), err: err}
		}
		if !send(fr) || fr.end || fr.err != nil {
			return
		}
	}
}

// eventStream 是探针持有的一条事件流：frames 里是读到的帧，meta 在响应头到达时填入一次。
type eventStream struct {
	frames chan streamFrame
	meta   chan streamMeta
	opened time.Time
	cancel context.CancelFunc
	done   chan struct{} // 读流协程退出后关闭
}

func openEventStream(c *webClient) *eventStream {
	ctx, cancel := context.WithCancel(context.Background())
	s := &eventStream{frames: make(chan streamFrame, 64), meta: make(chan streamMeta, 1), opened: time.Now(), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		resp, err := c.openStream(ctx, apiPrefix+kernelSvc+"WatchEvents", opts{CT: connectStream, Body: streamBody()})
		if err != nil {
			select {
			case s.frames <- streamFrame{at: time.Now(), err: err}:
			case <-ctx.Done():
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		s.meta <- streamMeta{status: resp.StatusCode, ct: resp.Header.Get("Content-Type"), tls: resp.TLS != nil && resp.TLS.HandshakeComplete}
		readFrames(ctx, resp.Body, s.frames)
	}()
	return s
}

// close 断开流并等读流协程退出，探针结束时不留后台 goroutine 与连接。
func (s *eventStream) close() {
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
	}
}

// seqTracker 校验流内 seq 严格连续（从 1 起每帧加一，EventsDropped 也占一个 seq）。
type seqTracker struct{ last int64 }

func (t *seqTracker) check(fr streamFrame) string {
	if fr.seq != t.last+1 {
		return fmt.Sprintf("seq 从 %d 跳到 %d（期望连续）", t.last, fr.seq)
	}
	t.last = fr.seq
	return ""
}

// checkStream 运行第 8 项。
func checkStream(e *env) {
	const (
		idEvents, titleEvents = "c8.stream-events", "HTTPS 下 WatchEvents 持续流式推送：响应是 TLS 上的 Connect 流，急停 / 解除事件在触发后几秒内逐帧到达，seq 从 1 起连续"
		idBeat, titleBeat     = "c8.heartbeat", "WatchEvents 在心跳时限内推送 Heartbeat，且流在客户端断开后干净结束"
	)
	ro, err := e.pair("readonly", "p10-stream")
	if err != nil {
		e.rep.add(idEvents, titleEvents, fail, "配对失败："+err.Error())
		e.rep.add(idBeat, titleBeat, skip, "没有已配对设备")
		return
	}
	if h, err := e.ctl.Halted(); err != nil || h {
		if err := e.ctl.Resume(); err != nil {
			e.rep.add(idEvents, titleEvents, fail, "起点必须是未急停，本机解除失败："+err.Error())
			e.rep.add(idBeat, titleBeat, skip, "起点不成立")
			return
		}
	}
	s := openEventStream(ro.c)
	defer s.close()

	var f failures
	var trk seqTracker
	var halts []*bool
	var beats []streamFrame
	// next 取下一帧，timeout 内没有返回 ok=false。读流错误、流尾帧都记为不符。
	next := func(timeout time.Duration) (streamFrame, bool) {
		select {
		case fr := <-s.frames:
			switch {
			case fr.err != nil:
				f.addf("读流失败：%v", fr.err)
				return fr, false
			case fr.end:
				f.addf("流在预期之前结束（流尾帧错误码 %q）", fr.endCode)
				return fr, false
			}
			if msg := trk.check(fr); msg != "" {
				f.addf("%s", msg)
			}
			if fr.heartbeat {
				beats = append(beats, fr)
			}
			if fr.halted != nil {
				halts = append(halts, fr.halted)
			}
			return fr, true
		case <-time.After(timeout):
			return streamFrame{}, false
		}
	}
	trigger := func() error { // 一轮 急停（经远程端口）→ 解除（本机）
		rp, err := ro.c.call(kernelSvc+"Halt", `{"reason":"p10 stream"}`, opts{})
		if err != nil || rp.Status != http.StatusOK {
			return fmt.Errorf("触发急停失败：HTTP %d（%v）", rp.Status, err)
		}
		return e.ctl.Resume()
	}

	// 订阅可能在响应头之后才生效：重复触发，直到流里出现第一个事件。
	var first streamFrame
	got := false
	for i := 0; i < maxStreamTriggers && !got; i++ {
		if err := trigger(); err != nil {
			f.addf("%v", err)
			break
		}
		// 等一个事件帧：心跳可能先到，跳过它们；每轮的总等待有上限，只有心跳时不会无限等下去。
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); {
			fr, ok := next(time.Until(deadline))
			if !ok {
				break
			}
			if !fr.heartbeat {
				first, got = fr, true
				break
			}
		}
	}
	if !got {
		f.addf("触发 %d 轮急停 / 解除后流里仍没有事件", maxStreamTriggers)
		e.rep.verdict(idEvents, titleEvents, f.String())
		e.rep.add(idBeat, titleBeat, skip, "流没有事件，无法继续")
		return
	}
	select {
	case m := <-s.meta:
		if m.status != http.StatusOK || !strings.HasPrefix(m.ct, connectStream) || !m.tls {
			f.addf("响应不是 TLS 上的 Connect 流：HTTP %d，Content-Type %q，TLS=%v", m.status, m.ct, m.tls)
		}
	default:
		f.addf("没有记录到响应头")
	}
	if first.seq < 1 {
		f.addf("第一个事件的 seq = %d", first.seq)
	}

	// 逐帧推送：每次触发后的事件必须在 eventLatency 内到达（缓冲到流结束的实现在这里会超时）。
	drain := func() { // 清掉触发前已在途的帧（总时长有上限：流里持续有心跳时不能无限清下去）
		deadline := time.After(200 * time.Millisecond)
		for {
			select {
			case fr := <-s.frames:
				if fr.err == nil && !fr.end {
					if msg := trk.check(fr); msg != "" {
						f.addf("%s", msg)
					}
					if fr.heartbeat {
						beats = append(beats, fr)
					}
				}
			case <-deadline:
				return
			}
		}
	}
	drain()
	halts = nil
	t0 := time.Now()
	if err := trigger(); err != nil {
		f.addf("%v", err)
	}
	for len(halts) < 2 && time.Since(t0) < eventLatency {
		if _, ok := next(eventLatency - time.Since(t0)); !ok {
			break
		}
	}
	switch {
	case len(halts) < 2:
		f.addf("触发后 %s 内只收到 %d 个急停状态事件，期望 2 个（急停、解除）", eventLatency, len(halts))
	case !*halts[0] || *halts[1]:
		f.addf("急停状态事件的顺序不对：%v → %v，期望 true → false", *halts[0], *halts[1])
	}
	e.rep.verdict(idEvents, titleEvents, f.String())

	// 心跳：打开后 heartbeatWait 内必须收到至少一条。
	f = nil
	wait := e.heartbeatWait
	if wait <= 0 {
		wait = defaultHeartbeatWait
	}
	for len(beats) == 0 {
		left := wait - time.Since(s.opened)
		if left <= 0 {
			break
		}
		if _, ok := next(left); !ok {
			break
		}
	}
	if len(beats) == 0 {
		f.addf("流打开后 %s 内没有收到 Heartbeat", wait)
	}
	detail := ""
	if len(beats) > 0 {
		detail = fmt.Sprintf("流打开后 %s 收到第一条 Heartbeat", beats[0].at.Sub(s.opened).Round(100*time.Millisecond))
	}
	// 客户端断开后，读流协程必须结束（服务端那一侧随连接关闭而结束，由内核自己的测试覆盖）。
	s.cancel()
	select {
	case <-s.done:
	case <-time.After(5 * time.Second):
		f.addf("客户端断开后读流协程没有在 5 秒内退出")
	}
	if len(f) == 0 {
		e.rep.add(idBeat, titleBeat, pass, detail)
	} else {
		e.rep.add(idBeat, titleBeat, fail, f.String())
	}
}
