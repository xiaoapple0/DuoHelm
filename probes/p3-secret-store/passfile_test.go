package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// 口令文件的单元测试：纯本地、离线，只在 t.TempDir 里读写；不断言任何墙钟耗时（耗时只由探针在三平台 runner 上实测）。
// 这些测试同时是 Red-before-Green 的靶子：把 passfile.go 里的 AAD / 校验块 / 上下限检查 / nonce 长度检查任一处破坏，对应用例必须 FAIL。

var testPass = []byte("correct horse battery staple")

func newTestFile(t *testing.T, entries map[string][]byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "secrets.enc")
	pf, err := createPassFile(path, testPass, funcParams)
	if err != nil {
		t.Fatalf("createPassFile：%v", err)
	}
	for id, v := range entries {
		if err := pf.Set(id, v); err != nil {
			t.Fatalf("Set(%q)：%v", id, err)
		}
	}
	if err := pf.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func mustMutate(t *testing.T, path string, fn func(*pfFile)) {
	t.Helper()
	if err := mutate(path, fn); err != nil {
		t.Fatalf("mutate：%v", err)
	}
}

func TestPassFileRoundTripAndWrongPassphrase(t *testing.T) {
	path := newTestFile(t, map[string][]byte{"a": []byte("value-a")})
	pf, err := openPassFile(path, testPass)
	if err != nil {
		t.Fatalf("正确口令应能打开：%v", err)
	}
	got, err := pf.Get("a")
	if err != nil || !bytes.Equal(got, []byte("value-a")) {
		t.Fatalf("读回 %q，err=%v", got, err)
	}
	_ = pf.Close()

	for name, pass := range map[string][]byte{"错口令": []byte("wrong"), "空口令": nil, "多一个字符": append(append([]byte(nil), testPass...), 'x')} {
		if _, err := openPassFile(path, pass); !errors.Is(err, errPFBadPassphrase) {
			t.Errorf("%s：期望 errPFBadPassphrase，得到 %v", name, err)
		}
	}
}

func TestPassFileEmptyStoreRejectsWrongPassphrase(t *testing.T) {
	path := newTestFile(t, nil) // 只有校验块
	if _, err := openPassFile(path, []byte("wrong")); !errors.Is(err, errPFBadPassphrase) {
		t.Fatalf("空库用错误口令应被拒绝（校验块），得到 %v", err)
	}
	if pf, err := openPassFile(path, testPass); err != nil {
		t.Fatalf("空库用正确口令应能打开：%v", err)
	} else {
		_ = pf.Close()
	}
}

func TestPassFileEntryTamperRejected(t *testing.T) {
	entries := map[string][]byte{"a": []byte("value-a"), "b": []byte("value-b")}
	cases := map[string]func(*pfFile){
		"密文比特翻转": func(f *pfFile) { b := f.Entries["a"]; b.Ciphertext[0] ^= 1; f.Entries["a"] = b },
		"标签比特翻转": func(f *pfFile) {
			b := f.Entries["a"]
			b.Ciphertext[len(b.Ciphertext)-1] ^= 1
			f.Entries["a"] = b
		},
		"nonce 比特翻转":   func(f *pfFile) { b := f.Entries["a"]; b.Nonce[0] ^= 1; f.Entries["a"] = b },
		"nonce 截短":     func(f *pfFile) { b := f.Entries["a"]; b.Nonce = b.Nonce[:5]; f.Entries["a"] = b },
		"nonce 为空":     func(f *pfFile) { b := f.Entries["a"]; b.Nonce = nil; f.Entries["a"] = b },
		"密文短于认证标签":     func(f *pfFile) { b := f.Entries["a"]; b.Ciphertext = b.Ciphertext[:3]; f.Entries["a"] = b },
		"条目 b 的密文挪到 a": func(f *pfFile) { f.Entries["a"] = f.Entries["b"] },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			path := newTestFile(t, entries)
			mustMutate(t, path, mut)
			pf, err := openPassFile(path, testPass)
			if err != nil {
				t.Fatalf("校验块未被改动，应能打开：%v", err)
			}
			defer func() { _ = pf.Close() }()
			got, err := pf.Get("a")
			if !errors.Is(err, errPFCorrupted) {
				t.Fatalf("期望 errPFCorrupted，得到 %v", err)
			}
			if len(got) != 0 {
				t.Fatalf("被拒绝的读取不得返回数据，得到 %q", got)
			}
		})
	}
}

func TestPassFileKDFTamperRejected(t *testing.T) {
	cases := map[string]struct {
		want error
		mut  func(*pfFile)
	}{
		"校验块密文":        {errPFBadPassphrase, func(f *pfFile) { f.Check.Ciphertext[0] ^= 1 }},
		"盐":            {errPFBadPassphrase, func(f *pfFile) { f.KDF.Salt[0] ^= 1 }},
		"time 1→2":     {errPFBadPassphrase, func(f *pfFile) { f.KDF.Time = 2 }},
		"memory +1":    {errPFBadPassphrase, func(f *pfFile) { f.KDF.MemoryKiB++ }},
		"threads 1→2":  {errPFBadPassphrase, func(f *pfFile) { f.KDF.Threads = 2 }},
		"校验块 nonce 截短": {errPFCorrupted, func(f *pfFile) { f.Check.Nonce = f.Check.Nonce[:3] }},
		"version=2":    {errPFCorrupted, func(f *pfFile) { f.Version = 2 }},
		"alg=argon2i":  {errPFCorrupted, func(f *pfFile) { f.KDF.Alg = "argon2i" }},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			path := newTestFile(t, map[string][]byte{"a": []byte("v")})
			mustMutate(t, path, tc.mut)
			if _, err := openPassFile(path, testPass); !errors.Is(err, tc.want) {
				t.Fatalf("期望 %v，得到 %v", tc.want, err)
			}
		})
	}
}

// 越界的 kdf 参数必须在运行 Argon2 之前被拒绝：用 Argon2 调用计数证明（确定性，不靠墙钟）。
func TestPassFileOutOfBoundsRejectedBeforeArgon2(t *testing.T) {
	cases := map[string]func(*pfFile){
		"memory 4 GiB":  func(f *pfFile) { f.KDF.MemoryKiB = 4 * 1024 * 1024 },
		"memory 上限+1":   func(f *pfFile) { f.KDF.MemoryKiB = pfLimits.MaxMemKiB + 1 },
		"memory 63 MiB": func(f *pfFile) { f.KDF.MemoryKiB = 63 * 1024 },
		"time 11":       func(f *pfFile) { f.KDF.Time = 11 },
		"time 0":        func(f *pfFile) { f.KDF.Time = 0 },
		"threads 17":    func(f *pfFile) { f.KDF.Threads = 17 },
		"threads 0":     func(f *pfFile) { f.KDF.Threads = 0 },
		"salt 8 字节":     func(f *pfFile) { f.KDF.Salt = f.KDF.Salt[:8] },
		"salt 100 字节":   func(f *pfFile) { f.KDF.Salt = make([]byte, 100) },
	}
	for name, mut := range cases {
		t.Run(name, func(t *testing.T) {
			path := newTestFile(t, nil)
			mustMutate(t, path, mut)
			before := deriveCalls.Load()
			_, err := openPassFile(path, testPass)
			if !errors.Is(err, errPFCorrupted) {
				t.Fatalf("期望 errPFCorrupted，得到 %v", err)
			}
			if n := deriveCalls.Load() - before; n != 0 {
				t.Fatalf("拒绝之前运行了 %d 次 Argon2，应为 0", n)
			}
		})
	}
}

func TestPassFileMalformedIsCorruptedNotPanic(t *testing.T) {
	for name, data := range map[string]string{"空": "", "非 JSON": "x", "截断": `{"version":1,"kdf":{`, "null": "null", "空对象": "{}"} {
		path := filepath.Join(t.TempDir(), "secrets.enc")
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := openPassFile(path, testPass); !errors.Is(err, errPFCorrupted) {
			t.Errorf("%s：期望 errPFCorrupted，得到 %v", name, err)
		}
	}
}

func TestPassFileDeleteAndMissing(t *testing.T) {
	path := newTestFile(t, map[string][]byte{"a": []byte("v")})
	pf, err := openPassFile(path, testPass)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pf.Close() }()
	if _, err := pf.Get("missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("读不存在应为 ErrNotFound，得到 %v", err)
	}
	if err := pf.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if err := pf.Delete("a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("重复删除应为 ErrNotFound，得到 %v", err)
	}
	// 删除后重新打开：确实已落盘。
	pf2, err := openPassFile(path, testPass)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pf2.Close() }()
	if _, err := pf2.Get("a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除应已落盘，得到 %v", err)
	}
}

func TestPassFileCreateRefusesExisting(t *testing.T) {
	path := newTestFile(t, nil)
	if _, err := createPassFile(path, testPass, funcParams); err == nil {
		t.Fatal("路径已存在时 createPassFile 应报错（不得覆盖已有口令文件）")
	}
}

func TestPassFileCreateRejectsOutOfLimitParams(t *testing.T) {
	before := deriveCalls.Load()
	_, err := createPassFile(filepath.Join(t.TempDir(), "s.enc"), testPass, kdfParams{Time: 1, MemoryKiB: 1024, Threads: 1})
	if !errors.Is(err, errPFCorrupted) {
		t.Fatalf("低于下限的新建参数应被拒绝，得到 %v", err)
	}
	if deriveCalls.Load() != before {
		t.Fatal("拒绝之前不应运行 Argon2")
	}
}

func TestPassFilePermissionPosix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 没有 POSIX 权限位，探针里同名检查项也是 SKIP")
	}
	path := newTestFile(t, nil)
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("新建文件权限 %v，应为 0600", st.Mode().Perm())
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := openPassFile(path, testPass); !errors.Is(err, errPFPermissions) {
		t.Fatalf("0644 应被拒绝，得到 %v", err)
	}
}

func TestPassFileCheckAADBindsEveryField(t *testing.T) {
	salt := bytes.Repeat([]byte{7}, 32)
	p := kdfParams{Time: 3, MemoryKiB: 65536, Threads: 4}
	base := checkAAD(1, "argon2id", salt, p)
	variants := map[string][]byte{
		"version": checkAAD(2, "argon2id", salt, p),
		"alg":     checkAAD(1, "argon2i", salt, p),
		"salt":    checkAAD(1, "argon2id", bytes.Repeat([]byte{8}, 32), p),
		"time":    checkAAD(1, "argon2id", salt, kdfParams{Time: 4, MemoryKiB: 65536, Threads: 4}),
		"memory":  checkAAD(1, "argon2id", salt, kdfParams{Time: 3, MemoryKiB: 65537, Threads: 4}),
		"threads": checkAAD(1, "argon2id", salt, kdfParams{Time: 3, MemoryKiB: 65536, Threads: 5}),
	}
	for name, v := range variants {
		if bytes.Equal(base, v) {
			t.Errorf("改动 %s 后 AAD 不变：该字段没有被绑定", name)
		}
	}
	if !bytes.HasPrefix(base, append([]byte("duohelm.secrets.v1"), 0)) {
		t.Error("AAD 应以 \"duohelm.secrets.v1\" ‖ 0x00 开头")
	}
}

// 整个口令文件检查套件：全部功能检查必须 PASS（耗时网格在单元测试里跳过，runs=0）；用来保证检查项本身没有写错、且文件里没有泄漏。
func TestRunPassfileFunctionalChecksAllPass(t *testing.T) {
	rs := runPassfile(testMarker, 0)
	for _, r := range rs {
		if r.Status == StatusFail {
			t.Errorf("%s 判 FAIL：%s", r.Check, r.Detail)
		}
	}
	for _, c := range []string{"avail", "crud", "roundtrip", "wrong-passphrase", "wrong-passphrase-empty", "tamper-ciphertext", "tamper-nonce", "tamper-swap-id", "tamper-check-block", "tamper-salt", "tamper-time", "bounds-before-argon2", "leak-file", "leak-tamper-errors", "cleanup"} {
		want(t, rs, c, StatusPass)
	}
	if exitCode(rs, map[string]bool{passfileID: true}) != 0 {
		t.Errorf("全部通过时应退出 0")
	}
}

func TestPassfileModeRejectsCandidateFlags(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run([]string{"-mode", "passfile", "-candidates", "native"}, &out, &errb); code != 2 {
		t.Errorf("-mode passfile 与 -candidates 同用应退出 2，得到 %d（stderr：%s）", code, errb.String())
	}
	errb.Reset()
	if code := run([]string{"-mode", "passfile", "-require", "native"}, &out, &errb); code != 2 {
		t.Errorf("-mode passfile 与 -require 同用应退出 2，得到 %d", code)
	}
}
