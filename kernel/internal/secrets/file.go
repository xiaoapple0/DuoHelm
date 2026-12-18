package secrets

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
)

// 文件格式（JSON，<数据目录>/secrets.enc）：
//
//	{"version":1,
//	 "kdf":{"alg":"argon2id","salt":<base64>,"time":3,"memory_kib":131072,"threads":4},
//	 "check":{"nonce":<base64>,"ciphertext":<base64>},
//	 "entries":{"<id>":{"nonce":<base64>,"ciphertext":<base64>}}}
//
// 每个条目用 XChaCha20-Poly1305 加密，AAD 是条目 id 的 UTF-8 字节（防止把一条密文挪到另一个 id 下）。
// check 块在文件首次创建时就写入（即使还没有条目）：明文固定为 checkPlaintext，AAD 由 checkAAD 按固定字段
// 顺序拼出（不从文件重新序列化），把 version 与 kdf 参数绑定进认证，所以空库也能发现错误口令。
const (
	formatVersion = 1
	kdfAlgArgon2  = "argon2id"

	// 新建文件使用的 Argon2id 参数与盐长度（P3 门禁结论，Maintainer 已确认），必须落在下面的上下限内。
	defaultKDFTime      = 3
	defaultKDFMemoryKiB = 131072 // 128 MiB
	defaultKDFThreads   = 4
	saltLen             = 32
	derivedKeyLen       = chacha20poly1305.KeySize // 32

	// 打开文件时接受的 kdf 上下限：在运行 Argon2 之前检查，防止被篡改成超大参数造成资源耗尽。
	minKDFTime, maxKDFTime           = 1, 10
	minKDFMemoryKiB, maxKDFMemoryKiB = 65536, 1048576 // 64 MiB – 1 GiB
	minKDFThreads, maxKDFThreads     = 1, 16
	minSaltLen, maxSaltLen           = 16, 64

	// maxSecretsFileSize 是 secrets.enc 的大小上限（16 MiB，约可容纳数千个满长度条目）：
	// 读取与写入共用它，防止异常大的文件在 JSON 解析前耗尽内存。
	maxSecretsFileSize = 16 << 20

	checkPlaintext = "duohelm.secrets.check.v1"
	aadPrefix      = "duohelm.secrets.v1"
)

type kdfParams struct {
	Time      uint32
	MemoryKiB uint32
	Threads   uint32
}

// kdfLimits 是 kdf 参数的上下限。生产值见 productionDeps；它做成可注入的值，
// 只是为了让测试把内存下限降下来（否则每次 Open 都要做 64 MiB 以上的 Argon2，-race 下会很慢）。
type kdfLimits struct {
	minTime, maxTime       uint32
	minMemKiB, maxMemKiB   uint32
	minThreads, maxThreads uint32
	minSalt, maxSalt       int
}

// check 返回参数是否在上下限内；越界返回 ErrCorrupted（此时尚未运行 Argon2）。
func (l kdfLimits) check(p kdfParams, saltLength int) error {
	switch {
	case p.Time < l.minTime || p.Time > l.maxTime:
		return fmt.Errorf("%w: kdf.time=%d 不在 %d–%d", ErrCorrupted, p.Time, l.minTime, l.maxTime)
	case p.MemoryKiB < l.minMemKiB || p.MemoryKiB > l.maxMemKiB:
		return fmt.Errorf("%w: kdf.memory_kib=%d 不在 %d–%d", ErrCorrupted, p.MemoryKiB, l.minMemKiB, l.maxMemKiB)
	case p.Threads < l.minThreads || p.Threads > l.maxThreads:
		return fmt.Errorf("%w: kdf.threads=%d 不在 %d–%d", ErrCorrupted, p.Threads, l.minThreads, l.maxThreads)
	case saltLength < l.minSalt || saltLength > l.maxSalt:
		return fmt.Errorf("%w: kdf.salt 长度 %d 不在 %d–%d", ErrCorrupted, saltLength, l.minSalt, l.maxSalt)
	}
	return nil
}

// fileDeps 收拢文件后端的可替换部件。生产值由 productionDeps 给出；
// 测试经内部入口 openFile 注入替身（计数 Argon2 调用、降低内存、注入写失败），Open 本身不暴露这些口子。
type fileDeps struct {
	limits    kdfLimits
	newParams kdfParams
	// derive 从口令与盐派生 derivedKeyLen 字节的密钥。
	derive func(pass, salt []byte, p kdfParams) []byte
	// writeFile 原子地把 data 写成 path。
	writeFile func(path string, data []byte) error
}

func productionDeps() fileDeps {
	return fileDeps{
		limits: kdfLimits{
			minTime: minKDFTime, maxTime: maxKDFTime,
			minMemKiB: minKDFMemoryKiB, maxMemKiB: maxKDFMemoryKiB,
			minThreads: minKDFThreads, maxThreads: maxKDFThreads,
			minSalt: minSaltLen, maxSalt: maxSaltLen,
		},
		newParams: kdfParams{Time: defaultKDFTime, MemoryKiB: defaultKDFMemoryKiB, Threads: defaultKDFThreads},
		derive:    deriveKey,
		writeFile: writeFileAtomic,
	}
}

func deriveKey(pass, salt []byte, p kdfParams) []byte {
	// Threads 已在 [1,16] 内（kdfLimits.check），转 uint8 不会截断。
	return argon2.IDKey(pass, salt, p.Time, p.MemoryKiB, uint8(p.Threads), derivedKeyLen)
}

type fileKDF struct {
	Alg       string `json:"alg"`
	Salt      []byte `json:"salt"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint32 `json:"threads"`
}

type blob struct {
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

type fileFormat struct {
	Version int             `json:"version"`
	KDF     fileKDF         `json:"kdf"`
	Check   blob            `json:"check"`
	Entries map[string]blob `json:"entries"`
}

func (f *fileFormat) params() kdfParams {
	return kdfParams{Time: f.KDF.Time, MemoryKiB: f.KDF.MemoryKiB, Threads: f.KDF.Threads}
}

// checkAAD 按固定字段顺序与大端编码拼出校验块的 AAD（不从文件重新序列化）：
//
//	"duohelm.secrets.v1" ‖ 0x00 ‖ u32be(version) ‖ u32be(len(alg)) ‖ alg ‖ u32be(len(salt)) ‖ salt ‖
//	u32be(time) ‖ u32be(memory_kib) ‖ u32be(threads)
//
// salt 是解码后的原始字节。
func checkAAD(version int, alg string, salt []byte, p kdfParams) []byte {
	var b bytes.Buffer
	u32 := func(v uint32) {
		var x [4]byte
		binary.BigEndian.PutUint32(x[:], v)
		b.Write(x[:])
	}
	b.WriteString(aadPrefix)
	b.WriteByte(0)
	u32(uint32(version)) //nolint:gosec // 已校验 version == 1
	u32(uint32(len(alg)))
	b.WriteString(alg)
	u32(uint32(len(salt))) //nolint:gosec // 盐长度已在 [minSaltLen,maxSaltLen] 内
	b.Write(salt)
	u32(p.Time)
	u32(p.MemoryKiB)
	u32(p.Threads)
	return b.Bytes()
}

// sealBlob 用 XChaCha20-Poly1305 加密 plain，nonce 随机，aad 参与认证。
func sealBlob(key, plain, aad []byte) (blob, error) {
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return blob{}, fmt.Errorf("secrets: 初始化 AEAD: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return blob{}, fmt.Errorf("secrets: 生成 nonce: %w", err)
	}
	return blob{Nonce: nonce, Ciphertext: aead.Seal(nil, nonce, plain, aad)}, nil
}

// checkBlobShape 校验 nonce 与密文的长度。chacha20poly1305 的 Open 遇到长度错误的 nonce 会 panic，
// 所以被篡改的文件必须先过这一关；结构性错误是 ErrCorrupted，不是口令错误。
func checkBlobShape(b blob) error {
	if len(b.Nonce) != chacha20poly1305.NonceSizeX {
		return fmt.Errorf("%w: nonce 长度 %d，应为 %d", ErrCorrupted, len(b.Nonce), chacha20poly1305.NonceSizeX)
	}
	if len(b.Ciphertext) < chacha20poly1305.Overhead {
		return fmt.Errorf("%w: 密文长度 %d 过短", ErrCorrupted, len(b.Ciphertext))
	}
	return nil
}

// openBlob 认证并解密。结构异常返回 ErrCorrupted；认证失败返回 errAuth，由调用方按上下文映射成
// ErrBadPassphrase（check 块）或 ErrCorrupted（条目）。返回的明文归调用方所有。
func openBlob(key []byte, b blob, aad []byte) ([]byte, error) {
	if err := checkBlobShape(b); err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("secrets: 初始化 AEAD: %w", err)
	}
	pt, err := aead.Open(nil, b.Nonce, b.Ciphertext, aad)
	if err != nil {
		return nil, errAuth
	}
	return pt, nil
}

// errAuth 是认证失败的内部标记，永远不会原样返回给调用方。
var errAuth = errors.New("secrets: 认证失败")

// fileStore 是已解锁的口令加密文件后端。
type fileStore struct {
	deps fileDeps
	path string

	mu     sync.Mutex
	closed bool
	key    []byte
	f      fileFormat // 与磁盘一致的当前内容；写盘成功后才替换
}

var (
	_ Store     = (*fileStore)(nil)
	_ io.Closer = (*fileStore)(nil)
)

// checkDataDir 校验数据目录：必须是已存在的绝对路径目录。
func checkDataDir(dataDir string) error {
	if !filepath.IsAbs(dataDir) {
		return fmt.Errorf("%w: DataDir 必须是绝对路径，实际 %q", ErrInvalidArgument, dataDir)
	}
	dirInfo, err := os.Stat(dataDir)
	if err != nil {
		return fmt.Errorf("secrets: 检查数据目录: %w", err)
	}
	if !dirInfo.IsDir() {
		return fmt.Errorf("%w: DataDir %q 不是目录", ErrInvalidArgument, dataDir)
	}
	return nil
}

// openFile 是文件后端的内部入口（deps 可注入，见 fileDeps）。
func openFile(ctx context.Context, opts Options, deps fileDeps) (*fileStore, error) {
	if err := checkDataDir(opts.DataDir); err != nil {
		return nil, err
	}
	pass, err := readPassphraseFile(opts.PassphraseFile)
	if err != nil {
		return nil, err
	}
	defer zero(pass)
	return openFileWithPass(ctx, opts.DataDir, pass, deps)
}

// openFileWithPass 用已在内存中的口令打开（或创建）<dataDir>/secrets.enc；pass 的清零由调用方负责。
// [openFile]（口令来自口令文件）与 [LockedStore.Unlock]（口令来自调用方内存）共用它，两条路径的创建 / 加载 / 校验口径完全一致。
func openFileWithPass(ctx context.Context, dataDir string, pass []byte, deps fileDeps) (*fileStore, error) {
	if err := checkDataDir(dataDir); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path := secretsFilePath(dataDir)
	// 只有 Lstat 明确返回“不存在”才创建；其他错误（权限不足等）表示状态未知，原样报错，
	// 绝不当作“不存在”去覆盖可能存在的密钥文件。
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return loadFile(path, pass, deps)
	case errors.Is(err, os.ErrNotExist):
		return createFile(path, pass, deps)
	default:
		return nil, fmt.Errorf("secrets: 检查 %s: %w", path, err)
	}
}

// createFile 新建密钥文件：随机盐、派生密钥、立即写入校验块（即使还没有条目）。
func createFile(path string, pass []byte, deps fileDeps) (*fileStore, error) {
	p := deps.newParams
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("secrets: 生成盐: %w", err)
	}
	key := deps.derive(pass, salt, p)
	chk, err := sealBlob(key, []byte(checkPlaintext), checkAAD(formatVersion, kdfAlgArgon2, salt, p))
	if err != nil {
		zero(key)
		return nil, err
	}
	s := &fileStore{deps: deps, path: path, key: key, f: fileFormat{
		Version: formatVersion,
		KDF:     fileKDF{Alg: kdfAlgArgon2, Salt: salt, Time: p.Time, MemoryKiB: p.MemoryKiB, Threads: p.Threads},
		Check:   chk,
		Entries: map[string]blob{},
	}}
	if err := s.persist(s.f); err != nil {
		zero(key)
		return nil, err
	}
	return s, nil
}

// loadFile 打开并解锁已有的密钥文件。顺序：权限与类型 → 解析 → version / alg / kdf 上下限与 check 块结构
// （都在运行 Argon2 之前，失败 ErrCorrupted）→ 派生密钥并认证 check（失败 ErrBadPassphrase）→
// 认证全部条目（任何一条失败 ErrCorrupted，不返回部分数据）。
func loadFile(path string, pass []byte, deps fileDeps) (*fileStore, error) {
	raw, err := readSecretsFile(path)
	if err != nil {
		return nil, err
	}
	f, err := parseFile(raw)
	if err != nil {
		return nil, err
	}
	if f.Version != formatVersion {
		return nil, fmt.Errorf("%w: version=%d，只支持 %d", ErrCorrupted, f.Version, formatVersion)
	}
	if f.KDF.Alg != kdfAlgArgon2 {
		return nil, fmt.Errorf("%w: kdf.alg=%q，只支持 %q", ErrCorrupted, f.KDF.Alg, kdfAlgArgon2)
	}
	p := f.params()
	if err := deps.limits.check(p, len(f.KDF.Salt)); err != nil {
		return nil, err
	}
	if err := checkBlobShape(f.Check); err != nil {
		return nil, err
	}
	// 条目 key 必须是合法 id：本包只会写出合法 id，磁盘上出现别的 key 说明文件被改过，
	// 且这样的条目永远无法被 Get / Delete 访问到，不应被载入内存。
	for id := range f.Entries {
		if err := validateID(id); err != nil {
			return nil, fmt.Errorf("%w: 条目 id %q 非法", ErrCorrupted, id)
		}
	}

	key := deps.derive(pass, f.KDF.Salt, p)
	pt, err := openBlob(key, f.Check, checkAAD(f.Version, f.KDF.Alg, f.KDF.Salt, p))
	if err != nil || subtle.ConstantTimeCompare(pt, []byte(checkPlaintext)) != 1 {
		zero(pt)
		zero(key)
		return nil, ErrBadPassphrase
	}
	zero(pt)

	if f.Entries == nil {
		f.Entries = map[string]blob{}
	}
	for id, b := range f.Entries {
		v, err := openBlob(key, b, []byte(id))
		if err != nil {
			zero(key)
			if errors.Is(err, errAuth) {
				return nil, fmt.Errorf("%w: 条目 %q 认证失败", ErrCorrupted, id)
			}
			return nil, fmt.Errorf("条目 %q: %w", id, err)
		}
		zero(v)
	}
	return &fileStore{deps: deps, path: path, key: key, f: f}, nil
}

// readSecretsFile 读取 secrets.enc：必须是普通文件（符号链接、目录一律拒绝，因为写入会用重命名替换它），
// POSIX 上权限不得宽于 0600、Windows 上 DACL 必须仅本人可访问。先 Lstat 再打开，并确认打开的句柄就是 Lstat 看到的那个文件，
// 权限检查针对这个已打开的句柄（checkPrivateFile），避免“检查一个对象、读取另一个对象”。
func readSecretsFile(path string) ([]byte, error) {
	li, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("secrets: 检查 %s: %w", path, err)
	}
	if !li.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s 不是普通文件（符号链接或目录不被接受）", ErrCorrupted, path)
	}
	fh, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("secrets: 打开 %s: %w", path, err)
	}
	defer func() { _ = fh.Close() }()
	fi, err := fh.Stat()
	if err != nil {
		return nil, fmt.Errorf("secrets: 检查 %s: %w", path, err)
	}
	if !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
		return nil, fmt.Errorf("%w: %s 在检查与打开之间被替换", ErrCorrupted, path)
	}
	if err := checkPrivateFile(path, fh); err != nil {
		return nil, err
	}
	if fi.Size() > maxSecretsFileSize {
		return nil, fmt.Errorf("%w: %s 大小 %d 超过上限 %d 字节", ErrCorrupted, path, fi.Size(), maxSecretsFileSize)
	}
	// 即使 Stat 报告的大小在上限内，读取也带上限：文件可能在 Stat 之后增长。
	raw, err := io.ReadAll(io.LimitReader(fh, maxSecretsFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("secrets: 读取 %s: %w", path, err)
	}
	if len(raw) > maxSecretsFileSize {
		return nil, fmt.Errorf("%w: %s 大小超过上限 %d 字节", ErrCorrupted, path, maxSecretsFileSize)
	}
	return raw, nil
}

// parseFile 严格解析：未知字段、类型不符（含数值溢出）、非法 base64 与 JSON 之后的多余内容一律 ErrCorrupted。
func parseFile(raw []byte) (fileFormat, error) {
	var f fileFormat
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return fileFormat{}, fmt.Errorf("%w: JSON 解析失败: %w", ErrCorrupted, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return fileFormat{}, fmt.Errorf("%w: JSON 之后有多余内容", ErrCorrupted)
	}
	return f, nil
}

// persist 把 f 序列化并原子写盘。调用方在写盘成功后才把 f 换成当前内容，所以写失败不会让内存与磁盘分叉。
func (s *fileStore) persist(f fileFormat) error {
	data, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return fmt.Errorf("secrets: 序列化: %w", err)
	}
	// 写入也受同一上限约束，否则会写出一个下次无法打开的文件。
	if len(data) > maxSecretsFileSize {
		return fmt.Errorf("%w: 密钥库文件将超过上限 %d 字节", ErrInvalidArgument, maxSecretsFileSize)
	}
	if err := s.deps.writeFile(s.path, data); err != nil {
		return fmt.Errorf("secrets: 写入 %s: %w", s.path, err)
	}
	return nil
}

// writeFileAtomic 用“同目录临时文件 + fsync + 原子重命名”写入（POSIX 上临时文件权限为 0600，Windows 上继承目录的 DACL），
// 随后尽力 fsync 目录。写入前先校验临时文件“仅本人可访问”：数据目录的 DACL 过宽时（Windows）拒绝写入，
// 而不是先把密文落到过宽的文件里、再让下一次 Open 因同一原因失败。
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".secrets-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(name)
		}
	}()
	if err := checkPrivateFile(name, tmp); err != nil {
		_ = tmp.Close()
		return err
	}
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
	renamed = true
	syncDir(dir)
	return nil
}

// lockOpen 取锁并确认可用：先看关闭，再看 ctx。
func (s *fileStore) lockOpen(ctx context.Context) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return ErrClosed
	}
	if err := ctx.Err(); err != nil {
		s.mu.Unlock()
		return err
	}
	return nil
}

// Set 实现 [Store]。
func (s *fileStore) Set(ctx context.Context, id string, value []byte) error {
	if err := validateID(id); err != nil {
		return err
	}
	if err := validateValue(value); err != nil {
		return err
	}
	if err := s.lockOpen(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()

	b, err := sealBlob(s.key, value, []byte(id))
	if err != nil {
		return err
	}
	next := s.f
	next.Entries = make(map[string]blob, len(s.f.Entries)+1)
	for k, v := range s.f.Entries {
		next.Entries[k] = v
	}
	next.Entries[id] = b
	if err := s.persist(next); err != nil {
		return err
	}
	s.f = next
	return nil
}

// Get 实现 [Store]。
func (s *fileStore) Get(ctx context.Context, id string) ([]byte, error) {
	if err := validateID(id); err != nil {
		return nil, err
	}
	if err := s.lockOpen(ctx); err != nil {
		return nil, err
	}
	defer s.mu.Unlock()

	b, ok := s.f.Entries[id]
	if !ok {
		return nil, ErrNotFound
	}
	v, err := openBlob(s.key, b, []byte(id))
	if err != nil {
		if errors.Is(err, errAuth) {
			return nil, fmt.Errorf("%w: 条目 %q 认证失败", ErrCorrupted, id)
		}
		return nil, fmt.Errorf("条目 %q: %w", id, err)
	}
	return v, nil
}

// Delete 实现 [Store]。
func (s *fileStore) Delete(ctx context.Context, id string) error {
	if err := validateID(id); err != nil {
		return err
	}
	if err := s.lockOpen(ctx); err != nil {
		return err
	}
	defer s.mu.Unlock()

	if _, ok := s.f.Entries[id]; !ok {
		return ErrNotFound
	}
	next := s.f
	next.Entries = make(map[string]blob, len(s.f.Entries))
	for k, v := range s.f.Entries {
		if k != id {
			next.Entries[k] = v
		}
	}
	if err := s.persist(next); err != nil {
		return err
	}
	s.f = next
	return nil
}

// Close 尽力清零内存中的派生密钥；之后所有操作返回 [ErrClosed]。幂等。
func (s *fileStore) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		zero(s.key)
	}
	return nil
}
