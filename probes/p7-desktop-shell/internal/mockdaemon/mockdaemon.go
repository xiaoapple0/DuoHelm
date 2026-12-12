// Package mockdaemon 是探针用的“模拟内核”：只实现 Connect 协议的最小子集（标准库 net/http），
// 回环随机端口监听、会话 Token、实例号 epoch、api.json 状态文件和一元接口 GetStatus。
// 另提供服务端流 WatchEvents（Connect 分帧、环形缓冲、afterSeq 续推）与调试用的断流接口。
// 请求校验口径与正式内核约定一致：Host 必须等于实际绑定地址、不得带 Origin、必须带正确的 Bearer Token。
package mockdaemon

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

// GetStatusPath 是一元接口 GetStatus 的路径。
const GetStatusPath = "/duohelm.kernel.v1.KernelService/GetStatus"

// Server 是一个监听中的模拟内核实例。
type Server struct {
	State apistate.State
	opts  Options
	start time.Time
	ln    net.Listener
	srv   *http.Server

	ring  *ring
	stop  chan struct{} // 关闭服务时关闭：通知所有流发结束帧并退出
	subMu sync.Mutex
	subs  map[chan struct{}]struct{} // 正在进行的流；关闭其中的通道 = 要求该流断开
}

// Options 是模拟内核的可调参数；零值取默认。
type Options struct {
	Interval time.Duration    // 推送间隔，默认 1 秒
	RingSize int              // 环形缓冲保留的事件条数，默认 65536
	Tick     <-chan time.Time // 注入的节拍来源（测试用，免去真实等待）；nil 时用 Interval 的真实定时器
}

// New 在 127.0.0.1:0 上监听，生成 32 字节随机 Token 与随机 epoch，但还不写状态文件、不开始服务。
func New() (*Server, error) { return NewWithOptions(Options{}) }

// NewWithOptions 同 New，可调整推送间隔与缓冲大小。
func NewWithOptions(opts Options) (*Server, error) {
	if opts.Interval == 0 {
		opts.Interval = DefaultInterval
	}
	if opts.RingSize == 0 {
		opts.RingSize = DefaultRingSize
	}
	if opts.Interval < 0 || opts.RingSize < 0 {
		return nil, errors.New("推送间隔与缓冲大小不得为负")
	}
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	tok := make([]byte, 32)
	if _, err := rand.Read(tok); err != nil {
		_ = ln.Close()
		return nil, err
	}
	epoch, err := randomEpoch()
	if err != nil {
		_ = ln.Close()
		return nil, err
	}
	s := &Server{
		State: apistate.State{Addr: ln.Addr().String(), Token: hex.EncodeToString(tok), PID: os.Getpid(), Epoch: epoch},
		opts:  opts,
		start: time.Now(),
		ln:    ln,
		ring:  newRing(opts.RingSize),
		stop:  make(chan struct{}),
		subs:  map[chan struct{}]struct{}{},
	}
	s.srv = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 5 * time.Second}
	s.srv.RegisterOnShutdown(func() { close(s.stop) })
	return s, nil
}

// randomEpoch 返回 1..MaxSafeEpoch 的随机数（JSON 数字在 JS 里能精确表示）。
func randomEpoch() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(b[:])%apistate.MaxSafeEpoch + 1, nil
}

// Handler 返回带校验的 HTTP 处理器。校验顺序固定：Host → Origin → Authorization → 方法 / 类型 / 路径。
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != s.State.Addr {
			writeError(w, http.StatusForbidden, "permission_denied", "Host 不是内核绑定的回环地址")
			return
		}
		if _, ok := r.Header["Origin"]; ok {
			writeError(w, http.StatusForbidden, "permission_denied", "不接受带 Origin 的请求")
			return
		}
		if !s.authorized(r.Header.Values("Authorization")) {
			writeError(w, http.StatusUnauthorized, "unauthenticated", "缺失或错误的 Authorization")
			return
		}
		switch r.URL.Path {
		case GetStatusPath:
			s.getStatus(w, r)
		case WatchEventsPath:
			s.watch(w, r)
		case DropStreamsPath:
			s.dropStreams(w, r)
		default:
			writeError(w, http.StatusNotFound, "unimplemented", "未知的方法")
		}
	})
}

func (s *Server) getStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeError(w, http.StatusMethodNotAllowed, "unimplemented", "只接受 POST")
		return
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "invalid_argument", "Content-Type 必须是 application/json")
		return
	}
	var req map[string]json.RawMessage // 请求消息必须是 JSON 对象；GetStatus 没有字段，内容忽略
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || json.Unmarshal(body, &req) != nil || req == nil {
		writeError(w, http.StatusBadRequest, "invalid_argument", "请求体必须是 JSON 对象")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"version":  "probe",
		"epoch":    s.State.Epoch,
		"uptimeMs": time.Since(s.start).Milliseconds(),
	})
}

// authorized 要求恰好一个 Authorization 头且等于 "Bearer <token>"（常量时间比较）。
func (s *Server) authorized(vals []string) bool {
	if len(vals) != 1 {
		return false
	}
	want := "Bearer " + s.State.Token
	return subtle.ConstantTimeCompare([]byte(vals[0]), []byte(want)) == 1
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "message": msg})
}

// Serve 写入状态文件后开始服务，直到 ctx 结束；退出时关闭服务并（仅当文件仍属于自己时）删除状态文件。
// 被 SIGKILL / TerminateProcess 强杀时来不及清理，残留的状态文件由外壳按“连接被拒”识别。
func (s *Server) Serve(ctx context.Context, stateDir string) error {
	if err := apistate.Write(stateDir, s.State); err != nil {
		_ = s.ln.Close()
		return fmt.Errorf("写状态文件: %w", err)
	}
	tick := s.opts.Tick
	if tick == nil {
		t := time.NewTicker(s.opts.Interval)
		defer t.Stop()
		tick = t.C
	}
	prodDone := make(chan struct{})
	defer close(prodDone)
	go s.produce(tick, prodDone)
	errc := make(chan error, 1)
	go func() { errc <- s.srv.Serve(s.ln) }()
	select {
	case err := <-errc:
		_ = apistate.RemoveIfOwned(stateDir, s.State.Epoch)
		return err
	case <-ctx.Done():
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	err := s.srv.Shutdown(shutCtx)
	if rerr := apistate.RemoveIfOwned(stateDir, s.State.Epoch); err == nil {
		err = rerr
	}
	return err
}

// crashExit 是 --crash-after 到期时的退出动作；测试里替换成记录调用，避免真的结束测试进程。
var crashExit = os.Exit

// Run 是 mock-daemon 的入口：解析参数、起服务、处理退出信号。
func Run(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("mock-daemon", flag.ContinueOnError)
	fs.SetOutput(stderr)
	stateDir := fs.String("state-dir", "", "状态文件 api.json 所在目录（必填，探针不使用默认路径）")
	maxLife := fs.Duration("max-lifetime", 0, "最长存活时间，到期自行退出（0 表示不限制；自动化检查用它兜底，避免残留进程）")
	interval := fs.Duration("interval", DefaultInterval, "WatchEvents 每隔多久推一条事件")
	ringSize := fs.Int("ring-size", DefaultRingSize, "环形缓冲保留的事件条数（afterSeq 续推只能回溯到这里）")
	crashAfter := fs.Duration("crash-after", 0, "到时自行 os.Exit(1)（不清理状态文件，模拟内核崩溃；0 表示不崩溃）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *stateDir == "" {
		return errors.New("必须指定 --state-dir")
	}
	if *interval < 10*time.Millisecond || *ringSize < 1 || *crashAfter < 0 {
		return errors.New("--interval 不得小于 10ms，--ring-size 必须为正，--crash-after 不得为负")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *maxLife > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *maxLife)
		defer cancel()
	}
	s, err := NewWithOptions(Options{Interval: *interval, RingSize: *ringSize})
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stderr, "mock-daemon: pid=%d epoch=%d addr=%s\n", s.State.PID, s.State.Epoch, s.State.Addr)
	if *crashAfter > 0 {
		// 模拟内核崩溃：不走 Serve 的清理（状态文件原样留下，进程直接以非零码退出），外壳要靠请求失败发现并重新拉起。
		t := time.AfterFunc(*crashAfter, func() {
			_, _ = fmt.Fprintf(stderr, "mock-daemon: --crash-after=%s 到期，模拟崩溃退出\n", *crashAfter)
			crashExit(1)
		})
		defer t.Stop()
	}
	return s.Serve(ctx, *stateDir)
}
