package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stateLog 记录 OnStateChange 回调的调用序列（回调本身按状态变化顺序串行调用，这里仍加锁以便并发读取）。
type stateLog struct {
	mu  sync.Mutex
	seq []bool
}

func (l *stateLog) record(locked bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq = append(l.seq, locked)
}

func (l *stateLog) get() []bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]bool(nil), l.seq...)
}

const goodPass = "correct horse battery staple" // 与 newEnv 写入口令文件的内容一致（去掉换行）

func (e *env) newLocked(onChange func(bool)) *LockedStore {
	e.t.Helper()
	s, err := openLocked(LockedOptions{DataDir: e.dir, OnStateChange: onChange}, e.deps)
	if err != nil {
		e.t.Fatalf("openLocked: %v", err)
	}
	e.t.Cleanup(func() { _ = s.Close() })
	return s
}

// 锁定态：不读口令文件、不碰 secrets.enc，三个操作一律 ErrLocked（先于参数校验）。
func TestLockedStartRejectsEverything(t *testing.T) {
	e := newEnv(t)
	if err := os.Remove(e.passFile); err != nil { // 口令文件不存在也必须能以锁定态启动
		t.Fatal(err)
	}
	var lg stateLog
	s := e.newLocked(lg.record)
	ctx := context.Background()

	if b, locked := s.Status(); b != BackendFile || !locked {
		t.Fatalf("Status = %q, %v，期望 file, true", b, locked)
	}
	for _, id := range []string{"ok", "", "BAD ID"} { // 非法 id 也先得到 ErrLocked
		if err := s.Set(ctx, id, []byte("v")); !errors.Is(err, ErrLocked) {
			t.Errorf("Set(%q) = %v，期望 ErrLocked", id, err)
		}
		if v, err := s.Get(ctx, id); !errors.Is(err, ErrLocked) || v != nil {
			t.Errorf("Get(%q) = %q, %v，期望 nil, ErrLocked", id, v, err)
		}
		if err := s.Delete(ctx, id); !errors.Is(err, ErrLocked) {
			t.Errorf("Delete(%q) = %v，期望 ErrLocked", id, err)
		}
	}
	if _, err := os.Lstat(e.path()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("锁定态启动与访问不得创建 secrets.enc：%v", err)
	}
	if got := e.rec.calls.Load(); got != 0 {
		t.Errorf("锁定态不得运行 Argon2，实际 %d 次", got)
	}
	if seq := lg.get(); len(seq) != 0 {
		t.Errorf("启动本身不触发回调：%v", seq)
	}
	// 与哨兵错误的关系：ErrLocked 不是别的哨兵。
	for _, other := range []error{ErrBadPassphrase, ErrClosed, ErrUnavailable, ErrNotFound} {
		if errors.Is(ErrLocked, other) {
			t.Errorf("ErrLocked 不应匹配 %v", other)
		}
	}
}

func TestOpenLockedValidatesDataDir(t *testing.T) {
	e := newEnv(t)
	for name, dir := range map[string]string{
		"相对路径": "relative/dir",
		"不存在":  filepath.Join(e.dir, "missing"),
		"是文件":  e.passFile,
		"空串":   "",
	} {
		if s, err := OpenLocked(LockedOptions{DataDir: dir}); err == nil {
			_ = s.Close()
			t.Errorf("%s：期望错误", name)
		}
	}
	if _, err := OpenLocked(LockedOptions{DataDir: "relative"}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("相对路径应是 ErrInvalidArgument：%v", err)
	}
}

// 解锁成功：读写恢复，口令缓冲区被清零，回调收到 false；secrets.enc 与经口令文件打开的 Open 互通。
func TestUnlockRestoresReadWrite(t *testing.T) {
	e := newEnv(t)
	var lg stateLog
	s := e.newLocked(lg.record)
	ctx := context.Background()

	pass := []byte(goodPass)
	if err := s.Unlock(ctx, pass); err != nil {
		t.Fatalf("Unlock: %v", err)
	}
	if !allZero(pass) {
		t.Errorf("Unlock 返回后调用方的口令缓冲区应被清零：%q", pass)
	}
	if !allZero(e.rec.lastPass) {
		t.Errorf("传给 Argon2 的口令缓冲区应被清零：%q", e.rec.lastPass)
	}
	if _, locked := s.Status(); locked {
		t.Fatal("解锁后 Status 仍是锁定")
	}
	if err := s.Set(ctx, "api_key", []byte("v1")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got, err := s.Get(ctx, "api_key"); err != nil || string(got) != "v1" {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("解锁后缺失条目应是 ErrNotFound：%v", err)
	}
	if err := s.Delete(ctx, "api_key"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if err := s.Set(ctx, "kept", []byte("persisted")); err != nil {
		t.Fatal(err)
	}
	if seq := lg.get(); len(seq) != 1 || seq[0] {
		t.Errorf("回调序列 = %v，期望 [false]", seq)
	}
	// 同一份文件用口令文件路径打开，内容一致（两条路径口径相同）。
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	fs := e.mustOpen()
	if got, err := fs.Get(ctx, "kept"); err != nil || string(got) != "persisted" {
		t.Errorf("经口令文件重开：Get = %q, %v", got, err)
	}
}

// 错口令：ErrBadPassphrase，保持锁定，无回调，缓冲区同样被清零；之后正确口令仍可解锁。
func TestWrongPassphraseKeepsLocked(t *testing.T) {
	e := newEnv(t)
	seed := e.mustOpen()
	e.mustSet(seed, "k", "secret-value")
	_ = seed.Close()

	var lg stateLog
	s := e.newLocked(lg.record)
	ctx := context.Background()

	wrong := []byte(sentinelPass)
	err := s.Unlock(ctx, wrong)
	if !errors.Is(err, ErrBadPassphrase) {
		t.Fatalf("错口令应返回 ErrBadPassphrase：%v", err)
	}
	if strings.Contains(err.Error(), sentinelPass) {
		t.Errorf("错误信息含口令：%v", err)
	}
	if !allZero(wrong) {
		t.Errorf("错口令路径也必须清零缓冲区：%q", wrong)
	}
	if _, locked := s.Status(); !locked {
		t.Fatal("错口令后必须保持锁定")
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrLocked) {
		t.Errorf("错口令后 Get 应是 ErrLocked：%v", err)
	}
	if seq := lg.get(); len(seq) != 0 {
		t.Errorf("失败的解锁不得触发回调：%v", seq)
	}
	if err := s.Unlock(ctx, []byte(goodPass)); err != nil {
		t.Fatalf("正确口令应可解锁：%v", err)
	}
	if got, err := s.Get(ctx, "k"); err != nil || string(got) != "secret-value" {
		t.Errorf("解锁后 Get = %q, %v", got, err)
	}
}

// 重新锁回：派生密钥被清零，访问再次 ErrLocked，回调收到 true；重复 Lock 不再触发回调；再次解锁数据仍在。
func TestLockAgainAndReunlock(t *testing.T) {
	e := newEnv(t)
	var lg stateLog
	s := e.newLocked(lg.record)
	ctx := context.Background()

	if err := s.Lock(); err != nil { // 本来就锁着：无操作、无回调
		t.Fatal(err)
	}
	if err := s.Unlock(ctx, []byte(goodPass)); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	key := e.rec.lastKey
	if len(key) == 0 || allZero(key) {
		t.Fatalf("测试前提：派生密钥应非零 %x", key)
	}
	if err := s.Lock(); err != nil {
		t.Fatal(err)
	}
	if !allZero(key) {
		t.Error("Lock 必须清零内存中的派生密钥")
	}
	if _, locked := s.Status(); !locked {
		t.Fatal("Lock 后应锁定")
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrLocked) {
		t.Errorf("锁回后 Get 应是 ErrLocked：%v", err)
	}
	if err := s.Set(ctx, "k2", []byte("v")); !errors.Is(err, ErrLocked) {
		t.Errorf("锁回后 Set 应是 ErrLocked：%v", err)
	}
	if err := s.Lock(); err != nil {
		t.Fatal(err)
	}
	if err := s.Unlock(ctx, []byte(goodPass)); err != nil {
		t.Fatalf("再次解锁: %v", err)
	}
	if got, err := s.Get(ctx, "k"); err != nil || string(got) != "v" {
		t.Errorf("再次解锁后 Get = %q, %v", got, err)
	}
	if seq := lg.get(); fmt.Sprint(seq) != "[false true false]" {
		t.Errorf("回调序列 = %v，期望 [false true false]", seq)
	}
}

func TestUnlockInvalidAndAlreadyUnlocked(t *testing.T) {
	e := newEnv(t)
	var lg stateLog
	s := e.newLocked(lg.record)
	ctx := context.Background()

	if err := s.Unlock(ctx, nil); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("nil 口令：%v", err)
	}
	if err := s.Unlock(ctx, []byte{}); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("空口令：%v", err)
	}
	big := bytes.Repeat([]byte("x"), MaxPassphraseSize+1)
	if err := s.Unlock(ctx, big); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("超长口令：%v", err)
	}
	if !allZero(big) {
		t.Error("被拒绝的超长口令也应清零")
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	p := []byte(goodPass)
	if err := s.Unlock(cctx, p); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的 ctx：%v", err)
	}
	if !allZero(p) {
		t.Error("ctx 已取消时也应清零口令")
	}
	if got := e.rec.calls.Load(); got != 0 {
		t.Errorf("参数非法 / ctx 取消不得运行 Argon2，实际 %d 次", got)
	}
	if err := s.Unlock(ctx, make([]byte, 0, 4)); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("零长度切片：%v", err)
	}
	if _, locked := s.Status(); !locked {
		t.Fatal("非法调用不得改变锁态")
	}

	if err := s.Unlock(ctx, []byte(goodPass)); err != nil {
		t.Fatal(err)
	}
	again := []byte(goodPass)
	if err := s.Unlock(ctx, again); !errors.Is(err, ErrAlreadyUnlocked) {
		t.Errorf("已解锁再解锁：%v", err)
	}
	if !allZero(again) {
		t.Error("ErrAlreadyUnlocked 路径也应清零")
	}
	if seq := lg.get(); len(seq) != 1 {
		t.Errorf("回调序列 = %v，期望只有一次解锁", seq)
	}
}

// secrets.enc 损坏 / 被篡改：Unlock 返回 ErrCorrupted，保持锁定，且不覆盖文件。
func TestUnlockCorruptedFileStaysLocked(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(e.path(), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := e.newLocked(nil)
	if err := s.Unlock(context.Background(), []byte(goodPass)); !errors.Is(err, ErrCorrupted) {
		t.Fatalf("期望 ErrCorrupted：%v", err)
	}
	if _, locked := s.Status(); !locked {
		t.Fatal("损坏文件解锁失败后必须保持锁定")
	}
	if got := e.readRaw(); string(got) != "not json" {
		t.Errorf("损坏的文件不得被覆盖：%q", got)
	}
}

// Close：之后一切 ErrClosed，不触发回调，派生密钥被清零；Close 幂等；已关闭的 Lock / Unlock 返回 ErrClosed。
func TestLockedStoreClose(t *testing.T) {
	e := newEnv(t)
	var lg stateLog
	s := e.newLocked(lg.record)
	ctx := context.Background()
	if err := s.Unlock(ctx, []byte(goodPass)); err != nil {
		t.Fatal(err)
	}
	key := e.rec.lastKey
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if !allZero(key) {
		t.Error("Close 必须清零派生密钥")
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Get：%v", err)
	}
	if err := s.Set(ctx, "k", nil); !errors.Is(err, ErrClosed) {
		t.Errorf("Set：%v", err)
	}
	if err := s.Delete(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Delete：%v", err)
	}
	p := []byte(goodPass)
	if err := s.Unlock(ctx, p); !errors.Is(err, ErrClosed) {
		t.Errorf("Unlock：%v", err)
	}
	if !allZero(p) {
		t.Error("ErrClosed 路径也应清零口令")
	}
	if err := s.Lock(); !errors.Is(err, ErrClosed) {
		t.Errorf("Lock：%v", err)
	}
	if _, locked := s.Status(); !locked {
		t.Error("已关闭按锁定报告")
	}
	if seq := lg.get(); len(seq) != 1 {
		t.Errorf("Close 不触发回调，序列 = %v", seq)
	}
}

// Argon2 期间（Unlock 进行中）：Status / Get / Lock 不被拖住（没有持锁做慢计算）；并发的第二个 Unlock 排队，
// 前一个成功后得到 ErrAlreadyUnlocked；期间 Close 会让进行中的 Unlock 返回 ErrClosed 且不留下已解锁的内部存储。
func TestUnlockDoesNotHoldLockDuringKDF(t *testing.T) {
	e := newEnv(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	deps := e.deps
	deps.derive = func(pass, salt []byte, p kdfParams) []byte {
		once.Do(func() { close(entered) })
		<-release
		return deriveKey(pass, salt, p)
	}
	var lg stateLog
	s, err := openLocked(LockedOptions{DataDir: e.dir, OnStateChange: lg.record}, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	var releaseOnce sync.Once
	releaseKDF := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseKDF) // 先于 Close 执行：测试失败时也不让 Unlock 永远卡在 Argon2 里
	ctx := context.Background()

	res := make(chan error, 2)
	go func() { res <- s.Unlock(ctx, []byte(goodPass)) }()
	<-entered
	second := make(chan error, 1)
	go func() { second <- s.Unlock(ctx, []byte(goodPass)) }()

	probe := make(chan error, 1)
	go func() {
		if _, locked := s.Status(); !locked {
			probe <- errors.New("Argon2 期间 Status 应仍是锁定")
			return
		}
		if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrLocked) {
			probe <- fmt.Errorf("Argon2 期间 Get = %v，期望 ErrLocked", err)
			return
		}
		probe <- s.Lock() // 已锁定：立即返回
	}()
	select {
	case err := <-probe:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Argon2 期间 Status / Get / Lock 被阻塞：Unlock 不应持锁做慢计算")
	}
	releaseKDF()
	if err := <-res; err != nil {
		t.Fatalf("第一个 Unlock: %v", err)
	}
	if err := <-second; !errors.Is(err, ErrAlreadyUnlocked) {
		t.Errorf("第二个 Unlock = %v，期望 ErrAlreadyUnlocked", err)
	}
	if seq := lg.get(); fmt.Sprint(seq) != "[false]" {
		t.Errorf("回调序列 = %v，期望 [false]", seq)
	}
}

func TestCloseDuringUnlockDiscardsResult(t *testing.T) {
	e := newEnv(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	deps := e.deps
	deps.derive = func(pass, salt []byte, p kdfParams) []byte {
		close(entered)
		<-release
		return deriveKey(pass, salt, p)
	}
	var lg stateLog
	s, err := openLocked(LockedOptions{DataDir: e.dir, OnStateChange: lg.record}, deps)
	if err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() { res <- s.Unlock(context.Background(), []byte(goodPass)) }()
	<-entered
	if err := s.Close(); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	if err := <-res; !errors.Is(err, ErrClosed) {
		t.Fatalf("Close 之后完成的 Unlock 应返回 ErrClosed：%v", err)
	}
	if _, err := s.Get(context.Background(), "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Get：%v", err)
	}
	if seq := lg.get(); len(seq) != 0 {
		t.Errorf("被丢弃的解锁不得触发回调：%v", seq)
	}
}

// 回调里可以读 Status（不持内部状态锁），且回调看到的状态与参数一致。
func TestCallbackMayCallStatus(t *testing.T) {
	e := newEnv(t)
	var s *LockedStore
	var bad []string
	var mu sync.Mutex
	s = e.newLocked(func(locked bool) {
		if _, now := s.Status(); now != locked {
			mu.Lock()
			bad = append(bad, fmt.Sprintf("回调参数 %v，Status %v", locked, now))
			mu.Unlock()
		}
	})
	if err := s.Unlock(context.Background(), []byte(goodPass)); err != nil {
		t.Fatal(err)
	}
	if err := s.Lock(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bad) != 0 {
		t.Error(bad)
	}
}

// 并发：多个 goroutine 同时解锁（含错口令）、读写、锁回。-race 下不得有数据竞争；
// 回调序列必须严格交替（false/true 交替、首个是 false），且最后一个回调与最终 Status 一致；
// 读写只会得到成功、ErrLocked 之一，绝不是 ErrClosed 或损坏。
func TestConcurrentUnlockLockAndUse(t *testing.T) {
	e := newEnv(t)
	// 先用正确口令创建 secrets.enc：openFileWithPass 在库不存在时会以首个提交的口令建库，
	// 不预建的话抢先的错口令 goroutine 会把错口令建成库口令，正确口令反而收到 ErrBadPassphrase。
	seed := e.mustOpen()
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	deps := e.deps
	deps.derive = deriveKey // 不用带共享记录字段的包装（并发写会触发竞争）
	var lg stateLog
	s, err := openLocked(LockedOptions{DataDir: e.dir, OnStateChange: lg.record}, deps)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	ctx := context.Background()

	var wg sync.WaitGroup
	const rounds = 15
	okErr := func(err error, allowed ...error) bool {
		if err == nil {
			return true
		}
		for _, a := range allowed {
			if errors.Is(err, a) {
				return true
			}
		}
		return false
	}
	for i := range 4 { // 解锁者：一半用错口令
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range rounds {
				p := []byte(goodPass)
				want := []error{ErrAlreadyUnlocked}
				wrong := i%2 == 1
				if wrong {
					p = []byte(sentinelPass)
					want = []error{ErrBadPassphrase, ErrAlreadyUnlocked}
				}
				err := s.Unlock(ctx, p)
				if wrong && err == nil {
					t.Errorf("Unlock(%d): 错口令不得解锁成功", i)
					return
				}
				if !okErr(err, want...) {
					t.Errorf("Unlock(%d): %v", i, err)
					return
				}
			}
		}()
	}
	for i := range 4 { // 读写者
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("k%d", i)
			for j := range rounds * 4 {
				v := fmt.Sprintf("v%d", j)
				if err := s.Set(ctx, id, []byte(v)); !okErr(err, ErrLocked) {
					t.Errorf("Set: %v", err)
					return
				}
				if got, err := s.Get(ctx, id); !okErr(err, ErrLocked, ErrNotFound) {
					t.Errorf("Get: %v", err)
					return
				} else if err == nil && !strings.HasPrefix(string(got), "v") {
					t.Errorf("Get 读到异常值 %q", got)
					return
				}
				_, _ = s.Status()
			}
		}()
	}
	wg.Add(1)
	go func() { // 锁回者
		defer wg.Done()
		for range rounds {
			if err := s.Lock(); err != nil {
				t.Errorf("Lock: %v", err)
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	wg.Wait()

	seq := lg.get()
	if len(seq) == 0 {
		t.Fatal("没有任何解锁成功，测试前提不成立")
	}
	for i, locked := range seq {
		if want := i%2 == 1; locked != want { // false, true, false, true, ...
			t.Fatalf("回调序列必须严格交替且从解锁开始：%v", seq)
		}
	}
	_, now := s.Status()
	if last := seq[len(seq)-1]; last != now {
		t.Errorf("最后一次回调 locked=%v 与最终 Status locked=%v 不一致", last, now)
	}
}

// 错误文本（含解锁失败的各条路径）不含口令；口令不会被写进 secrets.enc。
func TestLockedNeverLeaksPassphrase(t *testing.T) {
	e := newEnv(t)
	s := e.newLocked(nil)
	ctx := context.Background()
	var errs []error
	errs = append(errs, s.Unlock(ctx, []byte(sentinelPass))) // 创建路径会成功……
	if _, locked := s.Status(); locked {
		t.Fatal("首次 Unlock 应创建并解锁")
	}
	errs = append(errs, s.Unlock(ctx, []byte(sentinelPass))) // ErrAlreadyUnlocked
	_ = s.Lock()
	errs = append(errs, s.Unlock(ctx, []byte(sentinelPass+"-x"))) // 错口令
	_ = s.Close()
	errs = append(errs, s.Unlock(ctx, []byte(sentinelPass))) // ErrClosed
	for _, err := range errs {
		if err != nil && strings.Contains(err.Error(), sentinelPass) {
			t.Errorf("错误信息含口令：%v", err)
		}
	}
	if bytes.Contains(e.readRaw(), []byte(sentinelPass)) {
		t.Error("secrets.enc 含口令明文")
	}
}

func TestReadPassphrase(t *testing.T) {
	got, err := ReadPassphrase(strings.NewReader("pass\nword\n"))
	if err != nil || string(got) != "pass\nword\n" {
		t.Errorf("应原样读取、不去换行：%q, %v", got, err)
	}
	if len(got) != cap(got) {
		t.Errorf("返回切片的容量不得暴露缓冲区尾部：len=%d cap=%d", len(got), cap(got))
	}
	if _, err := ReadPassphrase(strings.NewReader("")); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("空口令：%v", err)
	}
	exact := strings.Repeat("a", MaxPassphraseSize)
	if got, err := ReadPassphrase(strings.NewReader(exact)); err != nil || len(got) != MaxPassphraseSize {
		t.Errorf("恰好上限应通过：%d, %v", len(got), err)
	}
	if _, err := ReadPassphrase(strings.NewReader(exact + "a")); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("超过上限：%v", err)
	}
	boom := errors.New("boom")
	if _, err := ReadPassphrase(errReader{boom}); !errors.Is(err, boom) {
		t.Errorf("读取失败应带原因：%v", err)
	}
}

// 非标准 Reader 可能在报错前往缓冲区 n 之后写入数据；失败路径必须整块清零，而不只是 buf[:n]。
func TestReadPassphraseZeroesWholeBufferOnError(t *testing.T) {
	r := &overwriteReader{err: errors.New("boom")}
	if _, err := ReadPassphrase(r); !errors.Is(err, r.err) {
		t.Fatalf("读取失败应带原因：%v", err)
	}
	if r.buf == nil {
		t.Fatal("读取器没有收到缓冲区")
	}
	for i, b := range r.buf {
		if b != 0 {
			t.Fatalf("失败后缓冲区下标 %d 仍残留 %#x", i, b)
		}
	}
}

// overwriteReader 保留收到的缓冲区，往 n 之外写入数据后只报告读了 3 字节并返回错误。
type overwriteReader struct {
	err error
	buf []byte
}

func (r *overwriteReader) Read(p []byte) (int, error) {
	r.buf = p
	copy(p, "abc")
	copy(p[10:], "TAILSECRET")
	return 3, r.err
}

type errReader struct{ err error }

func (r errReader) Read(p []byte) (int, error) {
	copy(p, "partial")
	return 7, r.err
}

// 回调与状态变化同序：Lock 的回调还没返回时，另一个 Unlock 即使 Argon2 已算完也不能抢先完成（否则下游会先收到
// “解锁”再收到“锁回”，最终事件与真实状态相反）。
func TestCallbackOrderFollowsStateChanges(t *testing.T) {
	e := newEnv(t)
	inLockCb := make(chan struct{})
	proceed := make(chan struct{})
	var releaseOnce sync.Once
	releaseCb := func() { releaseOnce.Do(func() { close(proceed) }) }
	var lg stateLog
	s := e.newLocked(func(locked bool) {
		lg.record(locked)
		if locked {
			close(inLockCb)
			<-proceed
		}
	})
	t.Cleanup(releaseCb)
	ctx := context.Background()
	if err := s.Unlock(ctx, []byte(goodPass)); err != nil {
		t.Fatal(err)
	}
	lockDone := make(chan error, 1)
	go func() { lockDone <- s.Lock() }()
	<-inLockCb // Lock 的回调正在执行（状态已是锁定）

	unlockDone := make(chan error, 1)
	go func() { unlockDone <- s.Unlock(ctx, []byte(goodPass)) }()
	select {
	case err := <-unlockDone:
		t.Fatalf("Lock 的回调未返回时 Unlock 不得完成（err=%v）", err)
	case <-time.After(300 * time.Millisecond):
	}
	releaseCb()
	if err := <-lockDone; err != nil {
		t.Fatal(err)
	}
	if err := <-unlockDone; err != nil {
		t.Fatal(err)
	}
	if seq := lg.get(); fmt.Sprint(seq) != "[false true false]" {
		t.Errorf("回调序列 = %v，期望 [false true false]", seq)
	}
}
