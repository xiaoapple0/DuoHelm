package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/update"
)

var testNow = time.Date(2027, 1, 10, 0, 0, 0, 0, time.UTC)

const validManifest = `{
  "schema_version": 1,
  "version": "1.2.0",
  "published_at": "2027-01-01T00:00:00Z",
  "expires_at": "2027-02-01T00:00:00Z",
  "min_from_version": "1.0.0",
  "artifacts": [{"os":"linux","arch":"amd64","component":"duohelm","channel":"archive","url":"http://127.0.0.1:8080/duohelm.tar.gz","sha256":"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef","size":1234,"format":"tar.gz"}]
}`

// runCLI 在 now 时刻运行一次命令，返回退出码与 stdout / stderr。
func runCLI(t *testing.T, now time.Time, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := run(args, &out, &errb, func() time.Time { return now })
	return code, out.String(), errb.String()
}

type keyFiles struct{ dir, key, pub string }

func genkey(t *testing.T, id string) keyFiles {
	t.Helper()
	dir := t.TempDir()
	if code, _, stderr := runCLI(t, testNow, "genkey", "-id", id, "-out-dir", dir); code != 0 {
		t.Fatalf("genkey 退出码 %d: %s", code, stderr)
	}
	return keyFiles{dir, filepath.Join(dir, id+".key"), filepath.Join(dir, id+".pub")}
}

func writeManifest(t *testing.T, dir, content string) string {
	t.Helper()
	p := filepath.Join(dir, "manifest.json")
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGenkeyWritesUsableKeyPair(t *testing.T) {
	k := genkey(t, "release-2027")
	priv, err := readPrivateKey(k.key)
	if err != nil {
		t.Fatal(err)
	}
	pubData, err := os.ReadFile(k.pub)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := parsePublicKeys(pubData)
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := keys["release-2027"]
	if !ok || len(keys) != 1 {
		t.Fatalf("公钥文件内容 %q 解出 %v", pubData, keys)
	}
	if !bytes.Equal(priv.Public().(ed25519.PublicKey), pub) {
		t.Error("公钥文件与私钥不是一对")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(k.key)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("私钥权限 %v，期望 0600", st.Mode().Perm())
		}
	}
	// 不覆盖已有密钥：第二次生成同名密钥必须失败，且原私钥不变。
	before, _ := os.ReadFile(k.key)
	if code, _, _ := runCLI(t, testNow, "genkey", "-id", "release-2027", "-out-dir", k.dir); code == 0 {
		t.Fatal("重复 genkey 必须失败")
	}
	after, _ := os.ReadFile(k.key)
	if !bytes.Equal(before, after) {
		t.Error("重复 genkey 改动了已有私钥")
	}
	// 只剩公钥文件时（例如私钥已删）也不得覆盖公钥，并且不删除它。
	if err := os.Remove(k.key); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI(t, testNow, "genkey", "-id", "release-2027", "-out-dir", k.dir); code == 0 {
		t.Fatal("公钥已存在时 genkey 必须失败")
	}
	if _, err := os.Stat(k.pub); err != nil {
		t.Errorf("失败的 genkey 不应删除已有公钥: %v", err)
	}
	if _, err := os.Stat(k.key); err == nil {
		t.Error("失败的 genkey 不应留下私钥")
	}
}

func TestGenkeyRejectsBadInput(t *testing.T) {
	dir := t.TempDir()
	for _, args := range [][]string{
		{"genkey"},
		{"genkey", "-id", ""},
		{"genkey", "-id", "../evil", "-out-dir", dir},
		{"genkey", "-id", "a b", "-out-dir", dir},
		{"genkey", "-id", strings.Repeat("a", 65), "-out-dir", dir},
		{"genkey", "-id", "ok", "-out-dir", filepath.Join(dir, "missing")},
		{"genkey", "-id", "ok", "-out-dir", dir, "extra"},
	} {
		if code, _, _ := runCLI(t, testNow, args...); code == 0 {
			t.Errorf("%v 应失败", args)
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("失败的 genkey 不应留下文件: %v", ents)
	}
}

// 端到端：genkey → sign → 用客户端的 update.Verifier 独立验签（不经过本工具的 verify）。
func TestSignProducesClientVerifiableSignature(t *testing.T) {
	k := genkey(t, "release")
	mp := writeManifest(t, k.dir, validManifest)
	if code, _, stderr := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp); code != 0 {
		t.Fatalf("sign 退出码 %d: %s", code, stderr)
	}
	manifest, _ := os.ReadFile(mp)
	sig, err := os.ReadFile(mp + ".sig")
	if err != nil {
		t.Fatal(err)
	}
	pubData, _ := os.ReadFile(k.pub)
	keys, err := parsePublicKeys(pubData)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := update.NewTrustSet(keys)
	if err != nil {
		t.Fatal(err)
	}
	v := &update.Verifier{Trust: trust, Now: func() time.Time { return testNow }}
	m, err := v.Check(manifest, sig, "1.1.0")
	if err != nil {
		t.Fatalf("客户端验签失败: %v", err)
	}
	if m.Version.String() != "1.2.0" {
		t.Errorf("version = %s", m.Version)
	}
	// 清单被篡改 1 字节后客户端必须拒绝。
	tampered := append([]byte(nil), manifest...)
	tampered[len(tampered)-3] ^= 1
	if _, err := v.Open(tampered, sig); err == nil {
		t.Error("篡改后的清单不应通过验签")
	}
	// verify 子命令与客户端口径一致。
	if code, out, stderr := runCLI(t, testNow, "verify", "-pub", k.pub, "-manifest", mp); code != 0 || !strings.Contains(out, "1.2.0") {
		t.Errorf("verify 退出码 %d out=%q err=%q", code, out, stderr)
	}
	if err := os.WriteFile(mp, tampered, 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI(t, testNow, "verify", "-pub", k.pub, "-manifest", mp); code == 0 {
		t.Error("verify 不应通过被篡改的清单")
	}
}

func TestSignRefusesManifestsClientsWouldReject(t *testing.T) {
	k := genkey(t, "release")
	for _, c := range []struct{ name, manifest string }{
		{"不是 JSON", "not json"},
		{"空文件", ""},
		{"缺少字段", `{"schema_version":1}`},
		{"未知字段", strings.Replace(validManifest, `"version"`, `"extra":1,"version"`, 1)},
		{"schema 版本不对", strings.Replace(validManifest, `"schema_version": 1`, `"schema_version": 2`, 1)},
		{"已过期", strings.Replace(validManifest, `2027-02-01T00:00:00Z`, `2027-01-05T00:00:00Z`, 1)},
	} {
		dir := t.TempDir()
		mp := writeManifest(t, dir, c.manifest)
		code, _, _ := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp)
		if code == 0 {
			t.Errorf("%s: 不应签名", c.name)
		}
		if _, err := os.Stat(mp + ".sig"); err == nil {
			t.Errorf("%s: 拒绝签名时不得留下签名文件", c.name)
		}
	}
}

func TestSignRefusesOverwriteAndBadArguments(t *testing.T) {
	k := genkey(t, "release")
	mp := writeManifest(t, k.dir, validManifest)
	if code, _, stderr := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp); code != 0 {
		t.Fatalf("首次 sign: %s", stderr)
	}
	first, _ := os.ReadFile(mp + ".sig")
	// 已有签名默认不覆盖，-force 才覆盖。
	if err := os.WriteFile(mp+".sig", []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, _ := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp); code == 0 {
		t.Error("已有签名文件时不加 -force 必须失败")
	}
	if b, _ := os.ReadFile(mp + ".sig"); string(b) != "old" {
		t.Error("失败的 sign 改动了已有签名文件")
	}
	if code, _, stderr := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp, "-force"); code != 0 {
		t.Fatalf("-force: %s", stderr)
	}
	if b, _ := os.ReadFile(mp + ".sig"); !bytes.Equal(b, first) { // Ed25519 签名是确定性的
		t.Error("-force 覆盖后的签名应与首次相同")
	}
	// -out 不得指向清单或私钥本身，哪怕带 -force。
	for _, out := range []string{mp, k.key, filepath.Join(k.dir, ".", "manifest.json")} {
		before, _ := os.ReadFile(out)
		if code, _, _ := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp, "-out", out, "-force"); code == 0 {
			t.Errorf("-out %s 必须被拒绝", out)
		}
		if after, _ := os.ReadFile(out); !bytes.Equal(before, after) {
			t.Errorf("-out %s 被改动", out)
		}
	}
	for _, args := range [][]string{
		{"sign", "-id", "release", "-manifest", mp},
		{"sign", "-key", k.key, "-manifest", mp},
		{"sign", "-key", k.key, "-id", "release"},
		{"sign", "-key", k.key, "-id", "bad id", "-manifest", mp, "-out", filepath.Join(k.dir, "x.sig")},
		{"sign", "-key", filepath.Join(k.dir, "missing.key"), "-id", "release", "-manifest", mp, "-out", filepath.Join(k.dir, "x.sig")},
		{"sign", "-key", k.pub, "-id", "release", "-manifest", mp, "-out", filepath.Join(k.dir, "x.sig")}, // 把公钥文件当私钥
		{"sign", "-key", k.key, "-id", "release", "-manifest", filepath.Join(k.dir, "missing.json")},
		{"sign", "-key", k.key, "-id", "release", "-manifest", k.dir}, // 目录
		{"sign", "-key", k.key, "-id", "release", "-manifest", mp, "extra"},
		{"nope"},
		{},
	} {
		if code, _, _ := runCLI(t, testNow, args...); code == 0 {
			t.Errorf("%v 应失败", args)
		}
	}
	if _, err := os.Stat(filepath.Join(k.dir, "x.sig")); err == nil {
		t.Error("失败的 sign 不应留下签名文件")
	}
}

func TestSignRejectsOversizedManifest(t *testing.T) {
	k := genkey(t, "release")
	mp := writeManifest(t, k.dir, validManifest+strings.Repeat(" ", update.MaxManifestSize))
	if code, _, _ := runCLI(t, testNow, "sign", "-key", k.key, "-id", "release", "-manifest", mp); code == 0 {
		t.Error("超过 MaxManifestSize 的清单必须被拒绝")
	}
}

func TestVerifyFailClosed(t *testing.T) {
	a := genkey(t, "key-a")
	b := genkey(t, "key-b")
	mp := writeManifest(t, a.dir, validManifest)
	if code, _, stderr := runCLI(t, testNow, "sign", "-key", a.key, "-id", "key-a", "-manifest", mp); code != 0 {
		t.Fatal(stderr)
	}
	if code, _, stderr := runCLI(t, testNow, "verify", "-pub", a.pub, "-manifest", mp); code != 0 {
		t.Fatalf("正向验签应通过: %s", stderr)
	}
	// 密钥轮换：公钥文件里同时放新旧两把，仍可验过旧密钥签的清单。
	both := filepath.Join(a.dir, "both.pub")
	pa, _ := os.ReadFile(a.pub)
	pb, _ := os.ReadFile(b.pub)
	if err := os.WriteFile(both, append(append([]byte("# 轮换中\n"), pa...), pb...), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := runCLI(t, testNow, "verify", "-pub", both, "-manifest", mp); code != 0 {
		t.Fatalf("多公钥文件应通过: %s", stderr)
	}
	for _, c := range []struct {
		name string
		args []string
		now  time.Time
	}{
		{"公钥不在信任集", []string{"verify", "-pub", b.pub, "-manifest", mp}, testNow},
		{"清单已过期", []string{"verify", "-pub", a.pub, "-manifest", mp}, time.Date(2027, 3, 1, 0, 0, 0, 0, time.UTC)},
		{"签名文件缺失", []string{"verify", "-pub", a.pub, "-manifest", mp, "-sig", filepath.Join(a.dir, "missing.sig")}, testNow},
		{"缺少 -pub", []string{"verify", "-manifest", mp}, testNow},
		{"公钥文件是私钥", []string{"verify", "-pub", a.key, "-manifest", mp}, testNow},
	} {
		if code, _, _ := runCLI(t, c.now, c.args...); code == 0 {
			t.Errorf("%s: verify 应失败", c.name)
		}
	}
}

func TestParsePublicKeysStrict(t *testing.T) {
	pub, _, _ := ed25519.GenerateKey(nil)
	b64 := base64.StdEncoding.EncodeToString(pub)
	if _, err := parsePublicKeys([]byte("# c\n\nk1 " + b64 + "\n  k2   " + b64 + "  \n")); err != nil {
		t.Fatalf("合法文件（含注释、空行、多余空白）应通过: %v", err)
	}
	for name, in := range map[string]string{
		"空文件":        "",
		"只有注释":       "# x\n",
		"缺公钥":        "k1\n",
		"多余字段":       "k1 " + b64 + " extra\n",
		"非法 key_id":  "../k " + b64 + "\n",
		"重复 key_id":  "k1 " + b64 + "\nk1 " + b64 + "\n",
		"公钥不是规范 b64": "k1 " + b64[:len(b64)-2] + "\n",
		"公钥长度不对":     "k1 " + base64.StdEncoding.EncodeToString(pub[:31]) + "\n",
	} {
		if _, err := parsePublicKeys([]byte(in)); err == nil {
			t.Errorf("%s: 应被拒绝", name)
		}
	}
}

func TestReadPrivateKeyStrict(t *testing.T) {
	dir := t.TempDir()
	seed := make([]byte, ed25519.SeedSize)
	good := base64.StdEncoding.EncodeToString(seed)
	for name, tc := range map[string]struct {
		content string
		ok      bool
	}{
		"带换行":       {good + "\n", true},
		"CRLF":      {good + "\r\n", true},
		"无换行":       {good, true},
		"空":         {"", false},
		"长度不对":      {base64.StdEncoding.EncodeToString(seed[:31]) + "\n", false},
		"64 字节私钥":   {base64.StdEncoding.EncodeToString(ed25519.NewKeyFromSeed(seed)) + "\n", false},
		"嵌入换行的 b64": {good[:10] + "\n" + good[10:] + "\n", false},
		"多行":        {good + "\n" + good + "\n", false},
		"非 base64":  {"%%%\n", false},
	} {
		p := filepath.Join(dir, strings.ReplaceAll(name, " ", "_")+".key")
		if err := os.WriteFile(p, []byte(tc.content), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := readPrivateKey(p)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v，期望成功=%v", name, err, tc.ok)
		}
	}
}
