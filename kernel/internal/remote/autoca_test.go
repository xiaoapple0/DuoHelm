package remote

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type autoEnv struct {
	clk  *fakeClock
	data string
	dir  string
	log  *logBuf
}

func newAutoEnv(t *testing.T) *autoEnv {
	t.Helper()
	data := t.TempDir()
	return &autoEnv{clk: newTestClock(), data: data, dir: filepath.Join(data, AutoCADirName)}
}

func (e *autoEnv) opts(addr string, hosts ...string) TLSOptions {
	lg, lb := newTestLogger()
	e.log = lb
	return TLSOptions{ListenAddr: addr, Mode: TLSAutoCA, DataDir: e.data, Hosts: hosts, Clock: e.clk, Logger: lg}
}

func (e *autoEnv) start(t *testing.T, addr string, hosts ...string) *TLS {
	t.Helper()
	tt, err := NewTLS(e.opts(addr, hosts...))
	if err != nil {
		t.Fatalf("NewTLS: %v", err)
	}
	return tt
}

func caPoolOf(t *testing.T, tt *TLS) *x509.CertPool {
	t.Helper()
	p, err := tt.CACertPEM()
	if err != nil {
		t.Fatal(err)
	}
	return poolOf(t, p)
}

func leafOf(t *testing.T, tt *TLS) *x509.Certificate {
	t.Helper()
	c, err := tt.TLSConfig().GetCertificate(nil)
	if err != nil || c == nil || c.Leaf == nil {
		t.Fatalf("GetCertificate: %v %v", c, err)
	}
	return c.Leaf
}

func readFileT(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// 首次启动：私有目录与四个文件都生成；服务端证书带配置的 IP / DNS 名，能被导出的 CA 校验，真实 TLS 握手成功；
// 校验不到的主机名与不在 SAN 里的 IP 被拒。
func TestAutoCAFirstStart(t *testing.T) {
	e := newAutoEnv(t)
	tt := e.start(t, "192.168.1.10:8443", "duohelm.example.com:8443", "100.64.0.7", "[fd00::5]:8443")
	for _, f := range []string{caCertFile, caKeyFile, serverCertFile, serverKeyFile} {
		if _, err := os.Stat(filepath.Join(e.dir, f)); err != nil {
			t.Fatalf("缺少 %s: %v", f, err)
		}
	}
	assertPrivateTree(t, e.dir)

	leaf := leafOf(t, tt)
	roots := caPoolOf(t, tt)
	for _, name := range []string{"duohelm.example.com", "192.168.1.10", "100.64.0.7", "fd00::5", "localhost", "127.0.0.1", "::1"} {
		if err := leaf.VerifyHostname(name); err != nil {
			t.Errorf("服务端证书应覆盖 %s: %v", name, err)
		}
	}
	for _, name := range []string{"evil.example.com", "192.168.1.11", "0.0.0.0", "::"} {
		if err := leaf.VerifyHostname(name); err == nil {
			t.Errorf("服务端证书不应覆盖 %s", name)
		}
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: e.clk.Now(), DNSName: "duohelm.example.com", KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		t.Fatalf("服务端证书应能被导出的 CA 校验: %v", err)
	}
	// 另起一个无关 CA 作为信任根：校验必须失败。
	other := newAutoEnv(t)
	otherTLS := other.start(t, "127.0.0.1:8443")
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: caPoolOf(t, otherTLS), CurrentTime: e.clk.Now()}); err == nil {
		t.Fatal("无关 CA 不应校验通过")
	}

	for _, name := range []string{"duohelm.example.com", "192.168.1.10", "127.0.0.1"} {
		serial, err := handshakeSerial(t, tt.TLSConfig(), roots, e.clk.Now(), name)
		if err != nil || serial != leaf.SerialNumber.Int64() {
			t.Fatalf("经 %s 握手: 序列号 %d 错误 %v", name, serial, err)
		}
	}
	if _, err := handshakeSerial(t, tt.TLSConfig(), roots, e.clk.Now(), "evil.example.com"); err == nil {
		t.Fatal("主机名不在 SAN 里，握手应失败")
	}

	// CA 属性：CA、路径长度 0、只有 CertSign/CRLSign；叶子不是 CA。
	caPEM, _ := tt.CACertPEM()
	b, _ := pem.Decode(caPEM)
	ca, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if !ca.IsCA || ca.MaxPathLen != 0 || !ca.MaxPathLenZero || ca.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign {
		t.Fatalf("CA 属性不符: IsCA=%v MaxPathLen=%d usage=%v", ca.IsCA, ca.MaxPathLen, ca.KeyUsage)
	}
	if leaf.IsCA {
		t.Fatal("服务端证书不应是 CA")
	}
}

// 重启复用同一个 CA 与同一张服务端证书；ReadCACert 与 CACertPEM 一致；files 模式没有 CA。
func TestAutoCARestartReusesMaterial(t *testing.T) {
	e := newAutoEnv(t)
	first := e.start(t, "127.0.0.1:8443", "a.example.com")
	ca1, _ := first.CACertPEM()
	serial1 := leafOf(t, first).SerialNumber

	e.clk.Advance(24 * time.Hour)
	second := e.start(t, "127.0.0.1:8443", "a.example.com")
	ca2, _ := second.CACertPEM()
	if !bytes.Equal(ca1, ca2) {
		t.Fatal("重启后 CA 必须不变")
	}
	if leafOf(t, second).SerialNumber.Cmp(serial1) != 0 {
		t.Fatal("SAN 未变、未临近到期时服务端证书应复用")
	}
	read, err := ReadCACert(e.data)
	if err != nil || !bytes.Equal(read, ca1) {
		t.Fatalf("ReadCACert 应与 CACertPEM 一致: %v", err)
	}
	if got, _ := first.CACertPEM(); len(got) > 0 {
		got[0] ^= 0xff // 返回的是副本，改它不影响内部状态
		again, _ := first.CACertPEM()
		if !bytes.Equal(again, ca1) {
			t.Fatal("CACertPEM 应返回副本")
		}
	}
	if _, err := ReadCACert(t.TempDir()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("没有 CA 时 ReadCACert 应返回 ErrNotExist，得到 %v", err)
	}
}

func TestCACertPEMOnFilesModeIsError(t *testing.T) {
	e := newFilesEnv(t)
	if _, err := e.tls.CACertPEM(); !errors.Is(err, ErrNoCA) {
		t.Fatalf("files 模式应返回 ErrNoCA，得到 %v", err)
	}
}

// SAN 变化（新增允许主机）→ 用同一个 CA 重新签发；CA 不变，新证书覆盖新主机。
func TestAutoCAReissuesOnSANChange(t *testing.T) {
	e := newAutoEnv(t)
	first := e.start(t, "127.0.0.1:8443")
	ca1, _ := first.CACertPEM()
	serial1 := leafOf(t, first).SerialNumber

	second := e.start(t, "127.0.0.1:8443", "new.example.com")
	ca2, _ := second.CACertPEM()
	leaf := leafOf(t, second)
	if !bytes.Equal(ca1, ca2) {
		t.Fatal("SAN 变化不应重建 CA")
	}
	if leaf.SerialNumber.Cmp(serial1) == 0 {
		t.Fatal("SAN 变化应重新签发服务端证书")
	}
	if err := leaf.VerifyHostname("new.example.com"); err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: caPoolOf(t, second), CurrentTime: e.clk.Now()}); err != nil {
		t.Fatalf("重新签发的证书应能被原 CA 校验: %v", err)
	}
}

// 服务端证书临近到期时，运行中的 TLS 在下一个轮询点用同一个 CA 续签；CA 不变。
func TestAutoCARenewsNearExpiryWhileRunning(t *testing.T) {
	e := newAutoEnv(t)
	tt := e.start(t, "127.0.0.1:8443")
	ca1, _ := tt.CACertPEM()
	serial1 := leafOf(t, tt).SerialNumber

	e.clk.Advance(100 * 24 * time.Hour)
	if leafOf(t, tt).SerialNumber.Cmp(serial1) != 0 {
		t.Fatal("距到期还远，不应续签")
	}
	e.clk.Advance(240 * 24 * time.Hour) // 共 340 天，剩余 25 天 < 30 天
	leaf := leafOf(t, tt)
	if leaf.SerialNumber.Cmp(serial1) == 0 {
		t.Fatal("临近到期应续签")
	}
	if !leaf.NotAfter.After(e.clk.Now().Add(300 * 24 * time.Hour)) {
		t.Fatalf("续签后的有效期过短: %v", leaf.NotAfter)
	}
	ca2, _ := tt.CACertPEM()
	if !bytes.Equal(ca1, ca2) {
		t.Fatal("续签不应改变 CA")
	}
}

// 不会静默重建 CA：ca.pem 在而 ca.key 缺失、损坏、不匹配，或 CA 过期，都报错，并且不改动现有文件。
func TestAutoCARefusesToRegenerateCA(t *testing.T) {
	breaks := []struct {
		name  string
		apply func(t *testing.T, e *autoEnv)
		want  string
	}{
		{"私钥缺失", func(t *testing.T, e *autoEnv) {
			if err := os.Remove(filepath.Join(e.dir, caKeyFile)); err != nil {
				t.Fatal(err)
			}
		}, "CA 私钥"},
		{"私钥损坏", func(t *testing.T, e *autoEnv) { writeFile(t, filepath.Join(e.dir, caKeyFile), []byte("garbage")) }, "损坏"},
		{"私钥与证书不匹配", func(t *testing.T, e *autoEnv) {
			other := newAutoEnv(t)
			other.start(t, "127.0.0.1:8443")
			writeFile(t, filepath.Join(e.dir, caKeyFile), readFileT(t, filepath.Join(other.dir, caKeyFile)))
		}, "不匹配"},
		{"证书损坏", func(t *testing.T, e *autoEnv) { writeFile(t, filepath.Join(e.dir, caCertFile), []byte("garbage")) }, "损坏"},
		{"CA 已过期", func(t *testing.T, e *autoEnv) { e.clk.Advance(11 * 365 * 24 * time.Hour) }, "有效期"},
	}
	for _, b := range breaks {
		t.Run(b.name, func(t *testing.T) {
			e := newAutoEnv(t)
			e.start(t, "127.0.0.1:8443")
			b.apply(t, e)
			before := map[string][]byte{}
			for _, f := range []string{caCertFile, caKeyFile, serverCertFile, serverKeyFile} {
				before[f], _ = os.ReadFile(filepath.Join(e.dir, f))
			}
			_, err := NewTLS(e.opts("127.0.0.1:8443"))
			if err == nil || !strings.Contains(err.Error(), b.want) || !strings.Contains(err.Error(), "不会自动重新生成") {
				t.Fatalf("应拒绝并提示不会自动重新生成 CA（含 %q），得到 %v", b.want, err)
			}
			for f, old := range before {
				now, _ := os.ReadFile(filepath.Join(e.dir, f))
				if !bytes.Equal(old, now) {
					t.Errorf("%s 不应被改动", f)
				}
			}
		})
	}
}

// 服务端证书文件损坏或被换成别的 CA 签发的，视为不合格并用本 CA 重签；只有 CA 不动。
func TestAutoCAHealsBrokenServerCert(t *testing.T) {
	e := newAutoEnv(t)
	first := e.start(t, "127.0.0.1:8443")
	ca1, _ := first.CACertPEM()
	serial1 := leafOf(t, first).SerialNumber

	writeFile(t, filepath.Join(e.dir, serverCertFile), []byte("garbage"))
	second := e.start(t, "127.0.0.1:8443")
	leaf := leafOf(t, second)
	if leaf.SerialNumber.Cmp(serial1) == 0 {
		t.Fatal("损坏的服务端证书应重新签发")
	}
	if _, err := leaf.Verify(x509.VerifyOptions{Roots: caPoolOf(t, second), CurrentTime: e.clk.Now()}); err != nil {
		t.Fatal(err)
	}
	ca2, _ := second.CACertPEM()
	if !bytes.Equal(ca1, ca2) {
		t.Fatal("CA 不应变化")
	}

	// 换成无关 CA 签发的整套服务端文件
	other := newAutoEnv(t)
	other.start(t, "127.0.0.1:8443")
	writeFile(t, filepath.Join(e.dir, serverCertFile), readFileT(t, filepath.Join(other.dir, serverCertFile)))
	writeFile(t, filepath.Join(e.dir, serverKeyFile), readFileT(t, filepath.Join(other.dir, serverKeyFile)))
	third := e.start(t, "127.0.0.1:8443")
	if _, err := leafOf(t, third).Verify(x509.VerifyOptions{Roots: caPoolOf(t, third), CurrentTime: e.clk.Now()}); err != nil {
		t.Fatalf("应重签为本 CA 签发的证书: %v", err)
	}
}

// 私有子目录权限过宽（POSIX 0755 / Windows 授予 Users）时拒绝使用，且不自动修改；CA 私钥权限过宽同样拒绝；
// 服务端私钥权限过宽则视为已暴露：用新密钥重签，新文件恢复私有。
func TestAutoCAPermissionChecks(t *testing.T) {
	t.Run("目录过宽", func(t *testing.T) {
		e := newAutoEnv(t)
		e.start(t, "127.0.0.1:8443")
		widenDir(t, e.dir)
		if _, err := NewTLS(e.opts("127.0.0.1:8443")); err == nil || !strings.Contains(err.Error(), "不安全") {
			t.Fatalf("目录过宽应被拒绝，得到 %v", err)
		}
	})
	t.Run("目录是预先建好的宽权限目录", func(t *testing.T) {
		e := newAutoEnv(t)
		makeWideDir(t, e.dir)
		if _, err := NewTLS(e.opts("127.0.0.1:8443")); err == nil || !strings.Contains(err.Error(), "不安全") {
			t.Fatalf("预先存在的宽权限目录应被拒绝，得到 %v", err)
		}
		if _, err := os.Stat(filepath.Join(e.dir, caKeyFile)); err == nil {
			t.Fatal("不应在不安全的目录里写入私钥")
		}
	})
	t.Run("CA私钥过宽", func(t *testing.T) {
		e := newAutoEnv(t)
		e.start(t, "127.0.0.1:8443")
		widenFile(t, filepath.Join(e.dir, caKeyFile))
		if _, err := NewTLS(e.opts("127.0.0.1:8443")); err == nil {
			t.Fatal("CA 私钥权限过宽应被拒绝")
		}
	})
	t.Run("服务端私钥过宽则重签", func(t *testing.T) {
		e := newAutoEnv(t)
		first := e.start(t, "127.0.0.1:8443")
		serial1 := leafOf(t, first).SerialNumber
		widenFile(t, filepath.Join(e.dir, serverKeyFile))
		second := e.start(t, "127.0.0.1:8443")
		if leafOf(t, second).SerialNumber.Cmp(serial1) == 0 {
			t.Fatal("暴露过的服务端私钥应换新")
		}
		assertPrivateTree(t, e.dir)
	})
}

// 数据目录不存在或不是目录时报错，不会替用户建出整条路径。
func TestAutoCADataDirMustExist(t *testing.T) {
	base := t.TempDir()
	e := &autoEnv{clk: newTestClock(), data: filepath.Join(base, "missing")}
	if _, err := NewTLS(e.opts("127.0.0.1:8443")); err == nil {
		t.Fatal("数据目录不存在应报错")
	}
	file := filepath.Join(base, "f")
	writeFile(t, file, []byte("x"))
	e.data = file
	if _, err := NewTLS(e.opts("127.0.0.1:8443")); err == nil {
		t.Fatal("数据目录是文件应报错")
	}
}

func TestBuildSANs(t *testing.T) {
	got, err := buildSANs("0.0.0.0:8443", []string{"A.Example.com:8443", "[::1]:9", "10.0.0.2", "10.0.0.2:80", "::ffff:10.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, s := range got {
		keys = append(keys, s.key())
	}
	want := "dns:a.example.com dns:localhost ip:10.0.0.2 ip:127.0.0.1 ip:::1"
	if g := strings.Join(keys, " "); g != want {
		t.Fatalf("SAN = %q，期望 %q（0.0.0.0 不计入，重复与 mapped 形式去重）", g, want)
	}
	for _, bad := range []string{"", "*.example.com", "a b", "a/b", "example.com.", "-a.com", "a..com", "1.2.3.999", "ünï.com", "[::1", strings.Repeat("a", 64) + ".com"} {
		if _, err := buildSANs("127.0.0.1:8443", []string{bad}); !errors.Is(err, ErrInvalid) {
			t.Errorf("主机 %q 应被拒绝，得到 %v", bad, err)
		}
	}
	if _, err := buildSANs("127.0.0.1:8443", make([]string, MaxAllowedHosts+1)); !errors.Is(err, ErrInvalid) {
		t.Errorf("主机过多应被拒绝，得到 %v", err)
	}
	// 监听主机是 DNS 名时并入 SAN
	got, err = buildSANs("duohelm.lan:8443", nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, s := range got {
		found = found || s.key() == "dns:duohelm.lan"
	}
	if !found {
		t.Fatalf("监听主机名应并入 SAN: %v", got)
	}
}
