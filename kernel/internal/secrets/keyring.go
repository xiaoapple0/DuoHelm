package secrets

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

const (
	// KeyringService 是系统密钥库里所有条目使用的固定服务名（P3 门禁结论）。
	KeyringService = "DuoHelm"
	// DefaultKeyringTimeout 是系统密钥库每一次调用的默认超时：超时返回 [ErrUnavailable]，而不是挂起。
	DefaultKeyringTimeout = 5 * time.Second
)

// keyringBackend 是平台相关的系统密钥库后端：每个方法只做一次原始读写。
// id 与值已由 keyringStore 校验；超时、取消与错误分类也由 keyringStore 统一处理。
//
// 约定：get 找不到条目时返回 [ErrNotFound]（可以带上下文）；其余失败返回任何普通错误即可，
// 由 keyringStore 统一包装成 [ErrUnavailable]。错误文本不得含密钥值。
type keyringBackend interface {
	// probe 检查系统密钥库当前是否可达（不读写任何条目）。
	probe(ctx context.Context) error
	set(ctx context.Context, id string, value []byte) error
	get(ctx context.Context, id string) ([]byte, error)
	delete(ctx context.Context, id string) error
}

// keyringDeps 是 keyring 后端的可注入依赖：默认测试用假后端与短超时，生产用平台后端与 5 秒超时。
type keyringDeps struct {
	timeout    time.Duration
	newBackend func() (keyringBackend, error)
}

func productionKeyringDeps() keyringDeps {
	return keyringDeps{timeout: DefaultKeyringTimeout, newBackend: newPlatformKeyring}
}

// keyringStore 在平台后端外面统一做：参数校验、每次调用的超时、错误分类与 Close 语义。
type keyringStore struct {
	b       keyringBackend
	timeout time.Duration
	closed  atomic.Bool
}

// openKeyring 打开系统密钥库后端，并用一次 probe 确认它当前可达（失败返回 [ErrUnavailable]）。
func openKeyring(ctx context.Context, deps keyringDeps) (*keyringStore, error) {
	if deps.timeout <= 0 || deps.newBackend == nil {
		return nil, fmt.Errorf("%w: keyring 依赖未配置超时或后端", ErrInvalidArgument)
	}
	b, err := deps.newBackend()
	if err != nil {
		return nil, classify(ctx, ctx, "初始化", err, deps.timeout)
	}
	s := &keyringStore{b: b, timeout: deps.timeout}
	if _, err := s.call(ctx, "探测", func(cctx context.Context) ([]byte, error) { return nil, b.probe(cctx) }); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *keyringStore) Set(ctx context.Context, id string, value []byte) error {
	if err := validateID(id); err != nil {
		return err
	}
	if err := validateValue(value); err != nil {
		return err
	}
	// 复制一份交给后台调用：超时后调用方可能已经复用 value 的缓冲区，而被放弃的调用还在读它。
	v := append([]byte(nil), value...)
	_, err := s.call(ctx, "写入", func(cctx context.Context) ([]byte, error) {
		defer zero(v)
		return nil, s.b.set(cctx, id, v)
	})
	return err
}

func (s *keyringStore) Get(ctx context.Context, id string) ([]byte, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	v, err := s.call(ctx, "读取", func(cctx context.Context) ([]byte, error) { return s.b.get(cctx, id) })
	if err != nil {
		return nil, err
	}
	if len(v) > MaxValueSize {
		// 条目不是本包写的（或被别的程序改过）：不把超过统一上限的值交给调用方。
		zero(v)
		return nil, fmt.Errorf("%w: 系统密钥库里的条目超过 %d 字节上限", ErrCorrupted, MaxValueSize)
	}
	if v == nil {
		v = []byte{}
	}
	return v, nil
}

func (s *keyringStore) Delete(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	_, err := s.call(ctx, "删除", func(cctx context.Context) ([]byte, error) { return nil, s.b.delete(cctx, id) })
	return err
}

// Close 使之后所有操作返回 [ErrClosed]，幂等。系统密钥库里的条目不受影响。
func (s *keyringStore) Close() error {
	s.closed.Store(true)
	return nil
}

// call 在带超时的上下文里运行 fn，并保证在超时或调用方取消时一定及时返回：
// 即使后端调用本身不响应 ctx（如 Windows 的 advapi32 同步系统调用），也不会把调用方挂住。
// 被放弃的调用会在后台继续跑到它自己返回为止（Windows 上对应一个 goroutine 与一个系统线程），
// 它返回的值会被清零；超时后这次操作是否已生效是未知的。
func (s *keyringStore) call(ctx context.Context, op string, fn func(context.Context) ([]byte, error)) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	type result struct {
		v   []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		v, err := fn(cctx)
		ch <- result{v, err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			zero(r.v)
			return nil, classify(ctx, cctx, op, r.err, s.timeout)
		}
		return r.v, nil
	case <-cctx.Done():
		go func() { zero((<-ch).v) }()
		return nil, classify(ctx, cctx, op, cctx.Err(), s.timeout)
	}
}

// classify 把后端错误归类为可判别的错误：
//   - 调用方自己的 ctx 已取消 / 超时 → 返回 ctx 的错误（不是“后端不可用”）；
//   - [ErrNotFound]、[ErrUnavailable]、[ErrCorrupted] 原样保留；
//   - 本包的超时（cctx 到期）→ [ErrUnavailable]；
//   - 其余任何后端失败（总线不可达、被锁、被拒绝、命令失败等）→ [ErrUnavailable]，并带上底层错误的文本。
//
// 底层错误由各平台后端构造，约定不含密钥值。
func classify(parent, cctx context.Context, op string, err error, timeout time.Duration) error {
	if perr := parent.Err(); perr != nil {
		return perr
	}
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrUnavailable), errors.Is(err, ErrCorrupted):
		return err
	case errors.Is(err, context.DeadlineExceeded) || cctx.Err() != nil:
		return fmt.Errorf("%w: 系统密钥库%s超过 %s 未完成（可能被锁定、需要交互授权或没有响应）", ErrUnavailable, op, timeout)
	default:
		return fmt.Errorf("%w: 系统密钥库%s失败：%w", ErrUnavailable, op, err)
	}
}
