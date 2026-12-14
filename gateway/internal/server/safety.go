package server

import (
	"errors"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/xiaoapple0/duohelm/gateway/internal/guard"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

// DefaultHeartbeatTimeout 是心跳超时的默认值：超过它没有收到心跳，网关即进入失联保护。
const DefaultHeartbeatTimeout = 15 * time.Second

// ErrStreamClosed 表示这条心跳流已经失效：已关闭、已被新流取代、已超时，或被 [Safety.Isolate] 断开。
// 处理器收到它应结束这条流，由内核重建。
var ErrStreamClosed = errors.New("server: 心跳流已失效")

// Config 是 [New] 的参数。
type Config struct {
	// Guard 是转发前的兜底裁决，必填。
	Guard *guard.Guard
	// Clock 是心跳超时判定用的时钟，nil 为系统时间。
	Clock gwcrypto.Clock
	// HeartbeatTimeout 是心跳超时，0 为 [DefaultHeartbeatTimeout]，负数非法。
	HeartbeatTimeout time.Duration
}

// Stream 标识一次 [Safety.OpenHeartbeat] 建立的心跳流，零值永远无效。
type Stream struct{ gen uint64 }

// Snapshot 是安全状态的快照，字段与 gateway.proto 的 SafetyState 一一对应。
type Snapshot struct {
	Isolated          bool
	ExecutionDisabled bool
	Halted            bool
}

// Rejections 是网关自启动以来按原因分类的拒绝次数，与 gateway.proto 的 RejectionCounters 一一对应。
type Rejections struct {
	Isolated          uint64
	Halted            uint64
	ExecutionDisabled uint64
	NotAllowed        uint64
	RateLimited       uint64
}

// Safety 是失联保护 / 急停安全状态机。方法并发安全。
type Safety struct {
	guard   *guard.Guard
	clock   gwcrypto.Clock
	timeout time.Duration

	mu        sync.Mutex
	gen       uint64    // 已分配的最大流代号
	live      bool      // 当前流（代号 gen）是否存活
	synced    bool      // 当前流是否已完成 Sync
	lastBeat  time.Time // 当前流最近一次心跳（或建流）的时刻
	halted    bool      // 最近一次同步过来的内核急停状态
	isolatedN uint64
	haltedN   uint64
}

// New 创建状态机，初始为失联保护态（Isolated = true）。
func New(cfg Config) (*Safety, error) {
	if cfg.Guard == nil {
		return nil, errors.New("server: Guard 不能为空")
	}
	if cfg.HeartbeatTimeout < 0 {
		return nil, errors.New("server: HeartbeatTimeout 不能为负")
	}
	if cfg.HeartbeatTimeout == 0 {
		cfg.HeartbeatTimeout = DefaultHeartbeatTimeout
	}
	if cfg.Clock == nil {
		cfg.Clock = gwcrypto.SystemClock
	}
	return &Safety{guard: cfg.Guard, clock: cfg.Clock, timeout: cfg.HeartbeatTimeout}, nil
}

// expired 判断当前流在 now 时刻是否已超时。负间隔（时钟回拨）按超时处理。
func (s *Safety) expired(now time.Time) bool {
	d := now.Sub(s.lastBeat)
	return d < 0 || d >= s.timeout
}

// refresh 在持锁状态下按 now 锁存超时：存活但已超时的流立即失效并要求重新同步。
func (s *Safety) refresh(now time.Time) {
	if s.live && s.expired(now) {
		s.live, s.synced = false, false
	}
}

func (s *Safety) isolated() bool { return !s.live || !s.synced }

// OpenHeartbeat 在已配对内核建立 Heartbeat 流时调用，返回这条流的标识。
// 新流取代旧流（旧流之后的 [Safety.Beat] 返回 [ErrStreamClosed]），并清除同步状态：
// 在这条新流上完成 [Safety.Sync] 之前网关保持失联保护。
func (s *Safety) OpenHeartbeat() Stream {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	s.live, s.synced = true, false
	s.lastBeat = s.clock.Now()
	return Stream{gen: s.gen}
}

// Beat 记录 st 上收到的一次心跳。流已关闭、被取代或已超时（含本次心跳到达前就已超时）返回 [ErrStreamClosed]，
// 迟到的心跳不能复活已超时的流。
func (s *Safety) Beat(st Stream) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.clock.Now()
	s.refresh(now)
	if !s.live || st.gen != s.gen {
		return ErrStreamClosed
	}
	s.lastBeat = now
	return nil
}

// Close 在 st 结束（断开、出错或正常退出）时调用：若它仍是当前流，立即进入失联保护；
// 已被取代的旧流或重复调用不产生任何影响。
func (s *Safety) Close(st Stream) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.gen == s.gen {
		s.live, s.synced = false, false
	}
}

// Isolate 断开当前心跳流并立即进入失联保护（例如 unpair 之后）；之后需重建心跳流并重新同步。
func (s *Safety) Isolate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.live, s.synced = false, false
}

// Sync 处理内核的 SyncSafetyState，总是成功：先按时钟锁存超时，再无条件记录内核下发的急停状态，
// 仅当存在一条存活（未超时）的心跳流时才解除失联保护；没有存活流时调用同样成功，只是返回的快照里
// Isolated 仍为 true，且不留下“已同步”（之后只建流仍是保护态），与 gateway.proto 对 SyncSafetyState 的约定一致。
// 解除失联保护不等于放行：halted 为 true 时调用仍被拒绝。返回处理后的安全快照。
func (s *Safety) Sync(halted bool) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh(s.clock.Now())
	s.halted = halted
	if s.live {
		s.synced = true
	}
	return s.snapshotLocked()
}

// Snapshot 返回当前安全状态（先按时钟锁存超时）。
func (s *Safety) Snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh(s.clock.Now())
	return s.snapshotLocked()
}

func (s *Safety) snapshotLocked() Snapshot {
	return Snapshot{Isolated: s.isolated(), ExecutionDisabled: s.guard.ExecutionDisabled(), Halted: s.halted}
}

// LastHeartbeat 返回最近一次收到内核心跳（或内核建立心跳流）的时刻；从未有过心跳流时 ok 为 false。
// 它只是诊断信息：流已超时或已关闭后仍返回最近一次的时刻，是否处于失联保护以 [Safety.Snapshot] 为准。
func (s *Safety) LastHeartbeat() (at time.Time, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastBeat, s.gen > 0
}

// Guard 返回状态机裁决所用的 guard（供服务端读取生效的兜底限额配置）。
func (s *Safety) Guard() *guard.Guard { return s.guard }

// Rejections 返回按原因分类的拒绝次数快照（失联保护与急停由本状态机计数，其余来自 guard）。
func (s *Safety) Rejections() Rejections {
	s.mu.Lock()
	r := Rejections{Isolated: s.isolatedN, Halted: s.haltedN}
	s.mu.Unlock()
	g := s.guard.Rejections()
	r.ExecutionDisabled, r.NotAllowed, r.RateLimited = g.ExecutionDisabled, g.NotAllowed, g.RateLimited
	return r
}

// Admit 在转发前裁决一次调用，fullMethod 是 gRPC 的 FullMethod。放行返回 nil（并占用一次频次额度），
// 拒绝返回带 gRPC 状态码的错误：失联保护 Unavailable、急停 / 本地禁止执行 FailedPrecondition、
// 不在白名单或超频 PermissionDenied。裁决与状态变化互斥：状态变化返回之后到达的调用一定按新状态裁决。
func (s *Safety) Admit(fullMethod string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refresh(s.clock.Now())
	if s.isolated() {
		s.isolatedN++
		return status.Error(codes.Unavailable, "gateway: 处于失联保护，拒绝新调用")
	}
	if s.halted {
		s.haltedN++
		return status.Error(codes.FailedPrecondition, "gateway: 内核处于急停状态")
	}
	return s.guard.Check(fullMethod)
}
