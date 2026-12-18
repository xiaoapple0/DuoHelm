package remote

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const (
	// PairTokenBytes 是一次性配对令牌的随机熵字节数；PairTokenLen 是它 base64url（无填充）编码后的字符数。
	PairTokenBytes = 32
	PairTokenLen   = 43
	// DefaultPairTTL 是配对令牌默认有效期；MaxPairTTL 是调用方可以要求的上限。
	DefaultPairTTL = 5 * time.Minute
	MaxPairTTL     = time.Hour
	// MaxPendingPairings 是同时未兑换的配对令牌数上限，防止内存无界增长。
	MaxPendingPairings = 64
)

// ErrPairInvalid 表示配对令牌格式不合法、不存在、已过期或已被使用；这几种情况对外不可区分，避免给猜测者额外信息。
var ErrPairInvalid = errors.New("remote: 配对链接无效、已过期或已使用")

// ErrTooManyPairings 表示同时未兑换的配对令牌已达 [MaxPendingPairings]。
var ErrTooManyPairings = errors.New("remote: 未兑换的配对链接过多")

// PairTicket 是 [Pairings.Create] 的结果。Token 是唯一一次能拿到的明文，只应交给本机调用方（CLI 输出一次性链接），不得写日志或审计。
type PairTicket struct {
	Token     string
	Name      string
	Role      Role
	ExpiresAt time.Time
}

// PairInfo 是 [Pairings.Peek] 给确认页展示的信息，不含令牌。
type PairInfo struct {
	Name      string
	Role      Role
	ExpiresAt time.Time
}

type pendingPair struct {
	name    string
	role    Role
	expires time.Time
}

// Pairings 在内存里维护一次性配对令牌：不落盘（重启即全部失效）、32 字节随机熵、默认 5 分钟有效、兑换一次即作废。
// 内存里只保存令牌的 SHA-256，不保存明文。时间只经注入的 [Clock] 读取。可被多个 goroutine 并发使用。
type Pairings struct {
	clock Clock
	rand  io.Reader // 令牌随机源；测试可替换

	mu      sync.Mutex
	pending map[[sha256.Size]byte]pendingPair
}

// NewPairings 构造配对令牌表。clock 为 nil 时使用 [SystemClock]。
func NewPairings(clock Clock) *Pairings {
	if clock == nil {
		clock = SystemClock
	}
	return &Pairings{clock: clock, rand: rand.Reader, pending: map[[sha256.Size]byte]pendingPair{}}
}

// Create 为一台将要配对的设备签发一次性令牌。ttl 为 0 取 [DefaultPairTTL]，必须在 (0, MaxPairTTL] 内，否则返回 [ErrInvalid]；
// name 与 role 的校验与 [Store.Pair] 相同。未兑换的令牌达到 [MaxPendingPairings]（先清掉已过期的）返回 [ErrTooManyPairings]。
func (p *Pairings) Create(name string, role Role, ttl time.Duration) (PairTicket, error) {
	if err := validateText("name", name, MaxNameBytes, false); err != nil {
		return PairTicket{}, err
	}
	if !role.Valid() {
		return PairTicket{}, fmt.Errorf("%w: 未知角色 %q", ErrInvalid, string(role))
	}
	if ttl == 0 {
		ttl = DefaultPairTTL
	}
	if ttl < 0 || ttl > MaxPairTTL {
		return PairTicket{}, fmt.Errorf("%w: 配对有效期必须在 (0, %s] 内", ErrInvalid, MaxPairTTL)
	}
	var raw [PairTokenBytes]byte
	if _, err := io.ReadFull(p.rand, raw[:]); err != nil {
		return PairTicket{}, fmt.Errorf("remote: 生成配对令牌: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw[:])
	now := p.clock.Now()
	t := PairTicket{Token: token, Name: name, Role: role, ExpiresAt: now.Add(ttl)}

	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.pending {
		if !now.Before(e.expires) {
			delete(p.pending, k)
		}
	}
	if len(p.pending) >= MaxPendingPairings {
		return PairTicket{}, ErrTooManyPairings
	}
	p.pending[sha256.Sum256([]byte(token))] = pendingPair{name: name, role: role, expires: t.ExpiresAt}
	return t, nil
}

// Peek 只读地检查令牌是否有效并返回确认页要展示的信息，绝不消费令牌（GET /pair/<token> 只能走这里，
// 防止聊天软件的链接预览提前把一次性令牌用掉）。无效返回 [ErrPairInvalid]。
func (p *Pairings) Peek(token string) (PairInfo, error) {
	e, err := p.lookup(token, false)
	if err != nil {
		return PairInfo{}, err
	}
	return PairInfo{Name: e.name, Role: e.role, ExpiresAt: e.expires}, nil
}

// consume 校验并消费令牌：有效则原子地删除并返回登记信息，同一令牌并发兑换至多一个成功。无效返回 [ErrPairInvalid]。
func (p *Pairings) consume(token string) (PairInfo, error) {
	e, err := p.lookup(token, true)
	if err != nil {
		return PairInfo{}, err
	}
	return PairInfo{Name: e.name, Role: e.role, ExpiresAt: e.expires}, nil
}

func (p *Pairings) lookup(token string, consume bool) (pendingPair, error) {
	if !validBase64URLToken(token, PairTokenLen) {
		return pendingPair{}, ErrPairInvalid
	}
	key := sha256.Sum256([]byte(token))
	now := p.clock.Now()
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.pending[key]
	if !ok {
		return pendingPair{}, ErrPairInvalid
	}
	if !now.Before(e.expires) { // 过期的令牌顺手清掉
		delete(p.pending, key)
		return pendingPair{}, ErrPairInvalid
	}
	if consume {
		delete(p.pending, key)
	}
	return e, nil
}

// validBase64URLToken 报告 s 是否恰为 n 个 base64url 字符。逐字节检查字符集：标准库的 base64 解码会静默忽略 \r 与 \n，
// 不能只靠解码是否成功来判定令牌格式。
func validBase64URLToken(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isBase64URLByte(s[i]) {
			return false
		}
	}
	return true
}
