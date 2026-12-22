package daemonctl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// newEnv 建立沙箱与数据目录，让 helper 模式生效，并保证测试结束前所有 helper 都已退出。
func newEnv(t *testing.T) (dir string) {
	t.Helper()
	sb := testsandbox.New(t)
	dir = filepath.Join(sb.Root, "data")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	helperEnvSet(t)
	stopHelpersOnCleanup(t, dir)
	return dir
}

// testOptions 返回以测试二进制充当 daemon 的 Options；等待期限放宽以容忍慢速 CI，探测超时保持较短。
func testOptions(t *testing.T, dir string, daemonArgs ...string) Options {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return Options{
		DataDir: dir, DaemonBin: exe, DaemonArgs: daemonArgs,
		ProbeTimeout: 3 * time.Second, ReadyTimeout: 30 * time.Second, PollInterval: 20 * time.Millisecond,
		Logger:   slog.New(slog.DiscardHandler),
		onLaunch: registryFor(dir).add,
	}
}

// startedCount 返回本数据目录里 Ensure 已成功拉起的子进程数。它数父进程侧的 onLaunch 登记（Ensure 返回前同步完成），
// 而不是数子进程自己写的启动标记：标记由子进程在运行时异步写入，慢速 CI（如 -race）里一个子进程可能在另一个子进程
// 已发布状态、两个 Ensure 都返回之后才写标记，按标记计数会把“已拉起”误判为“没拉起”，也会让“不应拉起”的断言假通过。
func startedCount(dir string) int { return len(registryFor(dir).snapshot()) }

// 复用：内核已在运行且 GetStatus 成功，不拉起任何进程；请求带 Token 与 DuoHelm-Client: desktop。
func TestEnsureReusesRunningKernel(t *testing.T) {
	dir := newEnv(t)
	fk := startFakeKernel(t, "ok")
	want := writeState(t, dir, fk.addr, testToken, os.Getpid())

	opts := testOptions(t, dir)
	opts.DaemonBin = "" // 复用路径不需要可执行文件
	res, err := Ensure(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Reused {
		t.Errorf("Outcome = %v，期望 Reused", res.Outcome)
	}
	if res.State.Addr != want.Addr || res.State.Token != want.Token || res.DataDir != dir {
		t.Errorf("Result 与状态文件不一致: %v dir=%q", res.State, res.DataDir)
	}
	if n := startedCount(dir); n != 0 {
		t.Errorf("复用时不应拉起进程，实际 %d 个", n)
	}
	reqs := fk.requests()
	if len(reqs) != 1 {
		t.Fatalf("GetStatus 请求数 = %d，期望 1", len(reqs))
	}
	if got := reqs[0].Get("Authorization"); got != "Bearer "+testToken {
		t.Errorf("Authorization 头不对（长度 %d）", len(got))
	}
	if got := reqs[0].Get("DuoHelm-Client"); got != "desktop" {
		t.Errorf("DuoHelm-Client = %q，期望 desktop", got)
	}
	if s := fmt.Sprintf("%v %+v %#v", res.State, res, res); strings.Contains(s, testToken) {
		t.Error("Result 的格式化输出泄露了 Token")
	}
}

// 没有状态文件：拉起真实的子进程并等到就绪；再次 Ensure 复用它而不是再拉起。
func TestEnsureStartsKernelWhenAbsentThenReuses(t *testing.T) {
	dir := newEnv(t)
	opts := testOptions(t, dir, "--helper-mode=serve")

	res, err := Ensure(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Started {
		t.Fatalf("Outcome = %v，期望 Started", res.Outcome)
	}
	if res.State.PID == os.Getpid() || res.State.PID <= 0 {
		t.Errorf("内核 PID = %d，应是拉起的子进程", res.State.PID)
	}
	if n := startedCount(dir); n != 1 {
		t.Errorf("拉起的进程数 = %d，期望 1", n)
	}

	res2, err := Ensure(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res2.Outcome != Reused || res2.State.PID != res.State.PID {
		t.Errorf("第二次 Ensure = %v pid=%d，期望复用 pid=%d", res2.Outcome, res2.State.PID, res.State.PID)
	}
	if n := startedCount(dir); n != 1 {
		t.Errorf("复用后拉起的进程数 = %d，期望仍为 1", n)
	}
}

// 残留：状态文件有效但对应内核已退出（连接被拒绝）——重新拉起，并覆盖残留文件。
func TestEnsureRelaunchesAfterStaleState(t *testing.T) {
	dir := newEnv(t)
	stale := writeState(t, dir, closedAddr(t), testToken, 4242)

	res, err := Ensure(context.Background(), testOptions(t, dir, "--helper-mode=serve"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Started {
		t.Fatalf("Outcome = %v，期望 Started", res.Outcome)
	}
	if res.State.Addr == stale.Addr || res.State.PID == stale.PID {
		t.Errorf("结果仍是残留状态: %v", res.State)
	}
	if n := startedCount(dir); n != 1 {
		t.Errorf("拉起的进程数 = %d，期望 1", n)
	}
}

// 状态未知：内核在监听但探测得不到明确的“成功”或“被拒绝”——绝不拉起第二个实例，状态文件原样保留。
func TestEnsureRefusesWhenStatusUnknown(t *testing.T) {
	for _, mode := range []string{"hang", "http500", "http503", "unauth", "garbage200"} {
		t.Run(mode, func(t *testing.T) {
			dir := newEnv(t)
			fk := startFakeKernel(t, mode)
			writeState(t, dir, fk.addr, testToken, os.Getpid())
			before, err := os.ReadFile(apistate.Path(dir))
			if err != nil {
				t.Fatal(err)
			}

			opts := testOptions(t, dir, "--helper-mode=serve")
			opts.ProbeTimeout = 300 * time.Millisecond
			_, err = Ensure(context.Background(), opts)
			if !errors.Is(err, ErrStateUnknown) {
				t.Fatalf("err = %v，期望 ErrStateUnknown", err)
			}
			if strings.Contains(err.Error(), testToken) {
				t.Error("错误信息泄露了 Token")
			}
			if n := startedCount(dir); n != 0 {
				t.Errorf("状态未知时拉起了 %d 个进程", n)
			}
			after, err := os.ReadFile(apistate.Path(dir))
			if err != nil || !bytes.Equal(before, after) {
				t.Errorf("状态文件应原样保留: err=%v", err)
			}
			if m := markerNames(dir, "api.json.corrupt-"); len(m) != 0 {
				t.Errorf("状态未知时不应备份状态文件: %v", m)
			}
		})
	}
}

// 上下文已取消时探测失败属于“状态未知”：返回上下文错误，不能当成“没有内核”而去拉起进程。
func TestEnsureCanceledContextDoesNotLaunch(t *testing.T) {
	dir := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Ensure(ctx, testOptions(t, dir, "--helper-mode=serve"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v，期望 context.Canceled", err)
	}
	if n := startedCount(dir); n != 0 {
		t.Errorf("上下文已取消时拉起了 %d 个进程", n)
	}
}

// 损坏：状态文件无效——先备份为 api.json.corrupt-<时间戳>（内容原样保留），再拉起。
func TestEnsureBacksUpInvalidStateAndRelaunches(t *testing.T) {
	dir := newEnv(t)
	garbage := []byte("{这不是合法的状态文件")
	if err := os.WriteFile(apistate.Path(dir), garbage, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := apistate.Read(dir); !errors.Is(err, apistate.ErrInvalid) {
		t.Fatalf("前提不成立：夹具应使 apistate.Read 返回 ErrInvalid，实际 %v", err)
	}

	res, err := Ensure(context.Background(), testOptions(t, dir, "--helper-mode=serve"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Started {
		t.Errorf("Outcome = %v，期望 Started", res.Outcome)
	}
	backups := markerNames(dir, "api.json.corrupt-")
	if len(backups) != 1 {
		t.Fatalf("备份文件 = %v，期望恰好 1 个", backups)
	}
	got, err := os.ReadFile(filepath.Join(dir, backups[0]))
	if err != nil || !bytes.Equal(got, garbage) {
		t.Errorf("备份内容应与原文件一致: err=%v got=%q", err, got)
	}
	if _, err := apistate.Read(dir); err != nil {
		t.Errorf("拉起后的状态文件应有效: %v", err)
	}
}

// 并发：两次 Ensure 都先看到“没有内核”，都拉起了进程；数据目录锁让只有一个存活，另一个 Ensure 最终复用存活者。
func TestEnsureConcurrentLaunchesLeaveOneDaemon(t *testing.T) {
	dir := newEnv(t)

	// 两个 Ensure 都在“确认没有内核”之后、拉起之前汇合，保证真的发生了并发拉起而不是一前一后。
	var arrived sync.WaitGroup
	arrived.Add(2)
	release := make(chan struct{})
	go func() { arrived.Wait(); close(release) }()
	hook := func() {
		arrived.Done()
		select {
		case <-release:
		case <-time.After(20 * time.Second):
		}
	}

	type outcome struct {
		res Result
		err error
	}
	results := make(chan outcome, 2)
	for range 2 {
		opts := testOptions(t, dir, "--helper-mode=serve")
		opts.beforeLaunch = hook
		go func() {
			res, err := Ensure(context.Background(), opts)
			results <- outcome{res, err}
		}()
	}
	var started, reused int
	var pids []int
	for range 2 {
		r := <-results
		if r.err != nil {
			t.Fatalf("Ensure: %v", r.err)
		}
		pids = append(pids, r.res.State.PID)
		switch r.res.Outcome {
		case Started:
			started++
		case Reused:
			reused++
		}
	}
	if started != 1 || reused != 1 {
		t.Errorf("Started=%d Reused=%d，期望各 1", started, reused)
	}
	if pids[0] != pids[1] {
		t.Errorf("两次 Ensure 返回的内核 PID 不同: %v", pids)
	}
	if n := startedCount(dir); n != 2 {
		t.Errorf("拉起的进程数 = %d，期望 2（证明确实并发拉起）", n)
	}
	if alive := aliveHelperPIDs(dir); len(alive) != 1 || alive[0] != pids[0] {
		t.Errorf("存活的 daemon = %v，期望只有 %d", alive, pids[0])
	}
}

// 拉起后一直没有写状态文件：期限到了返回 ErrNotReady，说明里不含 Token；子进程不被杀（由测试清理停止它）。
func TestEnsureReportsNotReadyWhenDaemonNeverPublishes(t *testing.T) {
	dir := newEnv(t)
	opts := testOptions(t, dir, "--helper-mode=hold")
	opts.ReadyTimeout = 500 * time.Millisecond
	_, err := Ensure(context.Background(), opts)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v，期望 ErrNotReady", err)
	}
	if n := startedCount(dir); n != 1 {
		t.Errorf("拉起的进程数 = %d，期望 1", n)
	}
}

// 子进程拉起后立刻失败退出：同样 ErrNotReady，并在说明里带上子进程已退出的信息。
func TestEnsureReportsChildExit(t *testing.T) {
	dir := newEnv(t)
	opts := testOptions(t, dir, "--helper-mode=exit1")
	opts.ReadyTimeout = 1500 * time.Millisecond
	_, err := Ensure(context.Background(), opts)
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v，期望 ErrNotReady", err)
	}
	if !strings.Contains(err.Error(), "已退出") {
		t.Errorf("错误信息应说明子进程已退出: %v", err)
	}
}

// 子进程因自身原因失败退出、又没有别的内核：不等到期限，立即返回 ErrNotReady 并带上退出信息。
func TestEnsureFailsFastWhenChildExits(t *testing.T) {
	dir := newEnv(t)
	opts := testOptions(t, dir, "--helper-mode=exit1")
	opts.ReadyTimeout = time.Minute
	begin := time.Now()
	_, err := Ensure(context.Background(), opts)
	if elapsed := time.Since(begin); elapsed > opts.ReadyTimeout/2 {
		t.Errorf("子进程早已退出，Ensure 却等了 %s（期限 %s）", elapsed, opts.ReadyTimeout)
	}
	if !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v，期望 ErrNotReady", err)
	}
	if !strings.Contains(err.Error(), "已退出: exit status 1") {
		t.Errorf("错误信息应含子进程的退出信息: %v", err)
	}
}

// 子进程以“数据目录被占用”退出：持锁的实例可能还没写出状态文件，必须继续等它就绪并复用，不能提前报错。
func TestEnsureWaitsForLockHolderAfterChildLosesLock(t *testing.T) {
	dir := newEnv(t)
	if err := touch(filepath.Join(dir, lockFile)); err != nil { // 别的实例已持锁，但还没就绪
		t.Fatal(err)
	}
	fk := startFakeKernel(t, "ok")
	opts := testOptions(t, dir, "--helper-mode=serve")
	register := opts.onLaunch
	published := make(chan error, 1)
	opts.onLaunch = func(pid int, done <-chan struct{}) {
		register(pid, done)
		go func() {
			<-done
			time.Sleep(20 * opts.PollInterval) // 落败者退出后，持锁者又过了若干个轮询间隔才就绪
			published <- apistate.Write(dir, apistate.State{Addr: fk.addr, Token: testToken, PID: os.Getpid(), StartedAtNs: time.Now().UnixNano()})
		}()
	}
	res, err := Ensure(context.Background(), opts)
	if perr := <-published; perr != nil {
		t.Fatal(perr)
	}
	if err != nil {
		t.Fatalf("应等到持锁的实例就绪: %v", err)
	}
	if res.Outcome != Reused || res.State.Addr != fk.addr {
		t.Errorf("res = %v，期望复用 %s", res, fk.addr)
	}
}

// 子进程失败退出、但此刻已有别的内核就绪：退出后的复核探测应复用它。轮询间隔远大于期限，只有复核探测能看到它。
func TestEnsureReprobesWhenChildExits(t *testing.T) {
	dir := newEnv(t)
	fk := startFakeKernel(t, "ok")
	opts := testOptions(t, dir, "--helper-mode=handoff", "--handoff-addr="+fk.addr)
	opts.PollInterval = time.Hour
	res, err := Ensure(context.Background(), opts)
	if err != nil {
		t.Fatalf("复核探测应复用已就绪的内核: %v", err)
	}
	if res.Outcome != Reused || res.State.Addr != fk.addr {
		t.Errorf("res = %v，期望复用 %s", res, fk.addr)
	}
}

// 等待就绪期间上下文被取消：返回上下文错误而不是 ErrNotReady，子进程不被杀。
func TestEnsureCancelWhileWaiting(t *testing.T) {
	dir := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	opts := testOptions(t, dir, "--helper-mode=hold")
	opts.beforeLaunch = func() { time.AfterFunc(300*time.Millisecond, cancel) }
	_, err := Ensure(ctx, opts)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v，期望 context.Canceled", err)
	}
}

func TestEnsureRejectsBadOptions(t *testing.T) {
	dir := newEnv(t)
	for name, mutate := range map[string]func(*Options){
		"DaemonArgs 含 --data-dir":   func(o *Options) { o.DaemonArgs = []string{"--data-dir", "x"} },
		"DaemonArgs 含 -data-dir=x":  func(o *Options) { o.DaemonArgs = []string{"-data-dir=x"} },
		"DaemonArgs 含 --data-dir=x": func(o *Options) { o.DaemonArgs = []string{"--plugins-dir", "p", "--data-dir=x"} },
		"空白数据目录":                    func(o *Options) { o.DataDir = "  " },
	} {
		t.Run(name, func(t *testing.T) {
			opts := testOptions(t, dir)
			mutate(&opts)
			opts.ReadyTimeout = time.Second // 参数校验应立即失败；若误入拉起流程，最多等 1 秒就会以 ErrNotReady 暴露
			_, err := Ensure(context.Background(), opts)
			if err == nil || errors.Is(err, ErrNotReady) {
				t.Errorf("err = %v，期望在拉起之前就拒绝非法参数", err)
			}
			if n := startedCount(dir); n != 0 {
				t.Errorf("参数非法时拉起了 %d 个进程", n)
			}
		})
	}

	t.Run("需要拉起但没有 DaemonBin", func(t *testing.T) {
		opts := testOptions(t, dir)
		opts.DaemonBin = ""
		if _, err := Ensure(context.Background(), opts); err == nil || errors.Is(err, ErrNotReady) {
			t.Errorf("err = %v，期望直接报告缺少 DaemonBin", err)
		}
	})
	t.Run("DaemonBin 不存在", func(t *testing.T) {
		opts := testOptions(t, dir)
		opts.DaemonBin = filepath.Join(dir, "不存在的程序")
		if _, err := Ensure(context.Background(), opts); err == nil || errors.Is(err, ErrNotReady) {
			t.Errorf("err = %v，期望拉起失败而不是等待超时", err)
		}
	})
}

// 脱离方案的回退：只有声明可回退的错误才换下一种方案，并记一条警告；其余错误直接失败，不尝试后面的方案。
func TestLaunchFallbackOnlyForDeclaredErrors(t *testing.T) {
	errDenied := errors.New("模拟 ERROR_ACCESS_DENIED")
	errOther := errors.New("别的错误")
	attrFirst := &syscall.SysProcAttr{}
	attrSecond := &syscall.SysProcAttr{}
	attempts := func() []detachAttempt {
		return []detachAttempt{
			{name: "第一种", attr: attrFirst, fallback: func(err error) bool { return errors.Is(err, errDenied) }},
			{name: "第二种", attr: attrSecond},
		}
	}

	t.Run("可回退的错误改用下一种并记警告", func(t *testing.T) {
		dir := newEnv(t)
		var logs bytes.Buffer
		opts := testOptions(t, dir, "--helper-mode=serve")
		opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
		opts.attempts = attempts()
		var used []*syscall.SysProcAttr
		opts.start = func(c *exec.Cmd) error {
			used = append(used, c.SysProcAttr)
			if len(used) == 1 {
				return &os.PathError{Op: "fork/exec", Path: c.Path, Err: errDenied}
			}
			return c.Start()
		}
		res, err := Ensure(context.Background(), opts)
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != Started {
			t.Errorf("Outcome = %v，期望 Started", res.Outcome)
		}
		if len(used) != 2 || used[0] != attrFirst || used[1] != attrSecond {
			t.Errorf("方案使用顺序不对: %v", used)
		}
		if !strings.Contains(logs.String(), "level=WARN") || !strings.Contains(logs.String(), "第一种") {
			t.Errorf("回退时应记一条警告，实际日志: %q", logs.String())
		}
	})

	t.Run("不可回退的错误直接失败", func(t *testing.T) {
		dir := newEnv(t)
		opts := testOptions(t, dir, "--helper-mode=serve")
		opts.attempts = attempts()
		calls := 0
		opts.start = func(*exec.Cmd) error { calls++; return errOther }
		_, err := Ensure(context.Background(), opts)
		if !errors.Is(err, errOther) {
			t.Fatalf("err = %v，期望包含底层错误", err)
		}
		if calls != 1 {
			t.Errorf("start 调用 %d 次，期望 1（不应尝试后面的方案）", calls)
		}
	})

	t.Run("最后一种方案失败不再回退", func(t *testing.T) {
		dir := newEnv(t)
		opts := testOptions(t, dir, "--helper-mode=serve")
		opts.attempts = []detachAttempt{{name: "唯一", attr: attrFirst, fallback: func(error) bool { return true }}}
		calls := 0
		opts.start = func(*exec.Cmd) error { calls++; return errDenied }
		if _, err := Ensure(context.Background(), opts); !errors.Is(err, errDenied) || calls != 1 {
			t.Fatalf("err = %v calls=%d，期望带原因失败且只调用一次", err, calls)
		}
	})
}

// 备份只处理仍然无效的文件：并发的另一个 Ensure 已拉起新内核时，有效的新文件不能被移走。
func TestBackupInvalidLeavesValidFileAlone(t *testing.T) {
	dir := newEnv(t)
	fk := startFakeKernel(t, "ok")
	st := writeState(t, dir, fk.addr, testToken, os.Getpid())

	moved, err := backupInvalid(context.Background(), dir, time.Now(), apistate.Read)
	if !errors.Is(err, errStateReplaced) || moved != "" {
		t.Fatalf("backupInvalid = %q, %v；有效文件不应被备份，且应报告已被替换", moved, err)
	}
	if got, err := apistate.Read(dir); err != nil || got.Token != st.Token {
		t.Errorf("有效状态文件应原样保留: %v", err)
	}
}

func TestBackupInvalidNeverOverwritesExistingBackup(t *testing.T) {
	dir := newEnv(t)
	now := time.Date(2026, 12, 13, 22, 0, 0, 0, time.UTC)
	first := []byte("第一份损坏内容")
	if err := os.WriteFile(apistate.Path(dir), first, 0o600); err != nil {
		t.Fatal(err)
	}
	p1, err := backupInvalid(context.Background(), dir, now, apistate.Read)
	if err != nil || p1 == "" {
		t.Fatalf("第一次备份: %q %v", p1, err)
	}
	second := []byte("第二份损坏内容")
	if err := os.WriteFile(apistate.Path(dir), second, 0o600); err != nil {
		t.Fatal(err)
	}
	p2, err := backupInvalid(context.Background(), dir, now, apistate.Read) // 同一时刻：文件名冲突
	if err != nil || p2 == "" || p2 == p1 {
		t.Fatalf("第二次备份: %q %v（第一次 %q）", p2, err, p1)
	}
	for p, want := range map[string][]byte{p1: first, p2: second} {
		if got, err := os.ReadFile(p); err != nil || !bytes.Equal(got, want) {
			t.Errorf("备份 %s 内容被覆盖或丢失: %v %q", filepath.Base(p), err, got)
		}
	}
	if !strings.HasPrefix(filepath.Base(p1), "api.json.corrupt-") {
		t.Errorf("备份文件名 = %q", filepath.Base(p1))
	}
	// 文件不存在：什么都不做。
	if p, err := backupInvalid(context.Background(), dir, now, apistate.Read); p != "" || err != nil {
		t.Errorf("没有状态文件时 backupInvalid = %q, %v，期望空与 nil", p, err)
	}
}

// 判定无效之后、备份之前，并发的另一个 Ensure 已换上有效状态文件：重新探测并复用，不再拉起一个注定抢不到锁的进程。
func TestEnsureReusesWhenInvalidStateReplacedBeforeBackup(t *testing.T) {
	dir := newEnv(t)
	fk := startFakeKernel(t, "ok")
	if err := os.WriteFile(apistate.Path(dir), []byte("{这不是合法的状态文件"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := testOptions(t, dir, "--helper-mode=serve")
	want := apistate.State{}
	launches := 0
	opts.start = func(c *exec.Cmd) error { launches++; return c.Start() }
	opts.beforeBackup = func() {
		if err := os.Remove(apistate.Path(dir)); err != nil {
			t.Error(err)
		}
		want = writeState(t, dir, fk.addr, testToken, os.Getpid())
	}
	res, err := Ensure(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if res.Outcome != Reused || res.State.StartedAtNs != want.StartedAtNs {
		t.Errorf("Outcome = %v State=%v，期望复用被换上的有效内核", res.Outcome, res.State)
	}
	if launches != 0 {
		t.Errorf("start 调用 %d 次，期望 0（已有有效内核时不得拉起）", launches) // 不查 helper 标记文件：被误拉起的进程可能还没来得及写
	}
	if n := len(markerNames(dir, "api.json.corrupt-")); n != 0 {
		t.Errorf("有效的新状态文件不应被备份，备份数 = %d", n)
	}
}

// 备份前复核读取状态文件遇到“既不是不存在、也不是无效”的错误（I/O、权限）：状态未知，拒绝拉起。
func TestEnsureRefusesWhenRecheckReadFails(t *testing.T) {
	dir := newEnv(t)
	if err := os.WriteFile(apistate.Path(dir), []byte("{这不是合法的状态文件"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := testOptions(t, dir, "--helper-mode=serve")
	errIO := errors.New("模拟 I/O 错误")
	opts.readState = func(string) (apistate.State, error) { return apistate.State{}, errIO }
	_, err := Ensure(context.Background(), opts)
	if !errors.Is(err, ErrStateUnknown) || !errors.Is(err, errIO) {
		t.Fatalf("err = %v，期望 ErrStateUnknown 且带底层原因", err)
	}
	if n := startedCount(dir); n != 0 {
		t.Errorf("拉起的进程数 = %d，期望 0", n)
	}
	if n := len(markerNames(dir, "api.json.corrupt-")); n != 0 {
		t.Errorf("状态未知时不得备份，备份数 = %d", n)
	}
}

// onLaunch 对每个成功拉起的子进程调用一次，done 在子进程退出并被回收后才关闭；清理据此等待，不依赖 helper 写的标记文件。
func TestLaunchReportsChildToOnLaunch(t *testing.T) {
	dir := newEnv(t)
	opts := testOptions(t, dir, "--helper-mode=hold")
	opts.ReadyTimeout = 200 * time.Millisecond
	var (
		mu    sync.Mutex
		pids  []int
		dones []<-chan struct{}
	)
	opts.onLaunch = func(pid int, done <-chan struct{}) {
		mu.Lock()
		defer mu.Unlock()
		pids, dones = append(pids, pid), append(dones, done)
		registryFor(dir).add(pid, done) // 仍交给清理等待
	}
	if _, err := Ensure(context.Background(), opts); !errors.Is(err, ErrNotReady) {
		t.Fatalf("err = %v，期望 ErrNotReady", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(pids) != 1 || pids[0] <= 0 {
		t.Fatalf("onLaunch 调用 %v，期望恰好一次且 pid 有效", pids)
	}
	select {
	case <-dones[0]:
		t.Fatal("hold 模式的子进程还在运行，done 不应已关闭")
	default:
	}
	_ = touch(filepath.Join(dir, stopFile))
	select {
	case <-dones[0]:
	case <-time.After(15 * time.Second):
		t.Fatal("停止信号后子进程应退出并关闭 done")
	}
}

// waitAll 必须等到“Ensure 登记过但还没来得及写任何标记文件”的子进程真正被回收，且对不退出的子进程强杀并回收。
func TestLaunchRegistryWaitAll(t *testing.T) {
	newHold := func(t *testing.T, dir string) (*exec.Cmd, <-chan struct{}) {
		t.Helper()
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(exe, "daemon", "--data-dir", dir, "--helper-mode=hold")
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() { _ = cmd.Wait(); close(done) }()
		return cmd, done
	}

	t.Run("已登记但未写任何标记的子进程也被等到退出", func(t *testing.T) {
		dir := newEnv(t)
		cmd, done := newHold(t, dir) // 刚 Start：此刻目录里还没有任何 helper 标记
		reg := &launchRegistry{}
		reg.add(cmd.Process.Pid, done)
		_ = touch(filepath.Join(dir, stopFile))
		killed, leaked := reg.waitAll(15*time.Second, 5*time.Second)
		if len(killed) != 0 || len(leaked) != 0 {
			t.Fatalf("killed=%v leaked=%v，正常收到停止信号的子进程不应被强杀", killed, leaked)
		}
		select {
		case <-done:
		default:
			t.Fatal("waitAll 返回时子进程应已被回收")
		}
	})

	t.Run("不退出的子进程被强杀并回收", func(t *testing.T) {
		dir := newEnv(t) // 不写 stop 文件，helper 不会自己退出
		cmd, done := newHold(t, dir)
		reg := &launchRegistry{}
		reg.add(cmd.Process.Pid, done)
		killed, leaked := reg.waitAll(200*time.Millisecond, 10*time.Second)
		if len(killed) != 1 || killed[0] != cmd.Process.Pid || len(leaked) != 0 {
			t.Fatalf("killed=%v leaked=%v，期望强杀并回收该子进程", killed, leaked)
		}
		select {
		case <-done:
		default:
			t.Fatal("强杀后子进程应已被回收")
		}
	})
}
