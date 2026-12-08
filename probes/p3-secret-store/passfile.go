package main

import (
	"bytes"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

// 候选 4：口令加密文件（无系统密钥库时的兜底）。Argon2id 从口令派生 32 字节密钥，XChaCha20-Poly1305 逐条加密。
//
// 文件格式、AAD、校验块与 kdf 上下限刻意与 Issue #36 的 M2.6 规格一致（M2.6a 将按它实现内核的 secrets 文件后端），
// 这样探针实测的就是将要落地的设计，而不是另一套临时格式。本文件只含探针需要的最小实现：
// 不处理并发（同一文件只有一个打开者）、不做目录 fsync、不读口令文件（口令由探针在进程内随机生成）。

const (
	pfVersion   = 1
	pfAlg       = "argon2id"
	pfSaltLen   = 32
	pfKeyLen    = chacha20poly1305.KeySize // 32
	pfCheckText = "duohelm.secrets.check.v1"
	pfAADPrefix = "duohelm.secrets.v1"
)

var (
	// errPFBadPassphrase：口令错误，或 kdf 在合法上下限内被篡改（二者在密码学上无法区分）。
	errPFBadPassphrase = errors.New("口令错误或 kdf 参数被篡改")
	// errPFCorrupted：文件结构 / 版本 / 算法 / 参数越界，或条目密文认证失败（被篡改）。
	errPFCorrupted = errors.New("口令文件已损坏或被篡改")
	// errPFPermissions：POSIX 上权限比 0600 更宽。
	errPFPermissions = errors.New("口令文件权限过宽")
)

// kdfParams 是 Argon2id 参数。
type kdfParams struct {
	Time      uint32
	MemoryKiB uint32
	Threads   uint32
}

func (p kdfParams) String() string {
	return fmt.Sprintf("m=%d MiB,t=%d,p=%d", p.MemoryKiB/1024, p.Time, p.Threads)
}

// kdfLimits 是打开文件时接受的 kdf 上下限（M2.6 规格：time 1–10；memory_kib 65536–1048576；threads 1–16；salt 16–64 字节）。
// 包级变量只是为了让单元测试把内存下限降下来；探针的实测始终使用默认值。
type kdfLimits struct {
	MinTime, MaxTime       uint32
	MinMemKiB, MaxMemKiB   uint32
	MinThreads, MaxThreads uint32
	MinSalt, MaxSalt       int
}

var pfLimits = kdfLimits{
	MinTime: 1, MaxTime: 10,
	MinMemKiB: 64 * 1024, MaxMemKiB: 1024 * 1024,
	MinThreads: 1, MaxThreads: 16,
	MinSalt: 16, MaxSalt: 64,
}

func (l kdfLimits) check(p kdfParams, saltLen int) error {
	switch {
	case p.Time < l.MinTime || p.Time > l.MaxTime:
		return fmt.Errorf("%w：time=%d 不在 %d–%d", errPFCorrupted, p.Time, l.MinTime, l.MaxTime)
	case p.MemoryKiB < l.MinMemKiB || p.MemoryKiB > l.MaxMemKiB:
		return fmt.Errorf("%w：memory_kib=%d 不在 %d–%d", errPFCorrupted, p.MemoryKiB, l.MinMemKiB, l.MaxMemKiB)
	case p.Threads < l.MinThreads || p.Threads > l.MaxThreads:
		return fmt.Errorf("%w：threads=%d 不在 %d–%d", errPFCorrupted, p.Threads, l.MinThreads, l.MaxThreads)
	case saltLen < l.MinSalt || saltLen > l.MaxSalt:
		return fmt.Errorf("%w：salt 长度 %d 不在 %d–%d", errPFCorrupted, saltLen, l.MinSalt, l.MaxSalt)
	}
	return nil
}

// deriveCalls 统计 Argon2 的调用次数：用来确定性地证明“越界参数在运行 Argon2 之前就被拒绝”，不靠墙钟。
var deriveCalls atomic.Int64

func deriveKey(pass, salt []byte, p kdfParams) []byte {
	deriveCalls.Add(1)
	return argon2.IDKey(pass, salt, p.Time, p.MemoryKiB, uint8(p.Threads), pfKeyLen)
}

type pfKDF struct {
	Alg       string `json:"alg"`
	Salt      []byte `json:"salt"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint32 `json:"threads"`
}

type pfBlob struct {
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

type pfFile struct {
	Version int               `json:"version"`
	KDF     pfKDF             `json:"kdf"`
	Check   pfBlob            `json:"check"`
	Entries map[string]pfBlob `json:"entries"`
}

func (f *pfFile) params() kdfParams {
	return kdfParams{Time: f.KDF.Time, MemoryKiB: f.KDF.MemoryKiB, Threads: f.KDF.Threads}
}

// checkAAD 按固定字段顺序拼出校验块的 AAD（不从文件重新序列化）：
// "duohelm.secrets.v1" ‖ 0x00 ‖ u32be(version) ‖ u32be(len(alg)) ‖ alg ‖ u32be(len(salt)) ‖ salt ‖ u32be(time) ‖ u32be(memory_kib) ‖ u32be(threads)。
func checkAAD(version int, alg string, salt []byte, p kdfParams) []byte {
	var b bytes.Buffer
	u32 := func(v uint32) { _ = binary.Write(&b, binary.BigEndian, v) }
	b.WriteString(pfAADPrefix)
	b.WriteByte(0)
	u32(uint32(version))
	u32(uint32(len(alg)))
	b.WriteString(alg)
	u32(uint32(len(salt)))
	b.Write(salt)
	u32(p.Time)
	u32(p.MemoryKiB)
	u32(p.Threads)
	return b.Bytes()
}

func seal(key, plain, aad []byte) (pfBlob, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return pfBlob{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return pfBlob{}, err
	}
	return pfBlob{Nonce: nonce, Ciphertext: aead.Seal(nil, nonce, plain, aad)}, nil
}

// open 解密一个条目。nonce 长度不对时 chacha20poly1305 的 Open 会 panic，所以先检查长度：被篡改的文件不能让进程崩溃。
func open(key []byte, b pfBlob, aad []byte) ([]byte, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, err
	}
	if len(b.Nonce) != aead.NonceSize() {
		return nil, fmt.Errorf("%w：nonce 长度 %d，应为 %d", errPFCorrupted, len(b.Nonce), aead.NonceSize())
	}
	if len(b.Ciphertext) < aead.Overhead() {
		return nil, fmt.Errorf("%w：密文过短", errPFCorrupted)
	}
	pt, err := aead.Open(nil, b.Nonce, b.Ciphertext, aad)
	if err != nil {
		return nil, errors.New("认证失败")
	}
	return pt, nil
}

// passFile 是一个已解锁的口令文件。
type passFile struct {
	path string
	key  []byte
	f    pfFile
}

// createPassFile 新建口令文件并立即写入校验块（即使还没有任何条目）。path 已存在则报错。
func createPassFile(path string, pass []byte, p kdfParams) (*passFile, error) {
	if err := pfLimits.check(p, pfSaltLen); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(path); err == nil {
		return nil, fmt.Errorf("%s 已存在", path)
	}
	salt := make([]byte, pfSaltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, err
	}
	key := deriveKey(pass, salt, p)
	chk, err := seal(key, []byte(pfCheckText), checkAAD(pfVersion, pfAlg, salt, p))
	if err != nil {
		return nil, err
	}
	pf := &passFile{path: path, key: key, f: pfFile{
		Version: pfVersion,
		KDF:     pfKDF{Alg: pfAlg, Salt: salt, Time: p.Time, MemoryKiB: p.MemoryKiB, Threads: p.Threads},
		Check:   chk,
		Entries: map[string]pfBlob{},
	}}
	if err := pf.save(); err != nil {
		return nil, err
	}
	return pf, nil
}

// openPassFile 打开并解锁。错误分类：权限过宽 → errPFPermissions；结构 / 版本 / 算法 / 参数越界（在运行 Argon2 之前检查）→ errPFCorrupted；
// 校验块认证失败 → errPFBadPassphrase。
func openPassFile(path string, pass []byte) (*passFile, error) {
	if runtime.GOOS != "windows" {
		st, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		if st.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%w：%v", errPFPermissions, st.Mode().Perm())
		}
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f pfFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("%w：JSON 解析失败", errPFCorrupted)
	}
	if f.Version != pfVersion {
		return nil, fmt.Errorf("%w：version=%d", errPFCorrupted, f.Version)
	}
	if f.KDF.Alg != pfAlg {
		return nil, fmt.Errorf("%w：alg=%q", errPFCorrupted, f.KDF.Alg)
	}
	p := f.params()
	if err := pfLimits.check(p, len(f.KDF.Salt)); err != nil {
		return nil, err
	}
	key := deriveKey(pass, f.KDF.Salt, p)
	pt, err := open(key, f.Check, checkAAD(f.Version, f.KDF.Alg, f.KDF.Salt, p))
	if err != nil || subtle.ConstantTimeCompare(pt, []byte(pfCheckText)) != 1 {
		// 结构性错误（nonce 长度等）也归为口令错误之外的损坏：区分开，其余一律按口令错误。
		if err != nil && errors.Is(err, errPFCorrupted) {
			return nil, err
		}
		return nil, errPFBadPassphrase
	}
	if f.Entries == nil {
		f.Entries = map[string]pfBlob{}
	}
	return &passFile{path: path, key: key, f: f}, nil
}

func (pf *passFile) Set(id string, value []byte) error {
	b, err := seal(pf.key, value, []byte(id))
	if err != nil {
		return err
	}
	pf.f.Entries[id] = b
	return pf.save()
}

func (pf *passFile) Get(id string) ([]byte, error) {
	b, ok := pf.f.Entries[id]
	if !ok {
		return nil, ErrNotFound
	}
	pt, err := open(pf.key, b, []byte(id))
	if err != nil {
		if errors.Is(err, errPFCorrupted) {
			return nil, err
		}
		return nil, fmt.Errorf("%w：条目解密失败", errPFCorrupted)
	}
	return pt, nil
}

func (pf *passFile) Delete(id string) error {
	if _, ok := pf.f.Entries[id]; !ok {
		return ErrNotFound
	}
	delete(pf.f.Entries, id)
	return pf.save()
}

// Close 尽力清零内存里的派生密钥。
func (pf *passFile) Close() error {
	for i := range pf.key {
		pf.key[i] = 0
	}
	return nil
}

// save 用“同目录临时文件 + fsync + 原子重命名”写入，文件权限 0600。
func (pf *passFile) save() error {
	raw, err := json.MarshalIndent(pf.f, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(pf.path, raw)
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".secrets-*.tmp") // CreateTemp 在 POSIX 上创建 0600 文件
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(name)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// passFileStore 把 *passFile 适配成探针通用的 Store，用来复用 checks.go 里的写 / 读 / 覆盖 / 删 / 大小 / 条目名检查。
type passFileStore struct{ pf *passFile }

func (s passFileStore) Set(account string, value []byte) error { return s.pf.Set(account, value) }
func (s passFileStore) Get(account string) ([]byte, error)     { return s.pf.Get(account) }
func (s passFileStore) Delete(account string) error            { return s.pf.Delete(account) }
func (s passFileStore) Close() error                           { return s.pf.Close() }
