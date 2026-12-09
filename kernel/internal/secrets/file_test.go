package secrets

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
)

func TestCRUD(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	ctx := context.Background()

	if _, err := s.Get(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get 不存在的条目: %v", err)
	}
	if err := s.Delete(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Delete 不存在的条目: %v", err)
	}

	e.mustSet(s, "alpha", "v1")
	e.mustSet(s, "beta.key-2", "second")
	if got, err := s.Get(ctx, "alpha"); err != nil || string(got) != "v1" {
		t.Fatalf("Get alpha = %q, %v", got, err)
	}
	e.mustSet(s, "alpha", "v2") // 覆盖
	if got, _ := s.Get(ctx, "alpha"); string(got) != "v2" {
		t.Errorf("覆盖后 alpha = %q", got)
	}

	// 重新打开（同一口令）：数据持久化。
	_ = s.Close()
	s2 := e.mustOpen()
	if got, err := s2.Get(ctx, "alpha"); err != nil || string(got) != "v2" {
		t.Errorf("重开后 alpha = %q, %v", got, err)
	}
	if got, err := s2.Get(ctx, "beta.key-2"); err != nil || string(got) != "second" {
		t.Errorf("重开后 beta = %q, %v", got, err)
	}
	if err := s2.Delete(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Get(ctx, "alpha"); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后 Get: %v", err)
	}
	_ = s2.Close()
	s3 := e.mustOpen()
	if _, err := s3.Get(ctx, "alpha"); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除持久化后重开 Get: %v", err)
	}
	if got, _ := s3.Get(ctx, "beta.key-2"); string(got) != "second" {
		t.Errorf("删除 alpha 不应影响 beta：%q", got)
	}
	// 目录里不应遗留临时文件。
	ents, err := os.ReadDir(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, ent := range ents {
		if ent.Name() != "secrets.enc" {
			t.Errorf("数据目录里有多余文件 %q", ent.Name())
		}
	}
}

// 首次创建就写入 check 块（即使没有任何条目），文件格式符合规格。
func TestCreateWritesCheckBlockAndFormat(t *testing.T) {
	e := newEnv(t)
	e.mustOpen()

	var m map[string]json.RawMessage
	if err := json.Unmarshal(e.readRaw(), &m); err != nil {
		t.Fatal(err)
	}
	if len(m) != 4 {
		t.Errorf("顶层字段应恰为 version/kdf/check/entries，实际 %d 个：%v", len(m), keysOf(m))
	}
	for _, k := range []string{"version", "kdf", "check", "entries"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("缺少顶层字段 %q", k)
		}
	}
	if string(m["version"]) != "1" {
		t.Errorf("version = %s", m["version"])
	}
	if got := strings.Join(strings.Fields(string(m["entries"])), ""); got != "{}" {
		t.Errorf("空库的 entries 应是 {}，实际 %s", got)
	}
	var kdf map[string]json.RawMessage
	if err := json.Unmarshal(m["kdf"], &kdf); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"alg", "salt", "time", "memory_kib", "threads"} {
		if _, ok := kdf[k]; !ok {
			t.Errorf("kdf 缺少 %q", k)
		}
	}
	var f fileFormat
	if err := json.Unmarshal(e.readRaw(), &f); err != nil {
		t.Fatal(err)
	}
	if f.KDF.Alg != "argon2id" || len(f.KDF.Salt) != 32 || len(f.Check.Nonce) != 24 || len(f.Check.Ciphertext) != len(checkPlaintext)+16 {
		t.Errorf("文件内容异常：alg=%q salt=%d nonce=%d ct=%d", f.KDF.Alg, len(f.KDF.Salt), len(f.Check.Nonce), len(f.Check.Ciphertext))
	}
	// 空库换口令必须能发现：见 TestWrongPassphrase。
}

func keysOf(m map[string]json.RawMessage) []string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	return ks
}

// 固定向量：AAD 按固定二进制顺序由代码拼出。期望值在这里手工逐段写出，独立于实现。
func TestCheckAADGolden(t *testing.T) {
	salt := make([]byte, 16)
	for i := range salt {
		salt[i] = byte(i)
	}
	got := checkAAD(1, "argon2id", salt, kdfParams{Time: 3, MemoryKiB: 131072, Threads: 4})
	want := hex.EncodeToString([]byte("duohelm.secrets.v1")) + // 前缀
		"00" + // 0x00
		"00000001" + // version
		"00000008" + "6172676f6e326964" + // len(alg) ‖ "argon2id"
		"00000010" + "000102030405060708090a0b0c0d0e0f" + // len(salt) ‖ salt
		"00000003" + "00020000" + "00000004" // time ‖ memory_kib ‖ threads
	if hex.EncodeToString(got) != want {
		t.Errorf("checkAAD =\n%x\n期望\n%s", got, want)
	}
}

func TestWrongPassphrase(t *testing.T) {
	for _, withEntry := range []bool{false, true} {
		t.Run(fmt.Sprintf("含条目=%v", withEntry), func(t *testing.T) {
			e := newEnv(t)
			s := e.mustOpen()
			if withEntry {
				e.mustSet(s, "k", "v")
			}
			_ = s.Close()

			e.writePass("some other passphrase\n")
			got, err := e.open()
			if !errors.Is(err, ErrBadPassphrase) {
				t.Fatalf("错误口令: 期望 ErrBadPassphrase，实际 %v", err)
			}
			if errors.Is(err, ErrCorrupted) {
				t.Error("错误口令不应同时判为 ErrCorrupted")
			}
			if got != nil {
				t.Error("失败时不应返回 Store")
			}
			// 正确口令仍可打开：失败的尝试没有改动文件。
			e.writePass("correct horse battery staple\n")
			e.mustOpen()
		})
	}
}

// 密文被篡改：Open 认证全部条目，任何一条失败即 ErrCorrupted，不返回任何数据。
func TestTamperedEntryIsCorrupted(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "a", "va")
	e.mustSet(s, "b", "vb")
	_ = s.Close()

	e.mutate(func(m map[string]any) {
		ent := sub(sub(m, "entries"), "a")
		ent["ciphertext"] = flipBase64(ent["ciphertext"].(string))
	})
	got, err := e.open()
	if !errors.Is(err, ErrCorrupted) {
		t.Fatalf("期望 ErrCorrupted，实际 %v", err)
	}
	if errors.Is(err, ErrBadPassphrase) {
		t.Error("条目密文被篡改不应判为口令错误")
	}
	if got != nil {
		t.Error("失败时不应返回 Store（不返回部分数据）")
	}
}

// Get 对单条仍会重新认证（纵深防御）：Open 之后内存里的条目被改坏，Get 返回 ErrCorrupted。
func TestGetAuthenticatesEachEntry(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "a", "va")
	e.mustSet(s, "b", "vb")

	s.mu.Lock()
	ent := s.f.Entries["a"]
	ct := append([]byte(nil), ent.Ciphertext...)
	ct[0] ^= 1
	s.f.Entries["a"] = blob{Nonce: ent.Nonce, Ciphertext: ct}
	s.mu.Unlock()

	got, err := s.Get(context.Background(), "a")
	if !errors.Is(err, ErrCorrupted) || got != nil {
		t.Errorf("Get 被改坏的条目 = %q, %v", got, err)
	}
	if got, err := s.Get(context.Background(), "b"); err != nil || string(got) != "vb" {
		t.Errorf("未被改动的条目应可读：%q, %v", got, err)
	}
}

// 跨 id 挪用密文：AAD 绑定了条目 id，挪到另一个 id 下认证失败。
func TestCrossIDCiphertextMoveIsCorrupted(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "a", "value-a")
	e.mustSet(s, "b", "value-b")
	_ = s.Close()

	t.Run("互换", func(t *testing.T) {
		e.mutate(func(m map[string]any) {
			ents := sub(m, "entries")
			ents["a"], ents["b"] = ents["b"], ents["a"]
		})
		if _, err := e.open(); !errors.Is(err, ErrCorrupted) {
			t.Fatalf("期望 ErrCorrupted，实际 %v", err)
		}
	})
	t.Run("复制到新 id", func(t *testing.T) {
		// 先还原文件，再把 a 的密文复制到新 id c 下。
		e2 := newEnv(t)
		s2 := e2.mustOpen()
		e2.mustSet(s2, "a", "value-a")
		_ = s2.Close()
		e2.mutate(func(m map[string]any) {
			ents := sub(m, "entries")
			ents["c"] = ents["a"]
		})
		if _, err := e2.open(); !errors.Is(err, ErrCorrupted) {
			t.Fatalf("期望 ErrCorrupted，实际 %v", err)
		}
	})
}

// version / alg / kdf 越界或结构异常：在运行 Argon2 之前就返回 ErrCorrupted。
func TestOutOfBoundsRejectedBeforeArgon2(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"version=0", func(m map[string]any) { m["version"] = 0 }},
		{"version=2", func(m map[string]any) { m["version"] = 2 }},
		{"version 缺失", func(m map[string]any) { delete(m, "version") }},
		{"alg=argon2i", func(m map[string]any) { sub(m, "kdf")["alg"] = "argon2i" }},
		{"alg 大小写", func(m map[string]any) { sub(m, "kdf")["alg"] = "Argon2id" }},
		{"alg 为空", func(m map[string]any) { sub(m, "kdf")["alg"] = "" }},
		{"time=0", func(m map[string]any) { sub(m, "kdf")["time"] = 0 }},
		{"time=11", func(m map[string]any) { sub(m, "kdf")["time"] = 11 }},
		{"time 为负", func(m map[string]any) { sub(m, "kdf")["time"] = -1 }},
		{"time 超过 uint32", func(m map[string]any) { sub(m, "kdf")["time"] = json.Number("4294967297") }},
		{"memory_kib 低于下限", func(m map[string]any) { sub(m, "kdf")["memory_kib"] = 63 }},
		{"memory_kib 超过 1GiB", func(m map[string]any) { sub(m, "kdf")["memory_kib"] = 1048577 }},
		{"memory_kib 巨大", func(m map[string]any) { sub(m, "kdf")["memory_kib"] = json.Number("4294967295") }},
		{"threads=0", func(m map[string]any) { sub(m, "kdf")["threads"] = 0 }},
		{"threads=17", func(m map[string]any) { sub(m, "kdf")["threads"] = 17 }},
		{"salt 15 字节", func(m map[string]any) { sub(m, "kdf")["salt"] = base64.StdEncoding.EncodeToString(make([]byte, 15)) }},
		{"salt 65 字节", func(m map[string]any) { sub(m, "kdf")["salt"] = base64.StdEncoding.EncodeToString(make([]byte, 65)) }},
		{"salt 为空", func(m map[string]any) { sub(m, "kdf")["salt"] = "" }},
		{"salt 非法 base64", func(m map[string]any) { sub(m, "kdf")["salt"] = "***" }},
		{"kdf 缺失", func(m map[string]any) { delete(m, "kdf") }},
		{"check 缺失", func(m map[string]any) { delete(m, "check") }},
		{"check nonce 过短", func(m map[string]any) { sub(m, "check")["nonce"] = base64.StdEncoding.EncodeToString(make([]byte, 12)) }},
		{"check nonce 过长", func(m map[string]any) { sub(m, "check")["nonce"] = base64.StdEncoding.EncodeToString(make([]byte, 25)) }},
		{"check 密文过短", func(m map[string]any) {
			sub(m, "check")["ciphertext"] = base64.StdEncoding.EncodeToString(make([]byte, 15))
		}},
		{"未知顶层字段", func(m map[string]any) { m["extra"] = 1 }},
		{"未知 kdf 字段", func(m map[string]any) { sub(m, "kdf")["extra"] = 1 }},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.mustOpen()
			e.rec.calls.Store(0)
			e.mutate(c.mutate)
			s, err := e.open()
			if !errors.Is(err, ErrCorrupted) {
				t.Fatalf("期望 ErrCorrupted，实际 %v", err)
			}
			if s != nil {
				t.Error("失败时不应返回 Store")
			}
			if n := e.rec.calls.Load(); n != 0 {
				t.Errorf("越界参数必须在运行 Argon2 之前被拒绝，但 Argon2 被调用了 %d 次", n)
			}
		})
	}
}

// 非 JSON 的文件内容同样 ErrCorrupted、不跑 Argon2，且**不会被当作“文件不存在”而覆盖**。
func TestGarbageFileIsCorruptedAndNotOverwritten(t *testing.T) {
	cases := map[string]string{
		"空文件":          "",
		"随机文本":         "not json at all",
		"JSON 数组":      "[]",
		"JSON 之后有多余内容": `{"version":1} {"version":1}`,
		"截断":           `{"version":1,"kdf":{"alg":"argon2id"`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if err := os.WriteFile(e.path(), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := e.open()
			if !errors.Is(err, ErrCorrupted) {
				t.Fatalf("期望 ErrCorrupted，实际 %v", err)
			}
			if s != nil {
				t.Error("失败时不应返回 Store")
			}
			if n := e.rec.calls.Load(); n != 0 {
				t.Errorf("Argon2 被调用了 %d 次", n)
			}
			if got := string(e.readRaw()); got != content {
				t.Errorf("损坏的文件被改写了：%q", got)
			}
		})
	}
}

// 在合法上下限内篡改 kdf（salt、time、memory_kib、threads）：无法与错误口令区分，返回 ErrBadPassphrase。
func TestInRangeKDFTamperIsBadPassphrase(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(m map[string]any)
	}{
		{"salt 改一位", func(m map[string]any) {
			k := sub(m, "kdf")
			k["salt"] = flipBase64(k["salt"].(string))
		}},
		{"time 1→2", func(m map[string]any) { sub(m, "kdf")["time"] = 2 }},
		{"memory_kib 64→65", func(m map[string]any) { sub(m, "kdf")["memory_kib"] = 65 }},
		{"threads 1→2", func(m map[string]any) { sub(m, "kdf")["threads"] = 2 }},
		{"check 密文被篡改", func(m map[string]any) {
			c := sub(m, "check")
			c["ciphertext"] = flipBase64(c["ciphertext"].(string))
		}},
		{"check nonce 被篡改", func(m map[string]any) {
			c := sub(m, "check")
			c["nonce"] = flipBase64(c["nonce"].(string))
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			s := e.mustOpen()
			e.mustSet(s, "k", "v")
			_ = s.Close()
			e.rec.calls.Store(0)
			e.mutate(c.mutate)
			got, err := e.open()
			if !errors.Is(err, ErrBadPassphrase) {
				t.Fatalf("期望 ErrBadPassphrase，实际 %v", err)
			}
			if errors.Is(err, ErrCorrupted) {
				t.Error("合法范围内篡改 kdf 不应判为 ErrCorrupted（二者无法区分）")
			}
			if got != nil {
				t.Error("失败时不应返回 Store")
			}
			if n := e.rec.calls.Load(); n != 1 {
				t.Errorf("在合法范围内应恰好运行一次 Argon2，实际 %d 次", n)
			}
		})
	}
}

// 空库也会校验 version 与 kdf：因为 check 块在首次创建时就写入并绑定了它们。
func TestEmptyStoreBindsKDFParams(t *testing.T) {
	e := newEnv(t)
	e.mustOpen() // 空库
	e.mutate(func(m map[string]any) { sub(m, "kdf")["time"] = 2 })
	if _, err := e.open(); !errors.Is(err, ErrBadPassphrase) {
		t.Fatalf("空库篡改 time: 期望 ErrBadPassphrase，实际 %v", err)
	}
}

// nonce 长度错误必须返回 ErrCorrupted 而不是 panic（chacha20poly1305.Open 遇到错误长度的 nonce 会 panic）。
func TestBadNonceLengthIsCorruptedNotPanic(t *testing.T) {
	for _, n := range []int{0, 1, 12, 23, 25, 64} {
		t.Run(fmt.Sprintf("nonce=%d", n), func(t *testing.T) {
			e := newEnv(t)
			s := e.mustOpen()
			e.mustSet(s, "k", "v")
			_ = s.Close()
			e.mutate(func(m map[string]any) {
				sub(sub(m, "entries"), "k")["nonce"] = base64.StdEncoding.EncodeToString(make([]byte, n))
			})
			if _, err := e.open(); !errors.Is(err, ErrCorrupted) {
				t.Fatalf("Open: 期望 ErrCorrupted，实际 %v", err)
			}
		})
	}
	t.Run("Get 路径", func(t *testing.T) {
		e := newEnv(t)
		s := e.mustOpen()
		e.mustSet(s, "k", "v")
		s.mu.Lock()
		ent := s.f.Entries["k"]
		s.f.Entries["k"] = blob{Nonce: ent.Nonce[:5], Ciphertext: ent.Ciphertext}
		s.mu.Unlock()
		if _, err := s.Get(context.Background(), "k"); !errors.Is(err, ErrCorrupted) {
			t.Errorf("Get: 期望 ErrCorrupted，实际 %v", err)
		}
	})
	t.Run("条目缺失字段为 null", func(t *testing.T) {
		e := newEnv(t)
		s := e.mustOpen()
		e.mustSet(s, "k", "v")
		_ = s.Close()
		e.mutate(func(m map[string]any) { sub(m, "entries")["k"] = nil })
		if _, err := e.open(); !errors.Is(err, ErrCorrupted) {
			t.Errorf("期望 ErrCorrupted，实际 %v", err)
		}
	})
}

// 写盘失败时内存与磁盘都保持旧状态（先写盘，成功后才替换内存）。
func TestPersistFailureLeavesStateUnchanged(t *testing.T) {
	e := newEnv(t)
	failing := false
	e.deps.writeFile = func(path string, data []byte) error {
		if failing {
			return errors.New("注入的写失败")
		}
		return writeFileAtomic(path, data)
	}
	s := e.mustOpen()
	e.mustSet(s, "k", "old")
	before := e.readRaw()

	failing = true
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("new")); err == nil {
		t.Error("Set 应返回写失败")
	}
	if err := s.Set(ctx, "other", []byte("x")); err == nil {
		t.Error("Set 应返回写失败")
	}
	if err := s.Delete(ctx, "k"); err == nil {
		t.Error("Delete 应返回写失败")
	}
	failing = false

	if got, err := s.Get(ctx, "k"); err != nil || string(got) != "old" {
		t.Errorf("写失败后 k = %q, %v，应仍为 old", got, err)
	}
	if _, err := s.Get(ctx, "other"); !errors.Is(err, ErrNotFound) {
		t.Errorf("写失败的 Set 不应留下条目：%v", err)
	}
	if !bytes.Equal(e.readRaw(), before) {
		t.Error("写失败后磁盘内容被改变")
	}
}

func TestContextCanceledIsHonoured(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	before := e.readRaw()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := s.Set(ctx, "k", []byte("x")); !errors.Is(err, context.Canceled) {
		t.Errorf("Set: %v", err)
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("Get: %v", err)
	}
	if err := s.Delete(ctx, "k"); !errors.Is(err, context.Canceled) {
		t.Errorf("Delete: %v", err)
	}
	if !bytes.Equal(e.readRaw(), before) {
		t.Error("已取消的调用改动了文件")
	}
}

// Close：尽力清零派生密钥，之后所有操作返回 ErrClosed；幂等。
func TestCloseZeroesKeyAndRejectsFurtherUse(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	key := e.rec.lastKey
	if len(key) != 32 || allZero(key) {
		t.Fatal("测试前提不成立：应捕获到非零的 32 字节派生密钥")
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("Close 应幂等：%v", err)
	}
	for _, b := range key {
		if b != 0 {
			t.Fatal("Close 后派生密钥未被清零")
		}
	}
	ctx := context.Background()
	if err := s.Set(ctx, "k", []byte("x")); !errors.Is(err, ErrClosed) {
		t.Errorf("Set: %v", err)
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Get: %v", err)
	}
	if err := s.Delete(ctx, "k"); !errors.Is(err, ErrClosed) {
		t.Errorf("Delete: %v", err)
	}
}

// 失败路径与成功路径都会清零内存里的口令缓冲区。
func TestPassphraseBufferZeroedAfterOpen(t *testing.T) {
	e := newEnv(t)
	e.mustOpen() // 创建路径
	if !allZero(e.rec.lastPass) || len(e.rec.lastPass) == 0 {
		t.Errorf("创建路径：口令缓冲区未被清零：%q", e.rec.lastPass)
	}
	e.rec.lastPass = nil
	e.mustOpen() // 解锁路径
	if len(e.rec.lastPass) == 0 || !allZero(e.rec.lastPass) {
		t.Errorf("解锁路径：口令缓冲区未被清零：%q", e.rec.lastPass)
	}
	e.rec.lastPass = nil
	e.writePass("wrong\n")
	if _, err := e.open(); !errors.Is(err, ErrBadPassphrase) {
		t.Fatal(err)
	}
	if len(e.rec.lastPass) == 0 || !allZero(e.rec.lastPass) {
		t.Errorf("口令错误路径：口令缓冲区未被清零：%q", e.rec.lastPass)
	}
}

// 唯一哨兵值（密钥值与口令）不得出现在任何错误文本、日志输出与落盘文件里（明文与 base64 形式）。
func TestSentinelNeverLeaks(t *testing.T) {
	e := newEnv(t)
	e.writePass(sentinelPass + "\n")

	var logBuf syncBuffer
	oldDefault := slog.Default()
	oldFlags, oldPrefix := log.Flags(), log.Prefix()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(oldDefault)
		log.SetOutput(os.Stderr)
		log.SetFlags(oldFlags)
		log.SetPrefix(oldPrefix)
	})
	// 先确认捕获确实生效，避免“什么都没捕获所以什么都没泄露”的空检查。
	slog.Info("canary-4e1f")
	log.Print("canary-log-9a2c")
	if out := logBuf.String(); !strings.Contains(out, "canary-4e1f") || !strings.Contains(out, "canary-log-9a2c") {
		t.Fatalf("日志捕获未生效：%q", out)
	}

	var errTexts []string
	note := func(err error) {
		if err != nil {
			errTexts = append(errTexts, err.Error())
		}
	}

	ctx := context.Background()
	s := e.mustOpen()
	note(s.Set(ctx, "tok", []byte(sentinelValue)))
	note(s.Set(ctx, "Upper-"+sentinelValue[:8], []byte(sentinelValue))) // 非法 id
	note(s.Set(ctx, "big", append([]byte(sentinelValue), make([]byte, MaxValueSize)...)))
	got, err := s.Get(ctx, "tok")
	if err != nil || string(got) != sentinelValue {
		t.Fatalf("Get = %q, %v", got, err)
	}
	_, err = s.Get(ctx, "nope")
	note(err)
	note(s.Delete(ctx, "nope"))
	_ = s.Close()
	note(s.Set(ctx, "tok", []byte(sentinelValue))) // ErrClosed

	// 错误口令：口令文件里是另一个哨兵形态的内容。
	e.writePass(sentinelPass + "-wrong\n")
	_, err = e.open()
	note(err)
	e.writePass(sentinelPass + "\n")

	// 篡改条目、kdf 越界、垃圾文件。
	e.mutate(func(m map[string]any) {
		c := sub(sub(m, "entries"), "tok")
		c["ciphertext"] = flipBase64(c["ciphertext"].(string))
	})
	_, err = e.open()
	note(err)
	e.mutate(func(m map[string]any) { sub(m, "kdf")["time"] = 99 })
	_, err = e.open()
	note(err)
	if err := os.WriteFile(e.path(), []byte(sentinelValue+sentinelPass), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = e.open()
	note(err)

	if len(errTexts) < 8 {
		t.Fatalf("应收集到足够多的错误文本，实际 %d 条", len(errTexts))
	}
	needles := func(s string) []string {
		return []string{s, base64.StdEncoding.EncodeToString([]byte(s)), hex.EncodeToString([]byte(s))}
	}
	all := append(needles(sentinelValue), needles(sentinelPass)...)
	// 垃圾文件那一步是测试自己把哨兵写进了文件，随后该文件不再检查；错误文本与日志仍须干净。
	for _, text := range append(errTexts, logBuf.String()) {
		for _, n := range all {
			if strings.Contains(text, n) {
				t.Errorf("敏感哨兵出现在错误或日志中：%q 含 %q", text, n)
			}
		}
	}
	// 重新创建一个干净的库，检查落盘内容不含明文（也不含口令）。
	e2 := newEnv(t)
	e2.writePass(sentinelPass + "\n")
	s2 := e2.mustOpen()
	e2.mustSet(s2, "tok", sentinelValue)
	raw := e2.readRaw()
	for _, n := range all {
		if bytes.Contains(raw, []byte(n)) {
			t.Errorf("敏感哨兵（%.12q…）出现在 secrets.enc 里", n)
		}
	}
	if out := logBuf.String(); strings.Contains(out, sentinelValue) || strings.Contains(out, sentinelPass) {
		t.Error("日志含哨兵")
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestConcurrentUse(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	ctx := context.Background()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id := fmt.Sprintf("k%d", i)
			for j := range 5 {
				v := fmt.Sprintf("v%d-%d", i, j)
				if err := s.Set(ctx, id, []byte(v)); err != nil {
					t.Errorf("Set: %v", err)
					return
				}
				if got, err := s.Get(ctx, id); err != nil || string(got) != v {
					t.Errorf("Get(%s) = %q, %v", id, got, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	_ = s.Close()
	s2 := e.mustOpen()
	for i := range 8 {
		if got, err := s2.Get(ctx, fmt.Sprintf("k%d", i)); err != nil || string(got) != fmt.Sprintf("v%d-4", i) {
			t.Errorf("重开后 k%d = %q, %v", i, got, err)
		}
	}
}

// 唯一一个走真实 Argon2id 参数与生产上下限的测试：创建、重开、错误口令。
func TestOpenRealKDFParams(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	opts := e.options()

	s, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, "real", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if c, ok := s.(interface{ Close() error }); ok {
		_ = c.Close()
	} else {
		t.Error("文件后端应实现 io.Closer")
	}
	var f fileFormat
	if err := json.Unmarshal(e.readRaw(), &f); err != nil {
		t.Fatal(err)
	}
	if f.Version != 1 || f.KDF.Alg != "argon2id" || f.KDF.MemoryKiB != 131072 || f.KDF.Time != 3 || f.KDF.Threads != 4 || len(f.KDF.Salt) != 32 {
		t.Errorf("新建文件的 kdf 参数应为 131072/3/4/salt32，实际 %+v", f.KDF)
	}

	s2, err := Open(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s2.Get(ctx, "real"); err != nil || string(got) != "v" {
		t.Errorf("重开 Get = %q, %v", got, err)
	}
	if c, ok := s2.(interface{ Close() error }); ok {
		_ = c.Close()
	}
	e.writePass("not the passphrase\n")
	if _, err := Open(ctx, opts); !errors.Is(err, ErrBadPassphrase) {
		t.Errorf("错误口令: %v", err)
	}
	// 生产上下限下，用快速参数创建的文件（内存低于 64 MiB）被判为越界，且不运行 Argon2。
	e2 := newEnv(t)
	e2.mustOpen()
	prod := e2.deps
	prod.limits = productionDeps().limits
	e2.rec.calls.Store(0)
	if _, err := openFile(ctx, e2.options(), prod); !errors.Is(err, ErrCorrupted) {
		t.Errorf("低于生产内存下限: 期望 ErrCorrupted，实际 %v", err)
	}
	if n := e2.rec.calls.Load(); n != 0 {
		t.Errorf("Argon2 被调用了 %d 次", n)
	}
}

// 异常大的 secrets.enc 在 JSON 解析与 Argon2 之前就被拒绝，且不被改写。
func TestOversizedFileIsCorrupted(t *testing.T) {
	for name, size := range map[string]int{"总长恰超上限": maxSecretsFileSize, "远超上限": 2*maxSecretsFileSize + 7} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s0 := e.mustOpen()
			e.mustSet(s0, "k", "v")
			_ = s0.Close()
			// 合法密钥库 + 尾部空白撑过上限：JSON 解码器接受尾部空白，所以没有大小上限时它能被正常打开，
			// 用例因此真正依赖大小检查（而不是靠 JSON 解析失败碰巧返回 ErrCorrupted）。
			content := append(e.readRaw(), bytes.Repeat([]byte{' '}, size)...)
			if err := os.WriteFile(e.path(), content, 0o600); err != nil {
				t.Fatal(err)
			}
			e.rec.calls.Store(0)
			s, err := e.open()
			if !errors.Is(err, ErrCorrupted) || s != nil {
				t.Fatalf("期望 ErrCorrupted，实际 %v", err)
			}
			if n := e.rec.calls.Load(); n != 0 {
				t.Errorf("Argon2 被调用了 %d 次", n)
			}
			if got := e.readRaw(); len(got) != len(content) {
				t.Errorf("文件被改写：长度 %d → %d", len(content), len(got))
			}
		})
	}
}

// 写入同样受大小上限约束：会让文件超过上限的 Set 被拒绝，内存与磁盘保持旧状态。
func TestSetRejectsWhenFileWouldExceedLimit(t *testing.T) {
	e := newEnv(t)
	s := e.mustOpen()
	e.mustSet(s, "k", "v")
	before := e.readRaw()

	s.mu.Lock()
	next := make(map[string]blob, 2)
	for k, v := range s.f.Entries {
		next[k] = v
	}
	next["filler"] = blob{Nonce: make([]byte, 24), Ciphertext: make([]byte, maxSecretsFileSize)} // base64 后必然超限
	s.f.Entries = next
	s.mu.Unlock()

	err := s.Set(context.Background(), "other", []byte("x"))
	if !errors.Is(err, ErrInvalidArgument) {
		t.Fatalf("期望 ErrInvalidArgument，实际 %v", err)
	}
	if !bytes.Equal(e.readRaw(), before) {
		t.Error("被拒绝的 Set 改动了磁盘")
	}
}

// 条目 key 不是合法 id（本包不会写出的形态）：说明文件被改过，Open 在运行 Argon2 之前返回 ErrCorrupted。
func TestInvalidEntryIDIsCorrupted(t *testing.T) {
	bad := map[string]string{
		"含大写":       "Upper",
		"空串":        "",
		"含空格":       "a b",
		"以点开头":      ".x",
		"超长 129 字节": strings.Repeat("a", MaxIDLen+1),
		"非 ASCII":   "密钥",
	}
	for name, id := range bad {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			s := e.mustOpen()
			e.mustSet(s, "good", "v")
			_ = s.Close()
			e.rec.calls.Store(0)
			e.mutate(func(m map[string]any) {
				ents := sub(m, "entries")
				ents[id] = ents["good"]
			})
			got, err := e.open()
			if !errors.Is(err, ErrCorrupted) || got != nil {
				t.Fatalf("期望 ErrCorrupted，实际 %v", err)
			}
			if n := e.rec.calls.Load(); n != 0 {
				t.Errorf("Argon2 被调用了 %d 次", n)
			}
		})
	}
}
