package remote

import (
	"net"
	"net/netip"
	"sync"
	"time"
)

// 限速器默认参数：同一来源 5 分钟内连续失败 5 次锁定 15 分钟；全局桶（所有来源合计）5 分钟内失败 50 次同样锁定 15 分钟。
const (
	DefaultIPThreshold     = 5
	DefaultGlobalThreshold = 50
	DefaultFailWindow      = 5 * time.Minute
	DefaultLockout         = 15 * time.Minute
	DefaultMaxTrackedIPs   = 4096

	// overflowSource 是被追踪来源数达到上限时新来源共用的桶，unknownSource 是无法解析的来源地址共用的桶：两者都是 Fail-Closed 的共享桶。
	overflowSource = "overflow"
	unknownSource  = "unknown"

	// 锁定范围，写进 remote.auth_lockout 审计的 scope。
	ScopeIP     = "ip"
	ScopeGlobal = "global"
)

// LockoutEvent 描述一次触发的临时锁定，交给 [LimiterConfig.OnLockout]（用于写 remote.auth_lockout 审计）。
type LockoutEvent struct {
	Scope    string // [ScopeIP] 或 [ScopeGlobal]
	Source   string // 来源桶（见 [SourceKey]）；全局锁定时为空
	Failures int    // 触发锁定的窗口内失败次数
	Window   time.Duration
	Duration time.Duration
	Until    time.Time
}

// LimiterConfig 配置 [Limiter]；零值字段取默认值。
type LimiterConfig struct {
	IPThreshold     int
	GlobalThreshold int
	Window          time.Duration
	Lockout         time.Duration
	MaxTrackedIPs   int
	// OnLockout 在锁定生效之后、不持有限速器内部锁的情况下被同步调用（可以写数据库）；nil 时不通知。
	OnLockout func(LockoutEvent)
}

// Limiter 是按来源 + 全局桶的防暴力限速器（配对令牌兑换、二次验证等失败路径共用）：同一来源在窗口内失败达到阈值，或所有来源合计
// 失败达到全局阈值，就临时锁定；锁定期间 [Limiter.Check] 返回剩余时长，锁定期间的请求不再累计失败（不会被无限续期）。
// 时间只经注入的 [Clock] 读取。可被多个 goroutine 并发使用。
type Limiter struct {
	clock Clock
	cfg   LimiterConfig

	mu          sync.Mutex
	ips         map[string]*bucket
	global      bucket
	lockedUntil time.Time // 全局锁定截止时刻
}

// bucket 记录窗口内的失败时刻（最多保留阈值个）与来源的锁定截止时刻。
type bucket struct {
	fails       []time.Time
	lockedUntil time.Time
}

// NewLimiter 构造限速器。clock 为 nil 时使用 [SystemClock]。
func NewLimiter(clock Clock, cfg LimiterConfig) *Limiter {
	if clock == nil {
		clock = SystemClock
	}
	if cfg.IPThreshold <= 0 {
		cfg.IPThreshold = DefaultIPThreshold
	}
	if cfg.GlobalThreshold <= 0 {
		cfg.GlobalThreshold = DefaultGlobalThreshold
	}
	if cfg.Window <= 0 {
		cfg.Window = DefaultFailWindow
	}
	if cfg.Lockout <= 0 {
		cfg.Lockout = DefaultLockout
	}
	if cfg.MaxTrackedIPs <= 0 {
		cfg.MaxTrackedIPs = DefaultMaxTrackedIPs
	}
	return &Limiter{clock: clock, cfg: cfg, ips: map[string]*bucket{}}
}

// SourceKey 把请求的 RemoteAddr（host:port 或裸 IP）归一成限速来源桶：IPv4 取地址本身（IPv4-mapped IPv6 先还原），
// IPv6 取所在 /64（攻击者通常持有整段 /64，按完整地址计数等于没有限速），无法解析的地址落入共享的 "unknown" 桶（Fail-Closed）。
func SourceKey(remoteAddr string) string {
	host := remoteAddr
	if h, _, err := net.SplitHostPort(remoteAddr); err == nil {
		host = h
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return unknownSource
	}
	ip = ip.Unmap().WithZone("")
	if ip.Is6() {
		p, err := ip.Prefix(64)
		if err != nil {
			return unknownSource
		}
		return p.String()
	}
	return ip.String()
}

// Check 报告来源 source 当前是否被锁定（来源锁定或全局锁定）；被锁定时返回剩余锁定时长（总是为正）。
func (l *Limiter) Check(source string) (retryAfter time.Duration, locked bool) {
	now := l.clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.checkLocked(l.key(source), now)
}

func (l *Limiter) checkLocked(key string, now time.Time) (time.Duration, bool) {
	var wait time.Duration
	if d := l.lockedUntil.Sub(now); d > 0 {
		wait = d
	}
	if b, ok := l.ips[key]; ok {
		if d := b.lockedUntil.Sub(now); d > wait {
			wait = d
		}
	}
	return wait, wait > 0
}

// Fail 记一次失败。来源或全局已处于锁定时不累计（锁定不被续期）。本次失败触发锁定时，在锁定生效后调用 OnLockout（来源锁定先于全局锁定）。
func (l *Limiter) Fail(source string) {
	now := l.clock.Now()
	var events []LockoutEvent
	l.mu.Lock()
	key := l.key(source)
	if _, locked := l.checkLocked(key, now); !locked {
		b := l.ips[key]
		if b == nil {
			b = &bucket{}
			l.ips[key] = b
		}
		if n, ok := l.record(b, l.cfg.IPThreshold, now); ok {
			b.lockedUntil = now.Add(l.cfg.Lockout)
			b.fails = nil
			events = append(events, LockoutEvent{Scope: ScopeIP, Source: key, Failures: n, Window: l.cfg.Window, Duration: l.cfg.Lockout, Until: b.lockedUntil})
		}
		if n, ok := l.record(&l.global, l.cfg.GlobalThreshold, now); ok {
			l.lockedUntil = now.Add(l.cfg.Lockout)
			l.global.fails = nil
			events = append(events, LockoutEvent{Scope: ScopeGlobal, Failures: n, Window: l.cfg.Window, Duration: l.cfg.Lockout, Until: l.lockedUntil})
		}
	}
	l.mu.Unlock()
	if l.cfg.OnLockout != nil {
		for _, ev := range events {
			l.cfg.OnLockout(ev)
		}
	}
}

// Succeed 在来源成功完成一次验证后清掉它的失败计数，使偶发的手误不会累积成锁定；不清全局桶（全局桶防的是多来源分散猜测）。
func (l *Limiter) Succeed(source string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.ips[l.key(source)]; ok {
		b.fails = nil
	}
}

// record 把 now 记入 b 的失败窗口，返回窗口内失败次数以及是否达到 threshold。
func (l *Limiter) record(b *bucket, threshold int, now time.Time) (int, bool) {
	kept := b.fails[:0]
	for _, t := range b.fails {
		if now.Sub(t) < l.cfg.Window {
			kept = append(kept, t)
		}
	}
	b.fails = append(kept, now)
	return len(b.fails), len(b.fails) >= threshold
}

// key 返回 source 实际使用的桶名：已追踪的来源用自己的桶；追踪数达到上限时先清掉已无失败记录且锁定已过期的来源，仍然满则落入共享的 overflow 桶。
func (l *Limiter) key(source string) string {
	if _, ok := l.ips[source]; ok || len(l.ips) < l.cfg.MaxTrackedIPs {
		return source
	}
	now := l.clock.Now()
	for k, b := range l.ips {
		if !b.lockedUntil.After(now) && !l.hasRecent(b, now) {
			delete(l.ips, k)
		}
	}
	if len(l.ips) < l.cfg.MaxTrackedIPs {
		return source
	}
	return overflowSource
}

func (l *Limiter) hasRecent(b *bucket, now time.Time) bool {
	for _, t := range b.fails {
		if now.Sub(t) < l.cfg.Window {
			return true
		}
	}
	return false
}
