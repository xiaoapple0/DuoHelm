package secrets

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
)

// TopicLockState 是密钥库锁态变化的事件 Topic（M4 / Issue #86 R2c）。本包不依赖 eventbus，事件由 daemon 在
// [LockedOptions.OnStateChange] 回调里发布，Payload 约定为按值的 [LockStateEvent]。
const TopicLockState = "secrets.lock_state"

// LockStateEvent 是 [TopicLockState] 事件的 Payload。
type LockStateEvent struct {
	// Locked 为 true 表示密钥库刚被锁上（含锁定态启动之后的重新锁回），false 表示刚刚解锁。
	Locked bool
}

// ErrLocked 表示密钥库处于锁定态：口令尚未提供（或已被 [LockedStore.Lock] 收回），Get / Set / Delete 一律返回它。
var ErrLocked = errors.New("secrets: 密钥库处于锁定态，需要先解锁")

// ErrAlreadyUnlocked 表示 [LockedStore.Unlock] 时密钥库已经是解锁态（例如两个管理员同时提交口令，后到者得到它）。
var ErrAlreadyUnlocked = errors.New("secrets: 密钥库已经解锁")

// LockedOptions 是 [OpenLocked] 的参数。后端固定是口令加密文件（[BackendFile]）：系统密钥库后端没有“口令”可延迟提供。
type LockedOptions struct {
	// DataDir 是数据目录的绝对路径，必须已存在；密钥库文件固定为 <DataDir>/secrets.enc（同 [Options.DataDir]）。
	DataDir string
	// OnStateChange 在锁态**真正发生变化**之后被调用（解锁成功 → false，从解锁态锁回 → true）；已经锁着时再调 Lock、
	// 解锁失败、[LockedStore.Close] 都不触发。回调按状态变化的顺序串行调用（同一时刻至多一个），不同步持有内部状态锁：
	// 回调里可以调用 [LockedStore.Status]，但**不得**调用 Unlock / Lock / Close（会死锁）。回调应尽快返回，
	// 它会拖住后续的 Unlock / Lock（不影响 Get / Set / Delete）。可为 nil。
	OnStateChange func(locked bool)
}

// LockedStore 是以锁定态启动、稍后在内存中解锁的口令加密文件密钥库（延迟解锁）。
//
// 锁定态下它不读口令文件、也不碰 secrets.enc：Get / Set / Delete 一律返回 [ErrLocked]。[LockedStore.Unlock] 用调用方
// 提供的口令（内存中的 []byte，不落盘）打开 secrets.enc（不存在时与 [Open] 一样创建），成功后读写委托给内部的文件后端；
// [LockedStore.Lock] 清零派生密钥并回到锁定态。口令错误返回 [ErrBadPassphrase] 且保持锁定。
// 所有方法都可被多个 goroutine 并发调用。
//
// 口令只出现在 Unlock 的参数里；本包不写日志，错误信息不含口令，由 guard_test.go 机械保证。
type LockedStore struct {
	deps     fileDeps
	dataDir  string
	onChange func(locked bool)

	// unlockMu 串行化 Unlock：Argon2 很慢（秒级），期间不得持有 mu，否则 Get / Set / Delete / Lock 会被拖住。
	unlockMu sync.Mutex
	// cbMu 串行化“状态变化 + 回调”，使回调的调用顺序与状态变化的顺序一致。锁序：unlockMu → cbMu → mu。
	cbMu sync.Mutex

	mu     sync.RWMutex
	inner  *fileStore // nil 表示锁定态
	closed bool
}

var (
	_ Store     = (*LockedStore)(nil)
	_ io.Closer = (*LockedStore)(nil)
)

// OpenLocked 以锁定态创建延迟解锁的密钥库。它只校验数据目录（绝对路径且存在），不读取 secrets.enc 与任何口令文件。
func OpenLocked(opts LockedOptions) (*LockedStore, error) {
	return openLocked(opts, productionDeps())
}

// openLocked 是内部入口（deps 可注入，测试用它换成快速 kdf）。
func openLocked(opts LockedOptions, deps fileDeps) (*LockedStore, error) {
	if err := checkDataDir(opts.DataDir); err != nil {
		return nil, err
	}
	return &LockedStore{deps: deps, dataDir: opts.DataDir, onChange: opts.OnStateChange}, nil
}

// Status 返回后端（恒为 [BackendFile]）与当前是否锁定。已 [LockedStore.Close] 的密钥库按锁定报告。
func (s *LockedStore) Status() (backend Backend, locked bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return BackendFile, s.inner == nil
}

// notify 调用状态变化回调；调用方必须持有 cbMu（保证顺序），且不得持有 mu。
func (s *LockedStore) notify(locked bool) {
	if s.onChange != nil {
		s.onChange(locked)
	}
}

// Unlock 用口令解锁密钥库。passphrase 是调用方在内存中持有的口令，**Unlock 接管它并在返回前（无论成败）尽力清零**，
// 调用方不要在调用后继续使用；需要重试时重新读入口令。
//
// 空口令或超过 [MaxPassphraseSize] 字节返回 [ErrInvalidArgument]；口令错误返回 [ErrBadPassphrase] 且保持锁定；
// secrets.enc 损坏、权限过宽等同 [Open]；已解锁返回 [ErrAlreadyUnlocked]；已关闭返回 [ErrClosed]。
// 成功后触发 OnStateChange(false)。Argon2 不可中途取消，ctx 只在开始前检查。
//
// 已知限制：清零是尽力而为——Go 运行时、HTTP 与 JSON 解码可能已留下无法清零的副本，所以远程入口应用 [ReadPassphrase]
// 把请求体流式读进 []byte、不经 string；本包不承诺“内存中无残留”。
func (s *LockedStore) Unlock(ctx context.Context, passphrase []byte) error {
	defer zero(passphrase)
	if len(passphrase) == 0 {
		return fmt.Errorf("%w: 口令为空", ErrInvalidArgument)
	}
	if len(passphrase) > MaxPassphraseSize {
		return fmt.Errorf("%w: 口令超过 %d 字节", ErrInvalidArgument, MaxPassphraseSize)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	s.unlockMu.Lock()
	defer s.unlockMu.Unlock()
	s.mu.RLock()
	closed, unlocked := s.closed, s.inner != nil
	s.mu.RUnlock()
	switch {
	case closed:
		return ErrClosed
	case unlocked:
		return ErrAlreadyUnlocked
	}

	fs, err := openFileWithPass(ctx, s.dataDir, passphrase, s.deps)
	if err != nil {
		return err
	}

	s.cbMu.Lock()
	defer s.cbMu.Unlock()
	s.mu.Lock()
	if s.closed { // Argon2 期间被 Close
		s.mu.Unlock()
		_ = fs.Close()
		return ErrClosed
	}
	s.inner = fs
	s.mu.Unlock()
	s.notify(false)
	return nil
}

// Lock 清零内存里的派生密钥并回到锁定态；已锁定时什么也不做（不触发回调）。它会等正在进行的 Get / Set / Delete 完成。
// 之后可以再次 [LockedStore.Unlock]。已关闭返回 [ErrClosed]。
func (s *LockedStore) Lock() error {
	s.cbMu.Lock()
	defer s.cbMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	inner := s.inner
	s.inner = nil
	s.mu.Unlock()
	if inner == nil {
		return nil
	}
	_ = inner.Close()
	s.notify(true)
	return nil
}

// withInner 在读锁内对已解锁的内部存储执行 fn；锁定态返回 [ErrLocked]，已关闭返回 [ErrClosed]。
// 持有读锁到 fn 返回，所以 Lock / Close 会等进行中的操作完成，操作不会撞上被清零的密钥。
func (s *LockedStore) withInner(fn func(*fileStore) error) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed {
		return ErrClosed
	}
	if s.inner == nil {
		return ErrLocked
	}
	return fn(s.inner)
}

// Set 实现 [Store]；锁定态返回 [ErrLocked]（先于参数校验）。
func (s *LockedStore) Set(ctx context.Context, id string, value []byte) error {
	return s.withInner(func(in *fileStore) error { return in.Set(ctx, id, value) })
}

// Get 实现 [Store]；锁定态返回 [ErrLocked]（先于参数校验）。
func (s *LockedStore) Get(ctx context.Context, id string) (v []byte, err error) {
	err = s.withInner(func(in *fileStore) error {
		v, err = in.Get(ctx, id)
		return err
	})
	return v, err
}

// Delete 实现 [Store]；锁定态返回 [ErrLocked]（先于参数校验）。
func (s *LockedStore) Delete(ctx context.Context, id string) error {
	return s.withInner(func(in *fileStore) error { return in.Delete(ctx, id) })
}

// Close 清零派生密钥（若已解锁）并关闭；之后所有操作返回 [ErrClosed]。幂等，不触发 OnStateChange。
// 不要在 OnStateChange 回调里调用它。
func (s *LockedStore) Close() error {
	s.cbMu.Lock()
	defer s.cbMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.inner != nil {
		_ = s.inner.Close()
		s.inner = nil
	}
	return nil
}
