package pluginipc

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func assertGone(t *testing.T, p string) {
	t.Helper()
	if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s 应已被清理，Lstat 返回 %v", p, err)
	}
}

func TestPrivateDirTCPCreatesPrivateDirAndCleansUp(t *testing.T) {
	sb := testsandboxTmp(t)
	d, err := NewPrivateDir(sb, TransportTCP)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(d.Path()) != sb {
		t.Fatalf("目录应建在 %s 下，得到 %s", sb, d.Path())
	}
	if err := verifyPrivateDir(d.Path(), currentUID()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(d.ReadyFilePath(), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	assertGone(t, d.Path())
	if err := d.Close(); err != nil {
		t.Fatalf("Close 应可重复调用: %v", err)
	}
	if _, err := os.Stat(sb); err != nil {
		t.Fatalf("清理不得波及 base 目录: %v", err)
	}
}

// 即使基目录再长，TCP 也不需要 socket 路径，不得触发回退。
func TestPrivateDirTCPNeverFallsBack(t *testing.T) {
	base := filepath.Join(testsandboxTmp(t), strings.Repeat("a", 120))
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := NewPrivateDir(base, TransportTCP)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if filepath.Dir(d.Path()) != base {
		t.Fatalf("TCP 不应回退: %s", d.Path())
	}
}

func TestPrivateDirUDSShortBaseUsedDirectly(t *testing.T) {
	short := t.TempDir()
	opt := dirOptions{
		tempDir:       func() string { t.Error("基目录足够短时不应回退"); return "" },
		maxSocketPath: len(short) + 40, // 不依赖平台临时目录的实际长度
	}
	d, err := newPrivateDir(short, TransportUDS, opt)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = d.Close() }()
	if filepath.Dir(d.Path()) != short {
		t.Fatalf("应建在基目录下: %s", d.Path())
	}
	if n := len(d.SocketPath()); n > opt.maxSocketPath {
		t.Fatalf("socket 路径 %d 字节超限", n)
	}
}

// 超长 runtimeDir 触发短路径回退：路径 <= 96 字节、目录私有、基目录一个文件都没多，Close 后回退目录彻底消失。
func TestPrivateDirUDSLongBaseFallsBackAndCleansUp(t *testing.T) {
	root := t.TempDir()
	long := filepath.Join(root, strings.Repeat("l", 100))
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	short := t.TempDir()
	// 把 maxSocketPath 设成能放下 short 但放不下 long 的值，使测试在任意平台的临时目录长度下都确定。
	opt := dirOptions{tempDir: func() string { return short }, maxSocketPath: len(short) + 40}
	if len(long) <= opt.maxSocketPath {
		t.Fatalf("测试前提不成立：long=%d max=%d", len(long), opt.maxSocketPath)
	}
	d, err := newPrivateDir(long, TransportUDS, opt)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(d.Path()) != short {
		t.Fatalf("应回退到短的临时目录 %s，得到 %s", short, d.Path())
	}
	if n := len(d.SocketPath()); n > opt.maxSocketPath {
		t.Fatalf("回退后 socket 路径 %d 字节仍超限 %d", n, opt.maxSocketPath)
	}
	if err := verifyPrivateDir(d.Path(), currentUID()); err != nil {
		t.Fatal(err)
	}
	// 模拟服务端被强杀后的残留。
	for _, f := range []string{d.SocketPath(), d.ReadyFilePath(), d.ReadyFilePath() + ".tmp-123"} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	assertGone(t, d.Path())
	for _, dir := range []string{long, short} {
		ents, err := os.ReadDir(dir)
		if err != nil || len(ents) != 0 {
			t.Fatalf("%s 应保持为空: %v %v", dir, ents, err)
		}
	}
}

// 候选依次是 base → os.TempDir → /tmp；前两个放不下时回退到 POSIX /tmp 风格目录。
func TestPrivateDirUDSFallsBackToPOSIXTmpThenFails(t *testing.T) {
	long := t.TempDir()
	tooLongTemp := filepath.Join(long, strings.Repeat("t", 100))
	posixTmp := t.TempDir()
	opt := dirOptions{tempDir: func() string { return tooLongTemp }, posixFallback: posixTmp, maxSocketPath: len(posixTmp) + 40}
	d, err := newPrivateDir(tooLongTemp, TransportUDS, opt)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(d.Path()) != posixTmp {
		t.Fatalf("应回退到 POSIX 候选 %s，得到 %s", posixTmp, d.Path())
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	assertGone(t, d.Path())

	// 所有候选都放不下（Windows 就是这个情形：没有 /tmp 可退）：返回 ErrSocketPathTooLong，不留下任何目录。
	opt.maxSocketPath = 10
	if _, err := newPrivateDir(tooLongTemp, TransportUDS, opt); !errors.Is(err, ErrSocketPathTooLong) {
		t.Fatalf("所有候选都过长应返回 ErrSocketPathTooLong，得到 %v", err)
	}
	for _, dir := range []string{long, posixTmp} {
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), dirNamePrefix) {
				t.Fatalf("失败时不应留下目录 %s", e.Name())
			}
		}
	}
}

// 只有“路径过长”才触发回退；基目录不存在这类错误不得被回退掩盖。
func TestPrivateDirUDSMissingBaseDoesNotFallBack(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	opt := dirOptions{
		tempDir:       func() string { t.Error("不应回退"); return "" },
		maxSocketPath: len(missing) + 40,
	}
	if _, err := newPrivateDir(missing, TransportUDS, opt); err == nil {
		t.Fatal("基目录不存在应返回错误")
	}
}

// 公共入口：用真实 os.TempDir（沙箱里可能很长）与真实候选，只断言不变量。
func TestNewPrivateDirUDSRealCandidatesInvariants(t *testing.T) {
	sb := testsandboxTmp(t)
	long := filepath.Join(sb, strings.Repeat("l", 100))
	if err := os.MkdirAll(long, 0o755); err != nil {
		t.Fatal(err)
	}
	d, err := NewPrivateDir(long, TransportUDS)
	if err != nil {
		// Windows 没有 /tmp 回退：沙箱临时目录过长时只能拒绝。
		if runtime.GOOS == "windows" && errors.Is(err, ErrSocketPathTooLong) {
			t.Skipf("Windows 沙箱临时目录过长且无 /tmp 可回退: %v", err)
		}
		t.Fatal(err)
	}
	cleaned := false
	defer func() {
		if !cleaned {
			_ = d.Close()
		}
	}()
	if n := len(d.SocketPath()); n > MaxUDSPathLen {
		t.Fatalf("socket 路径 %d 字节超过 %d", n, MaxUDSPathLen)
	}
	if filepath.Dir(d.Path()) == long {
		t.Fatal("超长基目录不应被直接使用")
	}
	if err := verifyPrivateDir(d.Path(), currentUID()); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	cleaned = true
	assertGone(t, d.Path())
}

func TestPrivateDirRejectsUnknownTransport(t *testing.T) {
	if _, err := NewPrivateDir(t.TempDir(), "stdio"); err == nil {
		t.Fatal("未知传输应被拒绝")
	}
}

func TestVerifyPrivateDirRejectsNonDirectories(t *testing.T) {
	root := t.TempDir()
	f := filepath.Join(root, "file")
	if err := os.WriteFile(f, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := verifyPrivateDir(f, currentUID()); !errors.Is(err, ErrUnsafeDir) {
		t.Errorf("普通文件应被拒绝: %v", err)
	}
	if err := verifyPrivateDir(filepath.Join(root, "missing"), currentUID()); !errors.Is(err, ErrUnsafeDir) {
		t.Errorf("不存在应被拒绝（未知不等于安全）: %v", err)
	}
}

// 相对路径的 base 必须先规范化为绝对路径：就绪文件与 socket 路径要在内核与子进程（不同工作目录）之间有同一含义，
// 且 UDS 的长度估算必须基于真实的绝对路径。
func TestPrivateDirRelativeBaseBecomesAbsoluteTCP(t *testing.T) {
	cwd := testsandboxTmp(t)
	t.Chdir(cwd)
	mustNoErr(t, os.Mkdir("run", 0o700))
	d, err := NewPrivateDir("run", TransportTCP)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	for _, p := range []string{d.Path(), d.ReadyFilePath(), d.SocketPath()} {
		if !filepath.IsAbs(p) {
			t.Errorf("路径 %q 必须是绝对路径", p)
		}
	}
	// 目录在进程工作目录变化之后仍然能被 Close 清理到正确位置。
	t.Chdir(t.TempDir())
	mustNoErr(t, d.Close())
	if _, err := os.Lstat(d.Path()); !os.IsNotExist(err) {
		t.Fatalf("Close 后目录应不存在: %v", err)
	}
}

func TestPrivateDirRelativeBaseUDSUsesAbsoluteLengthAndFallsBack(t *testing.T) {
	cwd := testsandboxTmp(t)
	t.Chdir(cwd)
	rel := filepath.Join("a", strings.Repeat("d", 40))
	mustNoErr(t, os.MkdirAll(rel, 0o700))
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	absBase := filepath.Join(wd, rel)
	// 上限比“绝对路径下的最坏长度”小 1：绝对路径放不下，但相对路径（缺陷版本拿它估算）放得下；
	// 回退候选 wd 本身（比 absBase 短 40 多字节）放得下。
	limit := worstSocketLen(absBase) - 1
	if worstSocketLen(rel) > limit || worstSocketLen(wd) > limit {
		t.Fatalf("测试前提不成立: rel=%d wd=%d limit=%d", worstSocketLen(rel), worstSocketLen(wd), limit)
	}
	d, err := newPrivateDir(rel, TransportUDS, dirOptions{maxSocketPath: limit, tempDir: func() string { return wd }, posixFallback: "-"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.Close() })
	if !filepath.IsAbs(d.SocketPath()) {
		t.Errorf("socket 路径 %q 必须是绝对路径", d.SocketPath())
	}
	if filepath.Dir(d.Path()) != wd {
		t.Errorf("相对 base 展开后放不下，应回退到 %q，实际建在 %q", wd, d.Path())
	}
	if len(d.SocketPath()) > limit {
		t.Errorf("socket 路径 %d 字节超过上限 %d", len(d.SocketPath()), limit)
	}
}

// 相对 base 展开后放得下时，产出的 Session 能被同包的 ValidateEndpoint 接受（缺陷版本因相对路径必然失败）。
func TestSessionUDSRelativeRuntimeDirIsUsable(t *testing.T) {
	base := shortBase(t)
	testsandbox.New(t)
	short, err := os.MkdirTemp(base, "dh-rel-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(short) })
	if worstSocketLen(filepath.Join(short, "r")) > MaxUDSPathLen {
		t.Skipf("系统临时目录过长，展开后的最坏 socket 路径 %d 字节超过 %d", worstSocketLen(filepath.Join(short, "r")), MaxUDSPathLen)
	}
	t.Chdir(short)
	mustNoErr(t, os.Mkdir("r", 0o700))
	s, err := NewSession(TransportUDS, "r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if err := ValidateEndpoint(TransportUDS, s.Dir().SocketPath(), s.Dir().SocketPath()); err != nil {
		t.Fatalf("会话分配的 socket 路径应通过校验: %v", err)
	}
}
