package mockdaemon

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/connectwire"
)

// 服务端流与调试接口的路径。
const (
	WatchEventsPath = "/duohelm.kernel.v1.KernelService/WatchEvents"
	// DropStreamsPath 是探针专用的调试接口：立刻中断所有正在进行的流（不发结束帧、直接断连接），用于制造“同一实例内的中断”。
	DropStreamsPath = "/debug/drop-streams"
)

// 默认值。
const (
	DefaultInterval = time.Second
	DefaultRingSize = 1 << 16
	writeTimeout    = 10 * time.Second
)

// event 是环形缓冲里的一条事件。
type event struct {
	seq  uint64
	tsNs int64
}

// ring 是内存环形缓冲：保留最近 size 条事件，seq 从 1 开始连续递增。生产者追加，订阅者按序号取。
type ring struct {
	mu     sync.Mutex
	size   int
	buf    []event       // buf[i].seq == first+uint64(i)
	next   uint64        // 下一条事件的序号
	notify chan struct{} // 每次追加后关闭并换新，订阅者等它
}

func newRing(size int) *ring { return &ring{size: size, next: 1, notify: make(chan struct{})} }

func (r *ring) append(ts int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, event{seq: r.next, tsNs: ts})
	r.next++
	if len(r.buf) >= 2*r.size { // 摊销：攒到两倍再一次性丢掉旧的一半
		r.buf = append([]event(nil), r.buf[len(r.buf)-r.size:]...)
	}
	close(r.notify)
	r.notify = make(chan struct{})
}

// bounds 返回当前保留的最老序号与最新序号；缓冲为空时 latest 为 0、oldest 为 1。
func (r *ring) bounds() (oldest, latest uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.boundsLocked()
}

func (r *ring) boundsLocked() (oldest, latest uint64) {
	if len(r.buf) > r.size {
		return r.buf[len(r.buf)-r.size].seq, r.next - 1
	}
	if len(r.buf) == 0 {
		return 1, 0
	}
	return r.buf[0].seq, r.next - 1
}

var errTrimmed = errors.New("请求的序号已被环形缓冲淘汰")

// from 返回序号 >= start 的全部保留事件与下一次追加的通知通道；start 已被淘汰返回 errTrimmed。
func (r *ring) from(start uint64) ([]event, <-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if start == 0 {
		start = 1 // 序号从 1 开始；0 落到下面的切片下标计算会得到负数（空缓冲时 panic）
	}
	oldest, latest := r.boundsLocked()
	if start < oldest && latest >= oldest {
		return nil, nil, errTrimmed
	}
	if start > latest {
		return nil, r.notify, nil
	}
	i := len(r.buf) - int(latest-start+1)
	return append([]event(nil), r.buf[i:]...), r.notify, nil
}

// watchRequest 是 WatchEvents 的请求消息。afterSeq 缺省 = 只推订阅之后新产生的事件；
// 有值 = 从该序号之后续推。afterSeq 只是探针为机械检测丢帧所做的简化，不代表正式控制 API 的流契约。
type watchRequest struct { // 键名严格区分大小写，见 parseWatchRequest
	AfterSeq *uint64 `json:"afterSeq"`
	Epoch    *uint64 `json:"epoch"`
}

// parseWatchRequest 严格解析请求消息：必须是 JSON 对象；键名区分大小写（encoding/json 的结构体解码不区分，
// "afterseq" 会被当成 afterSeq）；未知键、重复键、非无符号十进制整数（负数、小数、指数、字符串）一律拒绝。
func parseWatchRequest(payload []byte) (watchRequest, error) {
	var req watchRequest
	dec := json.NewDecoder(bytes.NewReader(payload))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return req, errors.New("请求消息必须是 JSON 对象")
	}
	seen := map[string]bool{}
	for dec.More() {
		keyTok, err := dec.Token()
		key, isStr := keyTok.(string)
		if err != nil || !isStr {
			return req, errors.New("请求消息不合规")
		}
		var dst **uint64
		switch key {
		case "afterSeq":
			dst = &req.AfterSeq
		case "epoch":
			dst = &req.Epoch
		default:
			return req, fmt.Errorf("未知字段 %q", key)
		}
		if seen[key] {
			return req, fmt.Errorf("字段 %q 重复", key)
		}
		seen[key] = true
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return req, fmt.Errorf("字段 %q 不合规: %w", key, err)
		}
		n, err := strconv.ParseUint(string(raw), 10, 64)
		if err != nil || n > apistate.MaxSafeEpoch {
			return req, fmt.Errorf("字段 %q 必须是 0..2^53-1 的十进制整数", key)
		}
		*dst = &n
	}
	if tok, err := dec.Token(); err != nil || tok != json.Delim('}') {
		return req, errors.New("请求消息不合规")
	}
	if err := dec.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return req, errors.New("请求消息在 JSON 之后还有多余内容")
	}
	return req, nil
}

// produce 按 tick 向环形缓冲追加事件，直到 stop 关闭。
func (s *Server) produce(tick <-chan time.Time, stop <-chan struct{}) {
	for {
		select {
		case <-stop:
			return
		case <-tick:
			s.ring.append(time.Now().UnixNano())
		}
	}
}

// watch 处理服务端流 WatchEvents（调用前已通过 Host / Origin / Authorization 校验）。
func (s *Server) watch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "unimplemented", "只接受 POST")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/connect+json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_argument", "Content-Type 必须是 application/connect+json")
		return
	}
	payload, err := connectwire.ReadSingleMessage(http.MaxBytesReader(w, r.Body, connectwire.MaxFrame+5))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}
	req, err := parseWatchRequest(payload)
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", err.Error())
		return
	}

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "application/connect+json")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	send := func(flag byte, p []byte) error {
		_ = rc.SetWriteDeadline(time.Now().Add(writeTimeout))
		if _, err := w.Write(connectwire.Encode(flag, p)); err != nil {
			return err
		}
		return rc.Flush()
	}
	end := func(code, msg string) { _ = send(connectwire.FlagEndStream, connectwire.EndPayload(code, msg)) }
	if err := rc.Flush(); err != nil { // 响应头立刻发出，客户端据此知道流已建立
		return
	}

	oldest, latest := s.ring.bounds()
	var cursor uint64
	switch {
	case req.AfterSeq == nil:
		cursor = latest + 1 // 只要订阅之后的新事件
	case req.Epoch != nil && *req.Epoch != s.State.Epoch:
		// 客户端指的是旧实例：忽略它的 afterSeq，从本实例保留的最早事件开始（客户端按 epoch 变化计为新实例）。
		cursor = oldest
	case *req.AfterSeq > latest:
		end("out_of_range", fmt.Sprintf("afterSeq=%d 超过当前最新序号 %d", *req.AfterSeq, latest))
		return
	case *req.AfterSeq+1 < oldest && latest >= oldest:
		end("out_of_range", fmt.Sprintf("序号 %d 已被环形缓冲淘汰（最老 %d）", *req.AfterSeq+1, oldest))
		return
	default:
		cursor = *req.AfterSeq + 1
	}

	drop := s.addSub()
	defer s.removeSub(drop)
	for {
		evs, notify, err := s.ring.from(cursor)
		if err != nil {
			end("out_of_range", "订阅者落后于环形缓冲，序号已被淘汰")
			return
		}
		for _, e := range evs {
			msg := fmt.Sprintf(`{"seq":%d,"epoch":%d,"tsNs":%q,"replay":%t}`, e.seq, s.State.Epoch, strconv.FormatInt(e.tsNs, 10), e.seq <= latest)
			if send(connectwire.FlagData, []byte(msg)) != nil {
				return
			}
			cursor = e.seq + 1
		}
		select {
		case <-notify:
		case <-r.Context().Done():
			return
		case <-drop:
			panic(http.ErrAbortHandler) // 不发结束帧、直接断开连接：客户端看到的是网络层的中断
		case <-s.stop:
			end("unavailable", "内核正在关闭")
			return
		}
	}
}

func (s *Server) addSub() chan struct{} {
	ch := make(chan struct{})
	s.subMu.Lock()
	s.subs[ch] = struct{}{}
	s.subMu.Unlock()
	return ch
}

func (s *Server) removeSub(ch chan struct{}) {
	s.subMu.Lock()
	delete(s.subs, ch)
	s.subMu.Unlock()
}

// DropStreams 中断当前所有流，返回被中断的条数。
func (s *Server) DropStreams() int {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	n := len(s.subs)
	for ch := range s.subs {
		close(ch)
		delete(s.subs, ch)
	}
	return n
}

func (s *Server) dropStreams(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "unimplemented", "只接受 POST")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"dropped": s.DropStreams()})
}
