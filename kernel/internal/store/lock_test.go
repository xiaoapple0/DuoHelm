package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// lockHelperEnv 让本测试二进制自己充当“持锁的另一个进程”：设置它（值为数据目录）时，TestMain 不跑测试，
// 而是 Open 该目录、打印 lockHelperReady、等标准输入关闭后 Close 并退出。
// 名称不以 DUOHELM_ / GIT_ 开头，不会被沙箱清除（它只经 cmd.Env 传给子进程）。
const lockHelperEnv = "STORE_LOCK_HELPER_DIR"

const lockHelperReady = "locked\n"

func TestMain(m *testing.M) {
	if dir := os.Getenv(lockHelperEnv); dir != "" {
		os.Exit(lockHelperMain(dir))
	}
	os.Exit(m.Run())
}

func lockHelperMain(dir string) int {
	s, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
	if err != nil {
		fmt.Fprintf(os.Stderr, "helper: open: %v\n", err)
		return 1
	}
	fmt.Print(lockHelperReady)
	_, _ = io.Copy(io.Discard, os.Stdin) // 父进程关闭标准输入（或直接杀死本进程）即结束
	if err := s.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "helper: close: %v\n", err)
		return 1
	}
	return 0
}

// syncBuf 是并发安全的输出缓冲，并在第一次出现 lockHelperReady 时关闭 ready。
type syncBuf struct {
	mu    sync.Mutex
	buf   strings.Builder
	ready chan struct{}
	once  sync.Once
}

func (b *syncBuf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf.Write(p)
	if b.ready != nil && strings.Contains(b.buf.String(), lockHelperReady) {
		b.once.Do(func() { close(b.ready) })
	}
	return len(p), nil
}

func (b *syncBuf) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// lockHolder 是持有数据目录锁的辅助子进程。
type lockHolder struct {
	proc  *testsandbox.Proc
	stdin io.WriteCloser
}

// startLockHolder 启动持锁子进程并等到它报告已持锁。子进程由沙箱跟踪，且无论用例成败都会被终止并回收。
func startLockHolder(t *testing.T, sb *testsandbox.Sandbox, dir string) *lockHolder {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe)
	cmd.Env = append(os.Environ(), lockHelperEnv+"="+dir)
	stdout := &syncBuf{ready: make(chan struct{})}
	stderr := &syncBuf{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	proc, err := sb.Start(cmd)
	if err != nil {
		t.Fatalf("启动持锁子进程: %v", err)
	}
	h := &lockHolder{proc: proc, stdin: stdin}
	// 注册在沙箱之后，先于沙箱的清理执行：先终止子进程，输出复制协程随之结束。
	t.Cleanup(func() {
		_ = proc.Cmd.Process.Kill()
		<-proc.Done()
	})
	select {
	case <-stdout.ready:
	case <-proc.Done():
		t.Fatalf("持锁子进程在报告持锁前退出: %v\nstderr: %s", proc.Wait(), stderr.String())
	case <-time.After(60 * time.Second):
		t.Fatalf("持锁子进程 60s 内没有报告持锁\nstderr: %s", stderr.String())
	}
	return h
}

// requireLocked 断言按默认参数 Open dir 会被单实例锁拒绝。
func requireLocked(t *testing.T, dir string) {
	t.Helper()
	s, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
	if err == nil {
		_ = s.Close()
		t.Fatal("数据目录已被持锁，Open 应被拒绝，却成功了")
	}
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("Open 错误 = %v，期望 ErrLocked", err)
	}
	if !strings.Contains(err.Error(), "已被另一个 duohelm 进程使用") {
		t.Errorf("错误信息应明确指出数据目录被占用，实际 %q", err)
	}
}

// requireOpens 断言 Open dir 成功并立即关闭。
func requireOpens(t *testing.T, dir string) {
	t.Helper()
	s, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
	if err != nil {
		t.Fatalf("锁已释放，Open 应成功: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestOpenRejectsSecondOpenInSameProcess(t *testing.T) {
	s, dir := openStore(t, options{migrations: emptyMigrations()})
	requireLocked(t, dir)
	requireLocked(t, dir) // 被拒不会破坏已持有者，也可以重复尝试

	// 排序契约：取锁先于碰数据库。被拒绝的 Open 即使带着迁移，也不得执行它。
	_, err := open(context.Background(), dir, options{migrations: mig("0001_x.sql", "CREATE TABLE x (id INTEGER PRIMARY KEY)")})
	if !errors.Is(err, ErrLocked) {
		t.Fatalf("带迁移的二次 Open 错误 = %v，期望 ErrLocked", err)
	}
	if tableExists(t, s.DB(), "x") {
		t.Fatal("被单实例锁拒绝的 Open 不应执行迁移")
	}
	execW(t, s, `CREATE TABLE t (id INTEGER PRIMARY KEY)`)
	execW(t, s, `INSERT INTO t DEFAULT VALUES`)
	if n := countRows(t, s.DB(), "t"); n != 1 {
		t.Fatalf("被拒绝的二次打开不应影响已打开的 Store，行数 = %d", n)
	}
}

func TestCloseReleasesLockAndKeepsLockFile(t *testing.T) {
	s, dir := openStore(t, options{migrations: emptyMigrations()})
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil { // 可重复调用，不会重复释放而报错
		t.Fatalf("第二次 Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, LockFileName)); err != nil {
		t.Errorf("锁文件应保留在数据目录里: %v", err)
	}
	requireOpens(t, dir)
}

func TestOpenFailureReleasesLock(t *testing.T) {
	dir := sandboxDir(t)
	// 迁移集不合法：Open 在取锁之后失败，必须把锁放掉。
	_, err := open(context.Background(), dir, options{migrations: mig("bad.sql", "SELECT 1")})
	if !errors.Is(err, ErrInvalidMigration) {
		t.Fatalf("Open 错误 = %v，期望 ErrInvalidMigration", err)
	}
	requireOpens(t, dir)
}

func TestOpenRejectsLockFileThatIsNotRegular(t *testing.T) {
	dir := sandboxDir(t)
	if err := os.MkdirAll(filepath.Join(dir, LockFileName), 0o700); err != nil {
		t.Fatal(err)
	}
	_, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
	if !errors.Is(err, ErrDataDir) {
		t.Fatalf("锁文件位置是目录，Open 错误 = %v，期望 ErrDataDir", err)
	}
	if errors.Is(err, ErrLocked) {
		t.Errorf("状态不明的锁文件不得冒充“已被占用”: %v", err)
	}
}

// 另一个进程持锁时本进程被拒；子进程退出（正常结束或被强杀）后锁由操作系统释放，可重新打开。
func TestOpenRejectedWhileAnotherProcessHoldsLock(t *testing.T) {
	cases := []struct {
		name string
		end  func(t *testing.T, h *lockHolder)
	}{
		{"子进程正常退出", func(t *testing.T, h *lockHolder) {
			if err := h.stdin.Close(); err != nil {
				t.Fatalf("关闭子进程标准输入: %v", err)
			}
			if err := h.proc.Wait(); err != nil {
				t.Fatalf("持锁子进程应正常退出: %v", err)
			}
		}},
		{"子进程被强杀", func(t *testing.T, h *lockHolder) {
			if err := h.proc.Cmd.Process.Kill(); err != nil {
				t.Fatalf("强杀子进程: %v", err)
			}
			<-h.proc.Done()
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sb := testsandbox.New(t)
			dir := filepath.Join(sb.DataHome, "duohelm")
			h := startLockHolder(t, sb, dir)
			requireLocked(t, dir)
			requireLocked(t, dir)
			tc.end(t, h)
			requireOpens(t, dir)
		})
	}
}
