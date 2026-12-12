package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 测试用的快速 kdf：只把内存下限降到 64 KiB（生产是 64 MiB），其余上下限与生产一致。
// 大多数测试不关心 Argon2 的强度，用生产参数会让每次 Open 都要做 64 MiB 以上的计算（-race / arm64 下很慢）。
// 生产常量由 TestProductionConstants 钉住，真实参数由 TestOpenRealKDFParams 走一遍。
var fastLimits = kdfLimits{
	minTime: minKDFTime, maxTime: maxKDFTime,
	minMemKiB: 64, maxMemKiB: maxKDFMemoryKiB,
	minThreads: minKDFThreads, maxThreads: maxKDFThreads,
	minSalt: minSaltLen, maxSalt: maxSaltLen,
}

var fastParams = kdfParams{Time: 1, MemoryKiB: 64, Threads: 1}

// 本文件里的哨兵值足够长且特征独特，不可能被 base64 密文、id 或时间戳偶然拼出。
const (
	sentinelValue = "SENTINEL-VALUE-7f3a9c1e-d84b-4c55-b0a6-5e2f91c3d7aa"
	sentinelPass  = "SENTINEL-PASS-41b8e6d2-93fc-4a07-8d15-c6a0e2b97f31"
)

// recorder 记录 Argon2 的调用：次数用来确定性地证明“越界参数在运行 Argon2 之前就被拒绝”，
// 捕获的口令与密钥切片用来证明用完后被清零。
type recorder struct {
	calls    atomic.Int64
	lastPass []byte
	lastKey  []byte
}

type env struct {
	t        *testing.T
	dir      string
	passFile string
	rec      *recorder
	deps     fileDeps
}

func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	// 数据目录与口令文件都放在一个私有目录里：Windows 上它们继承该目录受保护的 DACL，而不是沙箱临时目录
	// 继承自宿主 %TEMP% 的（可能过宽的）ACE，POSIX 上则是 0700 目录。
	root := filepath.Join(sb.Root, "env")
	mkPrivateDir(t, root)
	dir := filepath.Join(root, "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, dir: dir, passFile: filepath.Join(root, "pass.txt"), rec: &recorder{}}
	e.deps = fileDeps{
		limits:    fastLimits,
		newParams: fastParams,
		derive: func(pass, salt []byte, p kdfParams) []byte {
			e.rec.calls.Add(1)
			e.rec.lastPass = pass
			k := deriveKey(pass, salt, p)
			e.rec.lastKey = k
			return k
		},
		writeFile: writeFileAtomic,
	}
	e.writePass("correct horse battery staple\n")
	return e
}

func (e *env) writePass(content string) {
	e.t.Helper()
	if err := os.WriteFile(e.passFile, []byte(content), 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) path() string { return secretsFilePath(e.dir) }

func (e *env) options() Options {
	return Options{Backend: BackendFile, DataDir: e.dir, PassphraseFile: e.passFile}
}

func (e *env) open() (*fileStore, error) {
	return openFile(context.Background(), e.options(), e.deps)
}

func (e *env) mustOpen() *fileStore {
	e.t.Helper()
	s, err := e.open()
	if err != nil {
		e.t.Fatalf("Open: %v", err)
	}
	e.t.Cleanup(func() { _ = s.Close() })
	return s
}

func (e *env) mustSet(s *fileStore, id, value string) {
	e.t.Helper()
	if err := s.Set(context.Background(), id, []byte(value)); err != nil {
		e.t.Fatalf("Set(%q): %v", id, err)
	}
}

func (e *env) readRaw() []byte {
	e.t.Helper()
	b, err := os.ReadFile(e.path())
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

// mutate 读出 secrets.enc 的 JSON（保留数字原样），交给 fn 修改后写回（0600）。
func (e *env) mutate(fn func(m map[string]any)) {
	e.t.Helper()
	dec := json.NewDecoder(bytes.NewReader(e.readRaw()))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		e.t.Fatal(err)
	}
	fn(m)
	out, err := json.Marshal(m)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(e.path(), out, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

func sub(m map[string]any, key string) map[string]any {
	v, ok := m[key].(map[string]any)
	if !ok {
		panic("缺少对象字段 " + key)
	}
	return v
}

// flipBase64 翻转 base64 字符串解码后第一个字节的最低位。
func flipBase64(s string) string {
	raw, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(raw) == 0 {
		panic("非法 base64")
	}
	raw[0] ^= 1
	return base64.StdEncoding.EncodeToString(raw)
}

func allZero(b []byte) bool {
	for _, c := range b {
		if c != 0 {
			return false
		}
	}
	return len(b) > 0
}
