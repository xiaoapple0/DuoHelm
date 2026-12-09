package secrets

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// ---- 假 security：本测试二进制以 SECRETS_FAKE_SECURITY=<模式> 重新运行 ----
//
// 环境变量：SECRETS_FAKE_SECURITY（模式）、SECRETS_FAKE_DIR（存放条目与调用记录的目录）。
// 模式：
//   store     像真的钥匙串：-i 从 stdin 读 add-generic-password，find / delete 按 id 读写 DIR 里的文件，不存在退出 44
//   hang      阻塞（用来测超时杀进程）
//   fail      读完 stdin 后把它原样回显到 stdout 与 stderr，再退出 3（用来断言错误文本不含值）
//   garbage   find 输出不是本包格式
//   badb64    find 输出带正确前缀但 base64 非法
//   silentfail  像真实 macOS 的 -i 模式：add-generic-password 失败时进程退出码仍为 0，且什么都没写入（find 一律 44）
//   stale     -i 退出码 0 但没有覆盖旧值（find 返回写入前预置的旧值）

const (
	fakeSecurityEnv = "SECRETS_FAKE_SECURITY"
	fakeDirEnv      = "SECRETS_FAKE_DIR"
)

func runFakeSecurity(mode string) int {
	dir := os.Getenv(fakeDirEnv)
	args := os.Args[1:]
	if dir != "" {
		// 记录每次调用的参数（每行一次调用），供测试断言命令行里没有值。
		f, err := os.OpenFile(filepath.Join(dir, "calls.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err == nil {
			_, _ = fmt.Fprintln(f, strings.Join(args, " "))
			_ = f.Close()
		}
	}
	switch mode {
	case "hang":
		time.Sleep(time.Minute)
		return 0
	case "fail":
		in, _ := io.ReadAll(os.Stdin)
		_, _ = os.Stdout.Write(in)
		_, _ = os.Stderr.Write(in)
		return 3
	case "garbage":
		fmt.Println("not-our-format")
		return 0
	case "badb64":
		fmt.Println(securityValuePref + "***not base64***")
		return 0
	case "silentfail":
		_, _ = io.Copy(io.Discard, os.Stdin)
		if len(args) > 0 && args[0] == "find-generic-password" {
			return securityExitNotFound
		}
		return 0
	case "stale":
		_, _ = io.Copy(io.Discard, os.Stdin)
		if len(args) > 0 && args[0] == "find-generic-password" {
			fmt.Println(securityValuePref + base64.StdEncoding.EncodeToString([]byte("old-value")))
		}
		return 0
	case "store":
	default:
		return 90
	}

	if len(args) == 1 && args[0] == "-i" {
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 0, 1<<16), 1<<20)
		for sc.Scan() {
			f := strings.Fields(sc.Text())
			if len(f) < 8 || f[0] != "add-generic-password" {
				return 2
			}
			var svc, acct, pw string
			for i := 1; i+1 < len(f); i++ {
				switch f[i] {
				case "-s":
					svc = f[i+1]
				case "-a":
					acct = f[i+1]
				case "-w":
					pw = f[i+1]
				}
			}
			if svc != KeyringService || acct == "" || pw == "" {
				return 2
			}
			if err := os.WriteFile(filepath.Join(dir, "entry-"+acct), []byte(pw), 0o600); err != nil {
				return 1
			}
		}
		return 0
	}
	if len(args) >= 6 && args[0] == "find-generic-password" {
		b, err := os.ReadFile(filepath.Join(dir, "entry-"+args[4]))
		if err != nil {
			return securityExitNotFound
		}
		fmt.Println(string(b))
		return 0
	}
	if len(args) >= 5 && args[0] == "delete-generic-password" {
		if err := os.Remove(filepath.Join(dir, "entry-"+args[4])); err != nil {
			return securityExitNotFound
		}
		return 0
	}
	return 91
}

type fakeSec struct {
	dir  string
	k    *securityKeyring
	mu   sync.Mutex
	pids []int
	argv [][]string
}

func newFakeSec(t *testing.T, mode string) (*fakeSec, *keyringStore) {
	t.Helper()
	sb := testsandbox.New(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fs := &fakeSec{dir: filepath.Join(sb.Root, "fake")}
	if err := os.Mkdir(fs.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeSecurityEnv, mode)
	t.Setenv(fakeDirEnv, fs.dir)
	fs.k = &securityKeyring{bin: exe, onStart: func(args []string, pid int) {
		fs.mu.Lock()
		defer fs.mu.Unlock()
		fs.pids = append(fs.pids, pid)
		fs.argv = append(fs.argv, args)
	}}
	s, err := openKeyring(context.Background(), keyringDeps{
		timeout:    10 * time.Second,
		newBackend: func() (keyringBackend, error) { return fs.k, nil },
	})
	if err != nil {
		t.Fatalf("openKeyring: %v", err)
	}
	return fs, s
}

func (f *fakeSec) calls() ([]int, [][]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.pids...), append([][]string(nil), f.argv...)
}

// 最长 id（128 字节）配最长值（2560 字节）：写入走 `security -i`（命令行里只有 -i，值只在 stdin），读回逐字节一致。
func TestSecurityRoundTripMaxSizes(t *testing.T) {
	fs, s := newFakeSec(t, "store")
	ctx := context.Background()
	id := strings.Repeat("a", MaxIDLen)
	val := make([]byte, MaxValueSize)
	for i := range val {
		val[i] = byte(i * 7) // 含 0x00、0xff 与非 UTF-8 字节：任意二进制
	}
	copy(val, sentinelValue)

	if err := s.Set(ctx, id, val); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := s.Get(ctx, id)
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("Get 不一致：err=%v，长度 %d", err, len(got))
	}

	_, argv := fs.calls()
	if len(argv) != 3 { // Set 的 -i、Set 后的读回校验、Get
		t.Fatalf("期望 3 次 security 调用，实际 %d：%v", len(argv), argv)
	}
	if a := argv[1]; len(a) < 1 || a[0] != "find-generic-password" {
		t.Errorf("Set 之后应有一次读回校验：%v", a)
	}
	if strings.Join(argv[0], " ") != "-i" {
		t.Errorf("Set 的命令行必须只有 -i（值走 stdin）：%v", argv[0])
	}
	b64 := base64.StdEncoding.EncodeToString(val)
	for i, a := range argv {
		line := strings.Join(a, " ")
		for _, leak := range []string{sentinelValue, b64[:40]} {
			if strings.Contains(line, leak) {
				t.Errorf("第 %d 次调用的命令行含值：%q", i, line)
			}
		}
	}
	// 落到“钥匙串”里的是带前缀的 base64（也证明值确实经 stdin 送到了）。
	stored, err := os.ReadFile(filepath.Join(fs.dir, "entry-"+id))
	if err != nil || string(stored) != securityValuePref+b64 {
		t.Errorf("存入的内容不是 前缀+base64：%v", err)
	}
	// 这行命令的总长度必须在 security -i 一行约 4096 字节的上限内。
	line := "add-generic-password -U -s " + KeyringService + " -a " + id + " -w " + securityValuePref + b64 + "\n"
	if len(line) > 4096 {
		t.Errorf("最坏情况的 -i 命令行 %d 字节，超过 4096 上限", len(line))
	}
}

func TestSecurityEmptyValueAndOverwrite(t *testing.T) {
	_, s := newFakeSec(t, "store")
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "k", nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(ctx, "k")
	if err != nil || got == nil || len(got) != 0 {
		t.Errorf("空值应读回空切片：%#v, %v", got, err)
	}
	if err := s.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
}

// 退出码 44 → ErrNotFound（Get 与 Delete），与“不可用”分开。
func TestSecurityNotFound(t *testing.T) {
	_, s := newFakeSec(t, "store")
	ctx := context.Background()
	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnavailable) {
		t.Errorf("Get: %v", err)
	}
	if err := s.Delete(ctx, "missing"); !errors.Is(err, ErrNotFound) || errors.Is(err, ErrUnavailable) {
		t.Errorf("Delete: %v", err)
	}
}

// 超时：security 挂起（等授权）时，在超时内返回 ErrUnavailable，子进程被杀掉并回收，不残留。
func TestSecurityHangTimeoutKillsChild(t *testing.T) {
	fs, _ := newFakeSec(t, "hang")
	s, err := openKeyring(context.Background(), keyringDeps{
		timeout:    300 * time.Millisecond,
		newBackend: func() (keyringBackend, error) { return fs.k, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ops := map[string]func() error{
		"Set":    func() error { return s.Set(ctx, "k", []byte("v")) },
		"Get":    func() error { _, err := s.Get(ctx, "k"); return err },
		"Delete": func() error { return s.Delete(ctx, "k") },
	}
	for name, op := range ops {
		start := time.Now()
		err := op()
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: 期望 ErrUnavailable，实际 %v", name, err)
		}
		if el := time.Since(start); el > 8*time.Second {
			t.Errorf("%s: 耗时 %s，超时没有生效", name, el)
		}
	}
	pids, _ := fs.calls()
	if len(pids) != 3 {
		t.Fatalf("期望启动 3 个 security 子进程，实际 %d", len(pids))
	}
	for _, pid := range pids {
		if !waitDead(pid, 5*time.Second) {
			t.Errorf("security 子进程 %d 超时后仍在运行", pid)
		}
	}
}

// 非 0 且非 44 的退出码 → ErrUnavailable，错误文本只含退出码，不含 stdin 里的值（即使 security 把它回显到输出）。
func TestSecurityFailureDoesNotLeakValue(t *testing.T) {
	_, s := newFakeSec(t, "fail")
	err := s.Set(context.Background(), "k", []byte(sentinelValue))
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "退出码 3") {
		t.Fatalf("Set: %v", err)
	}
	if strings.Contains(err.Error(), sentinelValue) || strings.Contains(err.Error(), base64.StdEncoding.EncodeToString([]byte(sentinelValue))) {
		t.Errorf("错误文本泄漏了值：%v", err)
	}
	if _, err := s.Get(context.Background(), "k"); !errors.Is(err, ErrUnavailable) {
		t.Errorf("Get: %v", err)
	}
}

// 读到的不是本包写入的格式 / base64 非法 → ErrCorrupted（不是 ErrUnavailable，也不 panic）。
func TestSecurityCorruptedEntry(t *testing.T) {
	for _, mode := range []string{"garbage", "badb64"} {
		t.Run(mode, func(t *testing.T) {
			_, s := newFakeSec(t, mode)
			v, err := s.Get(context.Background(), "k")
			if !errors.Is(err, ErrCorrupted) || errors.Is(err, ErrUnavailable) || v != nil {
				t.Errorf("Get = %q, %v", v, err)
			}
		})
	}
}

// 真实 macOS 的 `security -i` 在命令失败时进程退出码仍为 0（CI 实测：写入不存在的钥匙串返回 0）。
// 所以 Set 必须在 -i 之后读回校验：没写进去、或旧值没被覆盖，都要报错，不能返回 nil。
func TestSecuritySetDetectsSilentFailure(t *testing.T) {
	for _, mode := range []string{"silentfail", "stale"} {
		t.Run(mode, func(t *testing.T) {
			_, s := newFakeSec(t, mode)
			err := s.Set(context.Background(), "k", []byte(sentinelValue))
			if !errors.Is(err, ErrUnavailable) {
				t.Fatalf("退出码 0 但没有写入时 Set 应报 ErrUnavailable，实际 %v", err)
			}
			if errors.Is(err, ErrNotFound) {
				t.Errorf("Set 不应把读回失败表现为 ErrNotFound：%v", err)
			}
			if strings.Contains(err.Error(), sentinelValue) || strings.Contains(err.Error(), "old-value") {
				t.Errorf("错误文本泄漏了值：%v", err)
			}
		})
	}
}

// Set 构造的 stdin 命令行里含 base64 编码的值：函数返回后这段内存必须已被清零（和 enc 一样）。
// 回归点：曾经 defer zero(line.Bytes()) 写在写入之前，defer 立即求值参数，清零的是长度为 0 的切片。
func TestSecuritySetZeroesCommandLine(t *testing.T) {
	fs, s := newFakeSec(t, "store")
	var line []byte
	var seen string
	fs.k.onLine = func(b []byte) {
		line = b
		seen = string(b)
	}
	if err := s.Set(context.Background(), "k", []byte(sentinelValue)); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if !strings.Contains(seen, "add-generic-password") || !strings.Contains(seen, securityValuePref) {
		t.Fatalf("钩子没有拿到完整的命令行（测试前提不成立）：%q", seen)
	}
	for i, c := range line {
		if c != 0 {
			t.Fatalf("Set 返回后命令行缓冲区第 %d 字节仍是 %q，含 base64 值的内存没有清零", i, c)
		}
	}
}

func TestSecurityProbe(t *testing.T) {
	ctx := context.Background()
	missing := &securityKeyring{bin: filepath.Join(t.TempDir(), "no-such-security")}
	_, err := openKeyring(ctx, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return missing, nil }})
	if !errors.Is(err, ErrUnavailable) {
		t.Errorf("找不到 security: %v", err)
	}
	dir := &securityKeyring{bin: t.TempDir()}
	if _, err := openKeyring(ctx, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return dir, nil }}); !errors.Is(err, ErrUnavailable) {
		t.Errorf("security 是目录: %v", err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, kc := range []string{"/tmp/a b.keychain", "/tmp/a'b", `C:\x`, "/tmp/$(x)"} {
		k := &securityKeyring{bin: exe, keychain: kc}
		if _, err := openKeyring(ctx, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return k, nil }}); !errors.Is(err, ErrUnavailable) {
			t.Errorf("钥匙串路径 %q 应被拒绝：%v", kc, err)
		}
	}
	k := &securityKeyring{bin: exe, keychain: "/tmp/ok-1.keychain-db"}
	if _, err := openKeyring(ctx, keyringDeps{timeout: time.Minute, newBackend: func() (keyringBackend, error) { return k, nil }}); err != nil {
		t.Errorf("合法钥匙串路径: %v", err)
	}
}

// 指定钥匙串时，Set 的整条命令（含钥匙串路径）仍只走 stdin；Get / Delete 的命令行末尾带钥匙串路径。
func TestSecurityKeychainArgument(t *testing.T) {
	fs, s := newFakeSec(t, "store")
	fs.k.keychain = "/tmp/test.keychain-db"
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	// 假 security 的 find / delete 把第 6 个参数之后的内容忽略；只断言命令行形态。
	if _, err := s.Get(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	_, argv := fs.calls()
	if got := strings.Join(argv[0], " "); got != "-i" {
		t.Errorf("Set: %q", got)
	}
	const find = "find-generic-password -s DuoHelm -a k -w /tmp/test.keychain-db"
	if got := strings.Join(argv[1], " "); got != find { // Set 之后的读回校验
		t.Errorf("读回校验: %q", got)
	}
	if got := strings.Join(argv[2], " "); got != find {
		t.Errorf("Get: %q", got)
	}
	if got := strings.Join(argv[3], " "); got != "delete-generic-password -s DuoHelm -a k /tmp/test.keychain-db" {
		t.Errorf("Delete: %q", got)
	}
}

func waitDead(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if !processAlive(pid) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
}
