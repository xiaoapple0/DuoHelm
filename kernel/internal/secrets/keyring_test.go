package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeKeyring 是内存假后端：默认测试只用它，绝不触碰真实系统密钥库。
type fakeKeyring struct {
	mu        sync.Mutex
	data      map[string][]byte
	probeErr  error
	opErr     error // 非 nil 时所有读写删返回它
	getRaw    []byte
	getRawSet bool
	// block 非 nil 时，读写删先阻塞到 block 被关闭（respectCtx 为 true 时同时响应 ctx）。
	block      chan struct{}
	respectCtx bool
	inflight   sync.WaitGroup
	// entered 在每个读写删调用进入后端（WaitGroup.Add 之后）时收到一个信号：被放弃的调用跑在 keyringStore 起的 goroutine 里，
	// 测试在 Cleanup 的 inflight.Wait 之前必须先等到它们都已进入后端，否则 Add 可能与 Wait 并发（-race 会报）。
	entered chan struct{}
	seenSet []byte // 最近一次 set 收到的值（用来断言它是副本）
}

func newFakeKeyring() *fakeKeyring {
	return &fakeKeyring{data: map[string][]byte{}, entered: make(chan struct{}, 64)}
}

// enter 登记一个进入后端的调用；调用方 defer f.inflight.Done()。
func (f *fakeKeyring) enter() {
	f.inflight.Add(1)
	f.entered <- struct{}{}
}

// awaitEntered 等到 n 个调用都已进入后端（它们在被放弃的 goroutine 里，调用方已经拿到了超时返回）。
func (f *fakeKeyring) awaitEntered(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-f.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("等不到第 %d 个调用进入后端", i+1)
		}
	}
}

func (f *fakeKeyring) wait(ctx context.Context) error {
	if f.block == nil {
		return nil
	}
	if f.respectCtx {
		select {
		case <-f.block:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	}
	<-f.block
	return nil
}

func (f *fakeKeyring) probe(context.Context) error { return f.probeErr }

func (f *fakeKeyring) set(ctx context.Context, id string, value []byte) error {
	f.enter()
	defer f.inflight.Done()
	if err := f.wait(ctx); err != nil {
		return err
	}
	if f.opErr != nil {
		return f.opErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seenSet = value
	f.data[id] = append([]byte(nil), value...)
	return nil
}

func (f *fakeKeyring) get(ctx context.Context, id string) ([]byte, error) {
	f.enter()
	defer f.inflight.Done()
	if err := f.wait(ctx); err != nil {
		return nil, err
	}
	if f.opErr != nil {
		return nil, f.opErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getRawSet {
		return f.getRaw, nil
	}
	v, ok := f.data[id]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (f *fakeKeyring) delete(ctx context.Context, id string) error {
	f.enter()
	defer f.inflight.Done()
	if err := f.wait(ctx); err != nil {
		return err
	}
	if f.opErr != nil {
		return f.opErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.data[id]; !ok {
		return ErrNotFound
	}
	delete(f.data, id)
	return nil
}

func openFake(t *testing.T, f *fakeKeyring, timeout time.Duration) *keyringStore {
	t.Helper()
	s, err := openKeyring(context.Background(), keyringDeps{
		timeout:    timeout,
		newBackend: func() (keyringBackend, error) { return f, nil },
	})
	if err != nil {
		t.Fatalf("openKeyring: %v", err)
	}
	// 被放弃的后台调用必须在测试结束前退出（不留 goroutine）。
	t.Cleanup(func() {
		if f.block != nil {
			select {
			case <-f.block:
			default:
				close(f.block)
			}
		}
		f.inflight.Wait()
	})
	return s
}

func TestKeyringRoundTrip(t *testing.T) {
	f := newFakeKeyring()
	s := openFake(t, f, time.Minute)
	ctx := context.Background()

	if err := s.Set(ctx, "openai.key", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "openai.key", []byte("v2")); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "openai.key")
	if err != nil || string(got) != "v2" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := s.Set(ctx, "empty", nil); err != nil {
		t.Fatal(err)
	}
	got, err = s.Get(ctx, "empty")
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("零长度值应读回非 nil 的空切片：%#v, %v", got, err)
	}
	if err := s.Delete(ctx, "openai.key"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(ctx, "openai.key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后 Get: %v", err)
	}
	if err := s.Delete(ctx, "openai.key"); !errors.Is(err, ErrNotFound) {
		t.Errorf("重复 Delete: %v", err)
	}
}

// 参数校验与文件后端同一口径，且在调用后端之前完成（后端一次都不会被调用）。
func TestKeyringValidatesBeforeBackend(t *testing.T) {
	f := newFakeKeyring()
	f.opErr = errors.New("后端不应被调用")
	s := openFake(t, f, time.Minute)
	ctx := context.Background()
	for _, id := range []string{"", "Upper", strings.Repeat("a", MaxIDLen+1), "a b", "a'b", `a\b`} {
		if err := s.Set(ctx, id, []byte("v")); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Set(%q): %v", id, err)
		}
		if _, err := s.Get(ctx, id); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Get(%q): %v", id, err)
		}
		if err := s.Delete(ctx, id); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("Delete(%q): %v", id, err)
		}
	}
	if err := s.Set(ctx, "k", make([]byte, MaxValueSize+1)); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("超长值: %v", err)
	}
	// 最长 id 与最长值是合法的（后端返回 opErr 说明已经越过了校验）。
	err := s.Set(ctx, strings.Repeat("a", MaxIDLen), make([]byte, MaxValueSize))
	if errors.Is(err, ErrInvalidArgument) {
		t.Errorf("128 字节 id + 2560 字节值应通过校验：%v", err)
	}
}

// 后端不响应 ctx（如 Windows 同步系统调用）时，keyringStore 仍在超时内返回 ErrUnavailable。
func TestKeyringTimeoutUnresponsiveBackend(t *testing.T) {
	for _, respect := range []bool{false, true} {
		t.Run(fmt.Sprintf("respectCtx=%v", respect), func(t *testing.T) {
			const timeout = 100 * time.Millisecond
			f := newFakeKeyring()
			f.block = make(chan struct{})
			f.respectCtx = respect
			s := openFake(t, f, timeout)
			ctx := context.Background()

			ops := map[string]func() error{
				"Set":    func() error { return s.Set(ctx, "k", []byte("v")) },
				"Get":    func() error { _, err := s.Get(ctx, "k"); return err },
				"Delete": func() error { return s.Delete(ctx, "k") },
			}
			for name, op := range ops {
				start := time.Now()
				err := op()
				elapsed := time.Since(start)
				f.awaitEntered(t, 1)
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("%s: 期望 ErrUnavailable，实际 %v", name, err)
				}
				if errors.Is(err, context.Canceled) {
					t.Errorf("%s: 本包超时不应表现为调用方取消：%v", name, err)
				}
				// 时序双向留余量：不早于超时的一半（确实等过），不晚于 10 秒（没有挂起）。
				if elapsed < timeout/2 || elapsed > 10*time.Second {
					t.Errorf("%s: 耗时 %s 不合理（超时 %s）", name, elapsed, timeout)
				}
			}
		})
	}
}

// 调用方自己的取消 / 截止时间返回 ctx 的错误，而不是“后端不可用”。
func TestKeyringCallerContext(t *testing.T) {
	f := newFakeKeyring()
	f.block = make(chan struct{})
	s := openFake(t, f, time.Minute)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Set(canceled, "k", []byte("v")); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUnavailable) {
		t.Errorf("已取消的 ctx: %v", err)
	}

	short, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	_, err := s.Get(short, "k")
	f.awaitEntered(t, 1)
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrUnavailable) {
		t.Errorf("调用方的截止时间: %v", err)
	}

	mid, cancel3 := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel3)
	if err := s.Delete(mid, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("调用中途取消: %v", err)
	}
	f.awaitEntered(t, 1)
}

// 后端的任何非 NotFound 失败都归为 ErrUnavailable；错误文本带底层原因但绝不含密钥值。
func TestKeyringBackendFailureIsUnavailable(t *testing.T) {
	f := newFakeKeyring()
	f.opErr = errors.New("D-Bus 连接被拒绝")
	s := openFake(t, f, time.Minute)
	ctx := context.Background()

	err := s.Set(ctx, "k", []byte(sentinelValue))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Set: %v", err)
	}
	if !strings.Contains(err.Error(), "D-Bus 连接被拒绝") {
		t.Errorf("错误应带底层原因：%v", err)
	}
	if strings.Contains(err.Error(), sentinelValue) {
		t.Errorf("错误文本泄漏了密钥值：%v", err)
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Get: %v", err)
	}
	if err := s.Delete(ctx, "k"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Delete: %v", err)
	}
}

// ErrCorrupted 与 ErrNotFound 原样透传，不被包成 ErrUnavailable。
func TestKeyringPassesThroughDiscriminableErrors(t *testing.T) {
	f := newFakeKeyring()
	f.opErr = fmt.Errorf("%w: 条目格式不对", ErrCorrupted)
	s := openFake(t, f, time.Minute)
	if _, err := s.Get(context.Background(), "k"); !errors.Is(err, ErrCorrupted) || errors.Is(err, ErrUnavailable) {
		t.Errorf("Get: %v", err)
	}
}

// 系统密钥库里不是本包写入的、超过统一上限的条目不会交给调用方。
func TestKeyringGetOversizedEntry(t *testing.T) {
	f := newFakeKeyring()
	f.getRaw, f.getRawSet = bytes.Repeat([]byte{'x'}, MaxValueSize+1), true
	s := openFake(t, f, time.Minute)
	v, err := s.Get(context.Background(), "k")
	if !errors.Is(err, ErrCorrupted) || v != nil {
		t.Errorf("Get = %d 字节, %v", len(v), err)
	}
}

// Set 交给后端的是调用方缓冲区的副本，并在后端返回后清零副本；调用方的缓冲区不受影响。
func TestKeyringSetUsesCopy(t *testing.T) {
	f := newFakeKeyring()
	s := openFake(t, f, time.Minute)
	val := []byte("keep-me")
	if err := s.Set(context.Background(), "k", val); err != nil {
		t.Fatal(err)
	}
	if string(val) != "keep-me" {
		t.Errorf("调用方的缓冲区被修改：%q", val)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if !bytes.Equal(f.seenSet, make([]byte, len(val))) {
		t.Errorf("后端返回后副本应被清零：%q", f.seenSet)
	}
}

func TestKeyringOpenFailures(t *testing.T) {
	ctx := context.Background()

	f := newFakeKeyring()
	f.probeErr = errors.New("没有会话总线")
	_, err := openKeyring(ctx, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return f, nil }})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "没有会话总线") {
		t.Errorf("probe 失败: %v", err)
	}

	_, err = openKeyring(ctx, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return nil, errors.New("本平台没有") }})
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("newBackend 失败: %v", err)
	}

	// probe 卡住：Open 也在超时内返回 ErrUnavailable。
	hang := newFakeKeyring()
	hang.block = make(chan struct{})
	hb := &probeHangKeyring{fakeKeyring: hang, release: make(chan struct{})}
	t.Cleanup(func() { close(hb.release) })
	start := time.Now()
	_, err = openKeyring(ctx, keyringDeps{timeout: 100 * time.Millisecond, newBackend: func() (keyringBackend, error) { return hb, nil }})
	if !errors.Is(err, ErrUnavailable) || time.Since(start) > 10*time.Second {
		t.Errorf("probe 挂起: %v（%s）", err, time.Since(start))
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = openKeyring(canceled, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return newFakeKeyring(), nil }})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的 ctx: %v", err)
	}

	if _, err := openKeyring(ctx, keyringDeps{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("缺依赖: %v", err)
	}
}

type probeHangKeyring struct {
	*fakeKeyring
	release chan struct{}
}

func (p *probeHangKeyring) probe(context.Context) error {
	<-p.release
	return nil
}

func TestKeyringClose(t *testing.T) {
	f := newFakeKeyring()
	s := openFake(t, f, time.Minute)
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close 应幂等：%v", err)
	}
	if err := s.Set(ctx, "k", []byte("v")); !errors.Is(err, ErrClosed) {
		t.Errorf("Set: %v", err)
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Get: %v", err)
	}
	if err := s.Delete(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Delete: %v", err)
	}
	// Close 不删除系统密钥库里的条目。
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.data["k"]; !ok {
		t.Error("Close 不应删除条目")
	}
}

func TestKeyringConstants(t *testing.T) {
	if KeyringService != "DuoHelm" {
		t.Errorf("服务名必须固定为 DuoHelm：%q", KeyringService)
	}
	if DefaultKeyringTimeout != 5*time.Second {
		t.Errorf("默认超时必须是 5 秒：%s", DefaultKeyringTimeout)
	}
}
