// Command duohelm-sign 是发布方的离线签名小工具（Issue #87 P8.2a-2）：生成 Ed25519 密钥对、给更新清单 manifest.json
// 签名、校验已签名的清单。它只在发布机与测试里使用，不随任何客户端或安装包分发（P8.3b 的发布物守卫会检查）。
//
// 用法：
//
//	duohelm-sign genkey -id <key_id> [-out-dir <目录>]
//	duohelm-sign sign   -key <私钥文件> -id <key_id> -manifest <manifest.json> [-out <manifest.json.sig>] [-force]
//	duohelm-sign verify -pub <公钥文件> -manifest <manifest.json> [-sig <manifest.json.sig>]
//
// 文件格式：
//   - 私钥文件 <key_id>.key：一行标准 Base64 的 32 字节 Ed25519 种子，创建时权限 0600，不覆盖已有文件；
//   - 公钥文件 <key_id>.pub：每个非空行 "<key_id> <标准 Base64 的 32 字节公钥>"，# 开头的行是注释，可以放多行（密钥轮换时新旧并存）；
//   - 签名文件：与客户端验签格式一致的 manifest.json.sig（见 update.MarshalSignature）。
//
// sign 在写出签名前会用刚派生的公钥与客户端同一套 [update.Verifier] 自检：清单不符合契约、已过期时拒绝签名，
// 避免把一份客户端必然拒绝的清单发布出去。签名对象是清单文件的原样字节，本工具不做任何规范化。
package main

import (
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/internal/update"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, time.Now))
}

const usage = `用法:
  duohelm-sign genkey -id <key_id> [-out-dir <目录>]
  duohelm-sign sign   -key <私钥文件> -id <key_id> -manifest <manifest.json> [-out <manifest.json.sig>] [-force]
  duohelm-sign verify -pub <公钥文件> -manifest <manifest.json> [-sig <manifest.json.sig>]
`

// run 是可测试的入口：返回进程退出码。now 供 sign 与 verify 判断清单是否过期。
func run(args []string, stdout, stderr io.Writer, now func() time.Time) int {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usage)
		return 2
	}
	var err error
	switch args[0] {
	case "genkey":
		err = cmdGenkey(args[1:], stdout, stderr)
	case "sign":
		err = cmdSign(args[1:], stdout, stderr, now)
	case "verify":
		err = cmdVerify(args[1:], stdout, stderr, now)
	case "-h", "-help", "--help", "help":
		_, _ = fmt.Fprint(stdout, usage)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "未知子命令 %q\n%s", args[0], usage)
		return 2
	}
	switch {
	case err == nil:
		return 0
	case errors.Is(err, flag.ErrHelp):
		return 0
	case errors.Is(err, errUsage):
		return 2
	}
	_, _ = fmt.Fprintf(stderr, "duohelm-sign: %v\n", err)
	return 1
}

// errUsage 表示参数错误，信息已写到 stderr。
var errUsage = errors.New("参数错误")

func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet("duohelm-sign "+name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parse 解析参数，并要求没有多余的位置参数。
func parse(fs *flag.FlagSet, args []string, stderr io.Writer) error {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return errUsage
	}
	if fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "多余的参数: %v\n", fs.Args())
		return errUsage
	}
	return nil
}

func requireFlags(stderr io.Writer, pairs ...string) error {
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] == "" {
			_, _ = fmt.Fprintf(stderr, "缺少必填参数 -%s\n", pairs[i])
			return errUsage
		}
	}
	return nil
}

func cmdGenkey(args []string, stdout, stderr io.Writer) error {
	fs := newFlags("genkey", stderr)
	id := fs.String("id", "", "key_id（1..64 个字符，字母数字开头，可含 . _ -）")
	outDir := fs.String("out-dir", ".", "输出目录（必须已存在）")
	if err := parse(fs, args, stderr); err != nil {
		return err
	}
	if err := requireFlags(stderr, "id", *id); err != nil {
		return err
	}
	if !update.ValidKeyID(*id) {
		return fmt.Errorf("key_id %q 不合法", *id)
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return fmt.Errorf("生成密钥对: %w", err)
	}
	keyPath := filepath.Join(*outDir, *id+".key")
	pubPath := filepath.Join(*outDir, *id+".pub")
	if err := writeNew(pubPath, []byte(*id+" "+base64.StdEncoding.EncodeToString(pub)+"\n"), 0o644, false); err != nil {
		return err
	}
	if err := writeNew(keyPath, []byte(base64.StdEncoding.EncodeToString(priv.Seed())+"\n"), 0o600, false); err != nil {
		_ = os.Remove(pubPath)
		return err
	}
	_, _ = fmt.Fprintf(stdout, "已生成密钥对 %q\n  私钥（务必离线保管，不得入库或随包分发）: %s\n  公钥: %s\n", *id, keyPath, pubPath)
	return nil
}

func cmdSign(args []string, stdout, stderr io.Writer, now func() time.Time) error {
	fs := newFlags("sign", stderr)
	keyFile := fs.String("key", "", "私钥文件")
	id := fs.String("id", "", "key_id（客户端信任集里对应公钥的名字）")
	manifestPath := fs.String("manifest", "", "manifest.json 路径")
	out := fs.String("out", "", "签名输出路径（默认 <manifest>.sig）")
	force := fs.Bool("force", false, "允许覆盖已存在的签名文件")
	if err := parse(fs, args, stderr); err != nil {
		return err
	}
	if err := requireFlags(stderr, "key", *keyFile, "id", *id, "manifest", *manifestPath); err != nil {
		return err
	}
	if *out == "" {
		*out = *manifestPath + ".sig"
	}
	if sameFile(*out, *manifestPath) || sameFile(*out, *keyFile) {
		return fmt.Errorf("-out %s 指向清单或私钥文件，拒绝覆盖", *out)
	}
	priv, err := readPrivateKey(*keyFile)
	if err != nil {
		return err
	}
	manifest, err := readLimited(*manifestPath, update.MaxManifestSize)
	if err != nil {
		return err
	}
	sig, err := update.MarshalSignature(*id, ed25519.Sign(priv, manifest))
	if err != nil {
		return err
	}
	// 与客户端同一套验签与解析自检；通过才落盘。
	if err := selfCheck(manifest, sig, *id, priv.Public().(ed25519.PublicKey), now); err != nil {
		return fmt.Errorf("拒绝签名一份客户端不会接受的清单: %w", err)
	}
	if err := writeNew(*out, sig, 0o644, *force); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "已签名 %s（key_id=%s）→ %s\n", *manifestPath, *id, *out)
	return nil
}

func cmdVerify(args []string, stdout, stderr io.Writer, now func() time.Time) error {
	fs := newFlags("verify", stderr)
	pubFile := fs.String("pub", "", "公钥文件")
	manifestPath := fs.String("manifest", "", "manifest.json 路径")
	sigPath := fs.String("sig", "", "签名文件（默认 <manifest>.sig）")
	if err := parse(fs, args, stderr); err != nil {
		return err
	}
	if err := requireFlags(stderr, "pub", *pubFile, "manifest", *manifestPath); err != nil {
		return err
	}
	if *sigPath == "" {
		*sigPath = *manifestPath + ".sig"
	}
	pubData, err := readLimited(*pubFile, update.MaxManifestSize)
	if err != nil {
		return err
	}
	keys, err := parsePublicKeys(pubData)
	if err != nil {
		return fmt.Errorf("%s: %w", *pubFile, err)
	}
	trust, err := update.NewTrustSet(keys)
	if err != nil {
		return err
	}
	manifest, err := readLimited(*manifestPath, update.MaxManifestSize)
	if err != nil {
		return err
	}
	sig, err := readLimited(*sigPath, update.MaxManifestSize)
	if err != nil {
		return err
	}
	m, err := (&update.Verifier{Trust: trust, Now: now}).Open(manifest, sig)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "验签通过：version=%s，expires_at=%s\n", m.Version, m.ExpiresAt.UTC().Format(time.RFC3339))
	return nil
}

func selfCheck(manifest, sig []byte, id string, pub ed25519.PublicKey, now func() time.Time) error {
	trust, err := update.NewTrustSet(map[string]ed25519.PublicKey{id: pub})
	if err != nil {
		return err
	}
	_, err = (&update.Verifier{Trust: trust, Now: now}).Open(manifest, sig)
	return err
}

// readLimited 读取普通文件，超过 limit 字节视为错误（不把无限大的文件读进内存）。
func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 不是普通文件", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s 超过 %d 字节", path, limit)
	}
	return b, nil
}

// readPrivateKey 读取 genkey 生成的私钥文件：一行规范的标准 Base64 的 32 字节种子。
func readPrivateKey(path string) (ed25519.PrivateKey, error) {
	b, err := readLimited(path, 1024)
	if err != nil {
		return nil, err
	}
	line := strings.TrimSuffix(strings.TrimSuffix(string(b), "\n"), "\r")
	seed, err := base64.StdEncoding.Strict().DecodeString(line)
	if err != nil || base64.StdEncoding.EncodeToString(seed) != line || len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("%s 不是 genkey 生成的私钥文件（应为一行标准 Base64 的 %d 字节种子）", path, ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// parsePublicKeys 解析公钥文件：每个非空、非注释行是 "<key_id> <Base64 公钥>"，key_id 不得重复。
func parsePublicKeys(data []byte) (map[string]ed25519.PublicKey, error) {
	keys := map[string]ed25519.PublicKey{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return nil, fmt.Errorf("第 %d 行应为 \"<key_id> <Base64 公钥>\"", n)
		}
		if !update.ValidKeyID(f[0]) {
			return nil, fmt.Errorf("第 %d 行的 key_id %q 不合法", n, f[0])
		}
		if _, dup := keys[f[0]]; dup {
			return nil, fmt.Errorf("第 %d 行的 key_id %q 重复", n, f[0])
		}
		pub, err := update.ParsePublicKey(f[1])
		if err != nil {
			return nil, fmt.Errorf("第 %d 行: %w", n, err)
		}
		keys[f[0]] = pub
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(keys) == 0 {
		return nil, errors.New("没有任何公钥")
	}
	return keys, nil
}

// writeNew 创建并写入文件。force 为 false 时用 O_EXCL，已存在即失败（密钥与签名都不应被静默覆盖）。
func writeNew(path string, data []byte, perm os.FileMode, force bool) (err error) {
	flags := os.O_WRONLY | os.O_CREATE
	if force {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_EXCL
	}
	f, err := os.OpenFile(path, flags, perm)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			_ = os.Remove(path)
		}
	}()
	_, err = f.Write(data)
	return err
}

// sameFile 报告两个路径是否指向同一个已存在的文件，或写法上等价（其中一个可能尚不存在）。
func sameFile(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	sa, errA := os.Stat(a)
	sb, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(sa, sb)
}
