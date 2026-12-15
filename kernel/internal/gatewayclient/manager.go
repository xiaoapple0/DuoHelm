package gatewayclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"google.golang.org/grpc"

	gatewayv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/gateway/v1"
	"github.com/xiaoapple0/duohelm/internal/egress"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// DefaultKernelID 是 [ManagerConfig.KernelID] 为空时配对请求里自报的内核标识（仅供网关诊断，不参与认证）。
	DefaultKernelID = "duohelm-kernel"
	// PairActor 是配对写入的审计 actor：配对由用户发起。
	PairActor = "user"

	// allowlistReadTimeout 是出站白名单每次读取 gateway_peers 的时限。
	allowlistReadTimeout = 5 * time.Second
	// statusTimeout 是建连后确认网关身份的 GetGatewayStatus 调用的时限。
	statusTimeout = 10 * time.Second

	// 心跳、同步与重连退避的默认值（均可经 [ManagerConfig] 覆盖）。
	DefaultHeartbeatInterval = 5 * time.Second
	DefaultHeartbeatTimeout  = 15 * time.Second
	DefaultSyncTimeout       = 10 * time.Second
	DefaultReconnectInitial  = time.Second
	DefaultReconnectMax      = 30 * time.Second
)

// ManagerConfig 是 [NewManager] 的参数。
type ManagerConfig struct {
	// Store 与 Audit 必填：已配对网关表与审计链。
	Store *store.Store
	Audit *audit.Log
	// Secrets 是密钥库。nil 表示不可用（--secrets-backend none 或锁定态）：所有网关处于 [StateLocked]，配对与连接都 Fail-Closed，
	// 之后经 [Manager.Unlock] 提供。
	Secrets secrets.Store
	// Clock 为 nil 时使用 [SystemClock]；用于配对时间与客户端证书的有效期。
	Clock Clock
	// KernelID 是配对请求里自报的内核标识，为空取 [DefaultKernelID]。
	KernelID string
	// Logger 为 nil 时丢弃日志。日志绝不含配对码、私钥或证书内容。
	Logger *slog.Logger

	// HaltState 返回内核当前的全局急停状态（true 为已急停），必填：每次 SyncSafetyState 都在发送瞬间读取它，
	// 没有可信的急停状态来源就无法保证对账的正确性，所以不接受 nil（Fail-Closed，绝不默认“未急停”）。
	// 它必须快速返回、不得阻塞，也不得回调本包。daemon 装配时通常是 halt.Controller.State().Halted。
	HaltState func() bool
	// Bus 为 nil 时不发布事件；否则网关状态每次变化都在 [TopicGatewayState] 上发布一条 [StateEvent]。
	Bus *eventbus.Bus
	// Timers 是心跳节拍、心跳超时与重连退避的定时器来源，为 nil 时使用 [SystemTimers]。与 Clock 应来自同一个时间源。
	Timers Timers

	// HeartbeatInterval 是内核发送心跳的间隔，0 取 [DefaultHeartbeatInterval]；HeartbeatTimeout 是没有收到任何 Pong
	// 即判定失联的时限，0 取 [DefaultHeartbeatTimeout]，且必须大于 HeartbeatInterval。负数非法。
	HeartbeatInterval time.Duration
	HeartbeatTimeout  time.Duration
	// SyncTimeout 是单次 SyncSafetyState 调用的时限（经 context，随真实时间），0 取 [DefaultSyncTimeout]。
	SyncTimeout time.Duration
	// ReconnectInitial 与 ReconnectMax 是指数退避重连的首次等待与上限（每次失败翻倍，成功上线后重置），
	// 0 分别取 [DefaultReconnectInitial] 与 [DefaultReconnectMax]，且 ReconnectMax 不得小于 ReconnectInitial。
	ReconnectInitial time.Duration
	ReconnectMax     time.Duration
}

func (c *ManagerConfig) applyDefaults() error {
	for name, d := range map[string]time.Duration{
		"HeartbeatInterval": c.HeartbeatInterval, "HeartbeatTimeout": c.HeartbeatTimeout, "SyncTimeout": c.SyncTimeout,
		"ReconnectInitial": c.ReconnectInitial, "ReconnectMax": c.ReconnectMax,
	} {
		if d < 0 {
			return fmt.Errorf("%w: %s 不能为负", ErrInvalid, name)
		}
	}
	def := func(p *time.Duration, v time.Duration) {
		if *p == 0 {
			*p = v
		}
	}
	def(&c.HeartbeatInterval, DefaultHeartbeatInterval)
	def(&c.HeartbeatTimeout, DefaultHeartbeatTimeout)
	def(&c.SyncTimeout, DefaultSyncTimeout)
	def(&c.ReconnectInitial, DefaultReconnectInitial)
	def(&c.ReconnectMax, DefaultReconnectMax)
	if c.HeartbeatTimeout <= c.HeartbeatInterval {
		return fmt.Errorf("%w: HeartbeatTimeout（%s）必须大于 HeartbeatInterval（%s）", ErrInvalid, c.HeartbeatTimeout, c.HeartbeatInterval)
	}
	if c.ReconnectMax < c.ReconnectInitial {
		return fmt.Errorf("%w: ReconnectMax（%s）不能小于 ReconnectInitial（%s）", ErrInvalid, c.ReconnectMax, c.ReconnectInitial)
	}
	return nil
}

// Manager 管理内核到全部已配对网关的连接：持有 [PeerStore]、出站白名单与每个网关一个 [Client]。可被多个 goroutine 并发使用。
//
// [Manager.Start] 与 [Manager.Unlock] 为每个已启用且未 locked 的网关启动一个常驻 goroutine：建连 → 心跳 → 对账 → online，
// 失联即 Fail-Closed 并按指数退避重连（见 session.go），[Manager.Close] 有序停止它们并等待退出。
type Manager struct {
	cfg    ManagerConfig
	clock  Clock
	timers Timers
	log    *slog.Logger
	policy egress.Policy // 唯一的出站入口 internal/egress 的策略；白名单由 [Manager.allowedTargets] 每次拨号重新求值

	mu      sync.Mutex
	peers   *PeerStore
	clients map[string]*Client
	pairing map[string]int // 正在进行的 Pair 目标 addr → 并发数；Pair 结束即移除
	closed  bool

	loopCtx    context.Context // 全部常驻 goroutine 的生命周期；Close 时取消
	loopCancel context.CancelFunc

	// 仅供测试：在并发窗口里确定性地插入其他操作，生产路径恒为 nil。调用时不持有任何锁。
	hooks struct {
		afterList    func() // syncClients 读完网关列表、重新加锁之前
		afterDial    func() // Client.connect 拨号完成、挂载连接之前
		pairSnapshot func() // Pair 读取 closed / locked / PeerStore 快照之后、据此判定之前
	}
}

// NewManager 构造 Manager。它不连接任何网关：先 [Manager.Start]。
func NewManager(cfg ManagerConfig) (*Manager, error) {
	if cfg.Store == nil || cfg.Audit == nil {
		return nil, errors.New("gatewayclient: NewManager 的 Store 与 Audit 不能为空")
	}
	if cfg.HaltState == nil {
		return nil, errors.New("gatewayclient: NewManager 的 HaltState 不能为空（没有急停状态来源就无法对账，拒绝默认“未急停”）")
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock
	}
	if cfg.Timers == nil {
		cfg.Timers = SystemTimers
	}
	if err := cfg.applyDefaults(); err != nil {
		return nil, err
	}
	if cfg.KernelID == "" {
		cfg.KernelID = DefaultKernelID
	}
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	ps, err := NewPeerStore(cfg.Store, cfg.Audit, cfg.Secrets, cfg.Clock)
	if err != nil {
		return nil, err
	}
	m := &Manager{cfg: cfg, clock: cfg.Clock, timers: cfg.Timers, log: log, peers: ps, clients: map[string]*Client{}, pairing: map[string]int{}}
	m.loopCtx, m.loopCancel = context.WithCancel(context.Background())
	m.policy = egress.Policy{AllowFunc: m.allowedTargets}
	return m, nil
}

// allowedTargets 是出站白名单：已启用的已配对网关的 addr，加上正在进行的 Pair 目标。其余目标（含回环）一律由 egress 拒绝。
// 每次拨号重新求值，所以解除配对 / 禁用立即生效；读表失败时只保留 Pair 目标（Fail-Closed，绝不放宽）。
func (m *Manager) allowedTargets() []string {
	m.mu.Lock()
	ps := m.peers
	out := make([]string, 0, len(m.pairing))
	for addr := range m.pairing {
		out = append(out, addr)
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), allowlistReadTimeout)
	defer cancel()
	list, err := ps.ListPeers(ctx)
	if err != nil {
		m.log.Warn("读取已配对网关失败，出站白名单只保留正在进行的配对目标", "error", err)
		return out
	}
	for _, p := range list {
		if p.Enabled {
			out = append(out, p.Addr)
		}
	}
	return out
}

// Peers 返回当前的 [PeerStore]（解锁后会换成带密钥库的新实例，所以不要长期缓存）。
func (m *Manager) Peers() *PeerStore {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peers
}

// Locked 报告密钥库是否不可用。
func (m *Manager) Locked() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg.Secrets == nil
}

// Start 为每个已启用的已配对网关创建 [Client] 并启动其常驻连接 goroutine（立即返回，不等待连接完成）。
// 密钥库不可用时所有网关为 [StateLocked]，不连接。读不到网关列表（含行不合法）返回错误，不创建任何 Client
// （状态未知不等于没有网关）。ctx 只约束读网关列表；常驻 goroutine 的生命周期由 [Manager.Close] 控制。
// 可重复调用：对账 Client 与 gateway_peers，新增的网关启动连接，已在运行的不受影响（daemon 在配对 / 解除配对后调用它，G3b-1）。
func (m *Manager) Start(ctx context.Context) error {
	if err := m.syncClients(ctx); err != nil {
		return err
	}
	m.startLoops()
	return nil
}

// HaltChanged 通知 Manager 全局急停状态发生了变化（急停或解除）：对每个已建连的网关立即重新读取 [ManagerConfig.HaltState]
// 并推送 SyncSafetyState。推送失败或网关未确认当作失联处理（Fail-Closed，断开并重新对账）。
// 通知可被合并：多次连续变化只保证最终推送的是最新状态。未在线的网关不需要推送：它们重连对账时会带上当时的急停状态。
// 不会阻塞。急停状态变化后必须调用它（daemon 的 haltForwarder 订阅 kernel.halt 后调用，G3b-1）。
func (m *Manager) HaltChanged() {
	for _, c := range m.Clients() {
		c.signalHalt()
	}
}

// halted 读取当前的全局急停状态。
func (m *Manager) halted() bool { return m.cfg.HaltState() }

// startLoops 为每个未 locked、尚未运行的 Client 启动常驻 goroutine。
func (m *Manager) startLoops() {
	for _, c := range m.Clients() {
		c.startLoop(m.loopCtx)
	}
}

// syncClients 让 clients 与 gateway_peers 里已启用的网关一致：新增缺少的，移除已不存在或已禁用的（并关闭其连接）。
func (m *Manager) syncClients(ctx context.Context) error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrManagerClosed
	}
	ps := m.peers
	m.mu.Unlock()

	list, err := ps.ListPeers(ctx)
	if err != nil {
		return err
	}
	want := map[string]Peer{}
	for _, p := range list {
		if p.Enabled {
			want[p.GatewayID] = p
		}
	}
	if h := m.hooks.afterList; h != nil {
		h()
	}
	var drop []*Client
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrManagerClosed
	}
	// 锁序：全包统一 m.mu → c.mu，持有 c.mu 时绝不再取 m.mu（见 Client.connect）。
	// locked 必须在这里（重新加锁之后）读取：读库期间可能发生了 Unlock，锁外的快照已过期。
	locked := m.cfg.Secrets == nil
	for id, c := range m.clients {
		if _, ok := want[id]; !ok {
			drop = append(drop, c)
			delete(m.clients, id)
		}
	}
	for id, p := range want {
		if c, ok := m.clients[id]; ok {
			c.setPeer(p)
			continue
		}
		initial := StateOffline
		if locked {
			initial = StateLocked
		}
		m.clients[id] = newClient(m, p, initial)
	}
	m.mu.Unlock()
	// 关闭连接不需要 m.mu，释放后同步执行：不留不受控的后台 goroutine。
	for _, c := range drop {
		c.Close()
	}
	return nil
}

// Unlock 在密钥库可用后调用（例如 #86 的解锁事件）：换上 sec，把 [StateLocked] 的网关转为 [StateOffline] 并自动启动连接。
// sec 为 nil 返回 [ErrInvalid]（要锁定请重启 daemon）。已经解锁时再次调用会换用新的 sec 并重新同步网关列表。
func (m *Manager) Unlock(ctx context.Context, sec secrets.Store) error {
	if sec == nil {
		return fmt.Errorf("%w: Unlock 需要可用的密钥库", ErrInvalid)
	}
	ps, err := NewPeerStore(m.cfg.Store, m.cfg.Audit, sec, m.clock)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return ErrManagerClosed
	}
	m.cfg.Secrets = sec
	m.peers = ps
	clients := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		clients = append(clients, c)
	}
	m.mu.Unlock()
	for _, c := range clients {
		c.unlocked()
	}
	if err := m.syncClients(ctx); err != nil {
		return err
	}
	m.startLoops()
	return nil
}

// WatchUnlock 阻塞地订阅解锁通知：每从 ch 收到一个密钥库就调用 [Manager.Unlock]，直到 ctx 结束或 ch 关闭。
// 它是 #86 的密钥库解锁事件与本包之间的适配点；失败只记日志，等下一次通知再试。
func (m *Manager) WatchUnlock(ctx context.Context, ch <-chan secrets.Store) {
	for {
		select {
		case <-ctx.Done():
			return
		case sec, ok := <-ch:
			if !ok {
				return
			}
			if sec == nil {
				continue
			}
			if err := m.Unlock(ctx, sec); err != nil {
				m.log.Warn("密钥库解锁后连接网关失败", "error", err)
			}
		}
	}
}

// Client 返回 gatewayID 对应的 [Client]。
func (m *Manager) Client(gatewayID string) (*Client, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.clients[gatewayID]
	return c, ok
}

// Clients 按 gateway_id 升序返回全部 [Client]。
func (m *Manager) Clients() []*Client {
	m.mu.Lock()
	out := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		out = append(out, c)
	}
	m.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].GatewayID() < out[j].GatewayID() })
	return out
}

// States 返回每个网关当前的 [State]。
func (m *Manager) States() map[string]State {
	out := map[string]State{}
	for _, c := range m.Clients() {
		out[c.GatewayID()] = c.State()
	}
	return out
}

// Close 停止全部常驻 goroutine（等待它们退出）、关闭全部连接并拒绝之后的 Start / Unlock / Pair。幂等。
func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	m.loopCancel()
	clients := make([]*Client, 0, len(m.clients))
	for _, c := range m.clients {
		clients = append(clients, c)
	}
	m.clients = map[string]*Client{}
	m.mu.Unlock()
	for _, c := range clients {
		c.Close()
	}
}

// 连接挂载阶段的错误，用 errors.Is 判断。
var (
	// ErrManagerClosed 表示 Manager 已 [Manager.Close]。
	ErrManagerClosed = errors.New("gatewayclient: Manager 已关闭")
	// ErrClientRemoved 表示拨号期间该网关已被禁用或解除配对（Client 不再登记在 Manager 里）：新建的连接已关闭，不会挂到已移除的 Client 上。
	ErrClientRemoved = errors.New("gatewayclient: 网关已被移除或禁用，放弃刚建立的连接")
	// ErrConnectSuperseded 表示拨号期间同一 Client 的状态已被并发的连接、关闭或锁定改变：新建的连接已关闭。
	ErrConnectSuperseded = errors.New("gatewayclient: 拨号期间 Client 状态已被并发操作改变，放弃刚建立的连接")
)

// Client 是到一个已配对网关的客户端：持有该网关的连接与 [State]。只有 [StateOnline] 时 [Client.Conn] 才返回连接。
type Client struct {
	m *Manager

	mu     sync.Mutex
	peer   Peer
	state  State
	conn   *grpc.ClientConn
	closed bool        // Close 之后为 true：不再启动常驻 goroutine，也不再挂载新连接
	loop   *loopHandle // 正在运行的常驻 goroutine；nil 表示没有

	haltCh chan struct{} // 容量 1 的急停变化通知，见 [Manager.HaltChanged]
}

// loopHandle 是一个 Client 的常驻 goroutine：cancel 让它退出，done 在它完全退出后关闭。
type loopHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// newClient 创建 Client，初始状态直接是 initial：不经 [Client.setStateLocked]，所以不会发布“offline → initial”的伪转换事件。
func newClient(m *Manager, p Peer, initial State) *Client {
	return &Client{m: m, peer: p, state: initial, haltCh: make(chan struct{}, 1)}
}

// setStateLocked 切换状态并在变化时发布 [TopicGatewayState] 事件。调用方必须持有 c.mu：事件在状态变化的同一临界区内发布
// （总线 Publish 永不阻塞），所以订阅者看到的事件顺序与状态变化顺序一致。
func (c *Client) setStateLocked(s State, reason string) {
	if c.state == s {
		return
	}
	prev := c.state
	c.state = s
	if bus := c.m.cfg.Bus; bus != nil {
		bus.Publish(eventbus.Event{Topic: TopicGatewayState, Payload: StateEvent{GatewayID: c.peer.GatewayID, State: s, Previous: prev, Reason: reason}})
	}
}

// signalHalt 非阻塞地通知常驻 goroutine 重新读取急停状态并同步。
func (c *Client) signalHalt() {
	select {
	case c.haltCh <- struct{}{}:
	default:
	}
}

// GatewayID 返回网关标识。
func (c *Client) GatewayID() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peer.GatewayID
}

// Peer 返回网关的配对记录快照。
func (c *Client) Peer() Peer {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.peer
}

func (c *Client) setPeer(p Peer) {
	c.mu.Lock()
	c.peer = p
	c.mu.Unlock()
}

// State 返回当前连接状态。
func (c *Client) State() State {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

func (c *Client) setState(s State) {
	c.mu.Lock()
	c.setStateLocked(s, "")
	c.mu.Unlock()
}

// unlocked 把 locked 转为 offline；其他状态不变。
func (c *Client) unlocked() {
	c.mu.Lock()
	if c.state == StateLocked {
		c.setStateLocked(StateOffline, "密钥库已解锁")
	}
	c.mu.Unlock()
}

// Conn 返回可发起转发调用的连接。只有 [StateOnline] 返回连接，其余状态返回满足 errors.Is(err, [ErrGatewayOffline]) 的错误
// （locked 另外满足 errors.Is(err, [ErrSecretsUnavailable])）。调用方不得缓存返回的连接：状态变化后须重新取。
func (c *Client) Conn() (grpc.ClientConnInterface, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.state {
	case StateOnline:
		if c.conn != nil {
			return c.conn, nil
		}
	case StateLocked:
		return nil, fmt.Errorf("%w: 状态 %s: %w", ErrGatewayOffline, c.state, ErrSecretsUnavailable)
	}
	return nil, fmt.Errorf("%w: 状态 %s", ErrGatewayOffline, c.state)
}

// Close 停止常驻 goroutine（等待其退出）、关闭连接并回到 offline（locked 保持）。之后不再重连。幂等。
func (c *Client) Close() {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.conn = nil
	if c.state != StateLocked {
		c.setStateLocked(StateOffline, "已关闭")
	}
	h := c.loop
	c.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	if h != nil {
		h.cancel()
		<-h.done
	}
}

// startLoop 启动常驻 goroutine（见 [Client.run]）。已在运行、已 Close 或处于 locked 时什么也不做。
func (c *Client) startLoop(parent context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loop != nil || c.closed || c.state == StateLocked {
		return
	}
	ctx, cancel := context.WithCancel(parent)
	h := &loopHandle{cancel: cancel, done: make(chan struct{})}
	c.loop = h
	go func() {
		defer close(h.done)
		defer func() {
			c.mu.Lock()
			if c.loop == h {
				c.loop = nil
			}
			c.mu.Unlock()
			cancel()
		}()
		c.run(ctx)
	}()
}

// connect 单次建连：读客户端证书 → 经 egress 拨号并固定服务端指纹 → 用 GetGatewayStatus 确认已被网关接受且身份正确。
// 成功后停在 [StateReconciling]（连接已建立、尚未完成状态核对与急停同步，仍拒绝转发；转为 online 由常驻 goroutine 在心跳建立并
// 同步成功后完成，见 [Client.run]）；失败回到 [StateOffline]。
// 密钥库不可用返回 [ErrSecretsUnavailable] 且不拨号；网关被禁用时不连接。
func (c *Client) connect(ctx context.Context) error {
	m := c.m
	c.mu.Lock()
	if c.closed { // 已 Close 的 Client 不再拨号（挂载处也会拒绝，但那时已经白白建了一条连接）
		c.mu.Unlock()
		return ErrConnectSuperseded
	}
	if c.state == StateLocked {
		c.mu.Unlock()
		return ErrSecretsUnavailable
	}
	p := c.peer
	old := c.conn
	c.conn = nil
	c.setStateLocked(StateOffline, "重新建连")
	c.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	if !p.Enabled {
		return fmt.Errorf("%w: 网关 %s 已禁用", ErrInvalid, p.GatewayID)
	}

	cert, err := m.Peers().LoadClientCert(ctx, p.GatewayID)
	if err != nil {
		// 仅在 Manager 此刻仍处于锁定态时才转 locked：m.Peers() 取到旧的无密钥库 PeerStore、随后 Unlock 完成的竞态下，
		// 再置 locked 会让网关停在 locked 直到下一次解锁。
		if errors.Is(err, ErrSecretsUnavailable) && m.Locked() {
			c.setState(StateLocked)
		}
		return err
	}
	conn, err := m.dialPeer(ctx, p, cert)
	if err != nil {
		return err
	}
	if h := m.hooks.afterDial; h != nil {
		h()
	}
	// 挂载连接：锁序 m.mu → c.mu，且必须在同一临界区内确认 Manager 未关闭、Client 仍登记在册、状态仍是 offline。
	m.mu.Lock()
	c.mu.Lock()
	var attachErr error
	switch {
	case m.closed:
		attachErr = ErrManagerClosed
	case m.clients[p.GatewayID] != c:
		attachErr = fmt.Errorf("%w（%s）", ErrClientRemoved, p.GatewayID)
	case c.closed || c.state != StateOffline:
		attachErr = fmt.Errorf("%w（%s，当前 %s）", ErrConnectSuperseded, p.GatewayID, c.state)
	default:
		c.conn = conn
		c.setStateLocked(StateReconciling, "已建连，待状态核对")
	}
	c.mu.Unlock()
	m.mu.Unlock()
	if attachErr != nil {
		_ = conn.Close()
	}
	return attachErr
}

// pairSnapshot 在单次加锁内读取 Pair 的判定依据：closed、密钥库是否可用与当时的 [PeerStore]。
// 三者必须来自同一次快照，否则 Unlock 夹在读取之间会让判定与持久化用的 PeerStore 不一致。
func (m *Manager) pairSnapshot() (ps *PeerStore, closed, locked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.peers, m.closed, m.cfg.Secrets == nil
}

// dialPeer 向已配对网关建连并确认：服务端叶证书指纹必须等于配对时固定的指纹；之后用一次受保护的 GetGatewayStatus
// 证明网关接受了我们的客户端证书，并核对返回的 gateway_id。任何一步失败都关闭连接并返回错误。
func (m *Manager) dialPeer(ctx context.Context, p Peer, cert tls.Certificate) (*grpc.ClientConn, error) {
	tlsCfg, err := newPinnedConfig(cert, p.ServerFingerprint, m.clock)
	if err != nil {
		return nil, err
	}
	conn, err := m.openConn(ctx, p.Addr, tlsCfg)
	if err != nil {
		return nil, err
	}
	sctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	st, err := gatewayv1.NewGatewayControlServiceClient(conn).GetGatewayStatus(sctx, &gatewayv1.GetGatewayStatusRequest{})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("gatewayclient: 确认网关 %s 身份失败: %w", p.GatewayID, err)
	}
	if st.GetGatewayId() != p.GatewayID {
		_ = conn.Close()
		return nil, fmt.Errorf("gatewayclient: 网关自报的 gateway_id 与配对记录不一致，拒绝连接（%s）", p.GatewayID)
	}
	return conn, nil
}
