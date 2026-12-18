package remote

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	// AutoCADirName 是 [TLSAutoCA] 模式在数据目录下使用的私有子目录名（POSIX 0700，Windows 仅本人可访问的 DACL）。
	AutoCADirName = "remote-tls"

	caCertFile     = "ca.pem"
	caKeyFile      = "ca.key"
	serverCertFile = "server.pem"
	serverKeyFile  = "server.key"

	caValidity     = 10 * 365 * 24 * time.Hour
	serverValidity = 365 * 24 * time.Hour
	// renewBefore 是服务端证书到期前多久开始重新签发。
	renewBefore = 30 * 24 * time.Hour
)

// 自签 CA 的使用方式：
//
//   - 首次启动在数据目录下新建私有子目录 [AutoCADirName]，生成 ECDSA P-256 的 CA（10 年）与服务端证书（1 年，
//     不超过 CA 有效期），文件为 ca.pem / ca.key / server.pem / server.key，私钥与证书文件都只有本人可读写；
//   - 之后每次启动复用同一个 CA（用户已经信任它），服务端证书的 SAN 与期望不一致（监听主机或允许主机变了）、
//     不能被 CA 验证、损坏或 30 天内到期时，用同一个 CA 重新签发；
//   - 不会静默重建 CA：ca.pem 存在而 ca.key 缺失、损坏、与证书不匹配，或 CA 已过期，都返回错误并提示删除子目录后
//     重新信任（重建会让已导入旧 CA 的设备全部失效，必须由人决定）。只有 ca.pem 不存在（含首次启动写到一半崩溃，
//     此时 CA 还没有被导出过）才会生成新的 CA。
//
// 服务端证书的 SAN：localhost、127.0.0.1、::1，监听地址的主机（具体 IP 或主机名；0.0.0.0 与 :: 不计），
// 以及 [TLSOptions.Hosts]。

// san 是服务端证书的一个主体备用名：IP 或 DNS 名。
type san struct {
	ip  netip.Addr // 有效时是 IP，否则用 dns
	dns string
}

func (s san) key() string {
	if s.ip.IsValid() {
		return "ip:" + s.ip.String()
	}
	return "dns:" + s.dns
}

// buildSANs 由监听地址与额外主机构造去重、排序后的 SAN 列表。主机不合规返回 [ErrInvalid]。
func buildSANs(listenAddr string, hosts []string) ([]san, error) {
	if len(hosts) > MaxAllowedHosts {
		return nil, fmt.Errorf("%w: hosts 有 %d 项，超过上限 %d", ErrInvalid, len(hosts), MaxAllowedHosts)
	}
	set := map[string]san{}
	add := func(s san) { set[s.key()] = s }
	add(san{dns: "localhost"})
	add(san{ip: netip.MustParseAddr("127.0.0.1")})
	add(san{ip: netip.MustParseAddr("::1")})
	if listenAddr != "" {
		host, _, err := net.SplitHostPort(listenAddr)
		if err != nil {
			return nil, fmt.Errorf("%w: listen_addr: %v", ErrInvalid, err)
		}
		s, err := parseSANHost(host)
		if err != nil {
			return nil, err
		}
		if !s.ip.IsValid() || !s.ip.IsUnspecified() {
			add(s)
		}
	}
	for _, h := range hosts {
		s, err := parseSANHost(h)
		if err != nil {
			return nil, err
		}
		add(s)
	}
	out := make([]san, 0, len(set))
	for _, s := range set {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b san) int { return strings.Compare(a.key(), b.key()) })
	return out, nil
}

// parseSANHost 把 host、host:port 或 [v6]:port 解析成 SAN。通配符、空白、斜杠、尾部的点与全数字末级标签
// （形似但不是合法 IP）一律拒绝。
func parseSANHost(h string) (san, error) {
	orig := h
	bad := func(why string) (san, error) {
		return san{}, fmt.Errorf("%w: 主机 %q 不能用作证书 SAN：%s", ErrInvalid, orig, why)
	}
	if host, _, err := net.SplitHostPort(h); err == nil {
		h = host
	}
	if strings.HasPrefix(h, "[") || strings.HasSuffix(h, "]") { // 方括号只用于 IPv6 字面量，且必须成对
		inner, ok := strings.CutSuffix(strings.TrimPrefix(h, "["), "]")
		if !ok || !strings.HasPrefix(h, "[") || !strings.Contains(inner, ":") {
			return bad("方括号不成对或不是 IPv6 字面量")
		}
		h = inner
	}
	h = strings.ToLower(h)
	if h == "" || len(h) > MaxHostBytes {
		return bad("为空或过长")
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return san{ip: ip.WithZone("").Unmap()}, nil
	}
	labels := strings.Split(h, ".")
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return bad("标签为空、过长或以连字符开头结尾")
		}
		for _, r := range l {
			if ok := r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-'; !ok {
				return bad("只允许小写字母、数字与连字符")
			}
		}
	}
	if last := labels[len(labels)-1]; strings.Trim(last, "0123456789") == "" {
		return bad("末级标签全是数字，形似非法 IP")
	}
	return san{dns: h}, nil
}

func sansOfCert(c *x509.Certificate) []string {
	out := make([]string, 0, len(c.DNSNames)+len(c.IPAddresses))
	for _, d := range c.DNSNames {
		out = append(out, san{dns: strings.ToLower(d)}.key())
	}
	for _, ip := range c.IPAddresses {
		if a, ok := netip.AddrFromSlice(ip); ok {
			out = append(out, san{ip: a.WithZone("").Unmap()}.key())
		}
	}
	slices.Sort(out)
	return out
}

// caMaterial 是已加载的 CA。
type caMaterial struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func (t *TLS) loadAutoCALocked(now time.Time) error {
	dir, err := ensurePrivateDir(t.dataDir)
	if err != nil {
		return err
	}
	ca, err := loadOrCreateCA(dir, now)
	if err != nil {
		return err
	}
	c, err := loadOrIssueServer(dir, ca, t.sans, now)
	if err != nil {
		return err
	}
	t.caPEM = ca.pem
	t.install(c)
	return nil
}

// ensurePrivateDir 在已存在的 dataDir 下确保私有子目录存在且仍然私有，返回它的路径。
// 子目录已存在但权限过宽、属主不对或是符号链接时返回错误，不自动修改。
func ensurePrivateDir(dataDir string) (string, error) {
	fi, err := os.Stat(dataDir)
	if err != nil {
		return "", fmt.Errorf("数据目录: %w", err)
	}
	if !fi.IsDir() {
		return "", fmt.Errorf("数据目录 %s 不是目录", dataDir)
	}
	dir := filepath.Join(dataDir, AutoCADirName)
	if _, err := os.Lstat(dir); errors.Is(err, fs.ErrNotExist) {
		if err := makePrivateDir(dir); err != nil && !errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("创建私有目录 %s: %w", dir, err)
		}
	} else if err != nil {
		return "", fmt.Errorf("检查私有目录 %s: %w", dir, err)
	}
	if err := checkPrivateDir(dir); err != nil {
		return "", fmt.Errorf("私有目录 %s 不安全: %w", dir, err)
	}
	return dir, nil
}

func loadOrCreateCA(dir string, now time.Time) (*caMaterial, error) {
	pemBytes, err := readPrivateFile(filepath.Join(dir, caCertFile))
	if errors.Is(err, fs.ErrNotExist) {
		return createCA(dir, now)
	}
	if err != nil {
		return nil, fmt.Errorf("读取 CA 证书: %w", err)
	}
	hint := fmt.Sprintf("（不会自动重新生成 CA；确需重建请删除 %s 后重新信任新的 CA）", dir)
	cert, err := parseCertPEM(pemBytes)
	if err != nil {
		return nil, fmt.Errorf("CA 证书损坏: %w%s", err, hint)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("%s 不是 CA 证书%s", caCertFile, hint)
	}
	if now.Add(clockSkew).Before(cert.NotBefore) || !now.Before(cert.NotAfter) {
		return nil, fmt.Errorf("CA 证书不在有效期内（%s 至 %s）%s",
			cert.NotBefore.UTC().Format(time.RFC3339), cert.NotAfter.UTC().Format(time.RFC3339), hint)
	}
	keyPEM, err := readPrivateFile(filepath.Join(dir, caKeyFile))
	if err != nil {
		return nil, fmt.Errorf("读取 CA 私钥: %w%s", err, hint)
	}
	key, err := parseECKeyPEM(keyPEM)
	if err != nil {
		return nil, fmt.Errorf("CA 私钥损坏: %w%s", err, hint)
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, fmt.Errorf("CA 私钥与证书不匹配%s", hint)
	}
	return &caMaterial{cert: cert, key: key, pem: pemBytes}, nil
}

func createCA(dir string, now time.Time) (*caMaterial, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("生成 CA 密钥: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "DuoHelm Remote CA", Organization: []string{"DuoHelm"}},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              now.Add(caValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("签发 CA 证书: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("解析新签发的 CA 证书: %w", err)
	}
	keyPEM, err := encodeECKeyPEM(key)
	if err != nil {
		return nil, err
	}
	// 先写私钥再写证书：证书文件存在就意味着一对文件都已经完整（崩溃在两次写之间时，下次启动重新生成，
	// 而此时用户还没有机会导出并信任 CA）。
	if err := writePrivateFile(dir, caKeyFile, keyPEM); err != nil {
		return nil, fmt.Errorf("写入 CA 私钥: %w", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	if err := writePrivateFile(dir, caCertFile, pemBytes); err != nil {
		return nil, fmt.Errorf("写入 CA 证书: %w", err)
	}
	return &caMaterial{cert: cert, key: key, pem: pemBytes}, nil
}

// loadOrIssueServer 复用仍然合格的服务端证书，否则用 ca 重新签发。服务端证书只是 CA 的派生物，
// 损坏或不合格时直接重签是安全的（客户端信任的是 CA）。
func loadOrIssueServer(dir string, ca *caMaterial, sans []san, now time.Time) (*tls.Certificate, error) {
	if c, ok := reuseServer(dir, ca, sans, now); ok {
		return c, nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("生成服务端密钥: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, err
	}
	notAfter := now.Add(serverValidity)
	if notAfter.After(ca.cert.NotAfter) {
		notAfter = ca.cert.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "DuoHelm Remote Server", Organization: []string{"DuoHelm"}},
		NotBefore:             now.Add(-clockSkew),
		NotAfter:              notAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	for _, s := range sans {
		if s.ip.IsValid() {
			tmpl.IPAddresses = append(tmpl.IPAddresses, net.IP(s.ip.AsSlice()))
		} else {
			tmpl.DNSNames = append(tmpl.DNSNames, s.dns)
		}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		return nil, fmt.Errorf("签发服务端证书: %w", err)
	}
	keyPEM, err := encodeECKeyPEM(key)
	if err != nil {
		return nil, err
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	c, err := parsePair(certPEM, keyPEM, now)
	if err != nil {
		return nil, fmt.Errorf("校验新签发的服务端证书: %w", err)
	}
	if err := writePrivateFile(dir, serverKeyFile, keyPEM); err != nil {
		return nil, fmt.Errorf("写入服务端私钥: %w", err)
	}
	if err := writePrivateFile(dir, serverCertFile, certPEM); err != nil {
		return nil, fmt.Errorf("写入服务端证书: %w", err)
	}
	return c, nil
}

// reuseServer 判断磁盘上的服务端证书是否仍然合格：能读取（含私钥权限校验）、与私钥匹配、能被 ca 验证、
// SAN 与期望完全一致、距到期超过 [renewBefore]（或本来就被 CA 的有效期截断）。任何一项不满足都返回 false。
func reuseServer(dir string, ca *caMaterial, sans []san, now time.Time) (*tls.Certificate, bool) {
	certPEM, err := readPrivateFile(filepath.Join(dir, serverCertFile))
	if err != nil {
		return nil, false
	}
	keyPEM, err := readPrivateFile(filepath.Join(dir, serverKeyFile))
	if err != nil {
		return nil, false
	}
	c, err := parsePair(certPEM, keyPEM, now)
	if err != nil {
		return nil, false
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.cert)
	if _, err := c.Leaf.Verify(x509.VerifyOptions{
		Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}); err != nil {
		return nil, false
	}
	want := make([]string, 0, len(sans))
	for _, s := range sans {
		want = append(want, s.key())
	}
	slices.Sort(want)
	if !slices.Equal(want, sansOfCert(c.Leaf)) {
		return nil, false
	}
	if c.Leaf.NotAfter.Sub(now) < renewBefore && c.Leaf.NotAfter.Before(ca.cert.NotAfter) {
		return nil, false
	}
	return c, true
}

// ReadCACert 读取数据目录下已生成的自签 CA 公钥证书 PEM（只含一个 CERTIFICATE 块），不启动 TLS、不生成任何东西，
// 供本机 CLI 在服务未运行时导出。文件不存在时返回满足 errors.Is(err, fs.ErrNotExist) 的错误。
// 不校验有效期（没有注入时钟）；有效期由 [NewTLS] 在加载时校验。
func ReadCACert(dataDir string) ([]byte, error) {
	data, err := readPrivateFile(filepath.Join(dataDir, AutoCADirName, caCertFile))
	if err != nil {
		return nil, fmt.Errorf("remote: 读取 CA 证书: %w", err)
	}
	cert, err := parseCertPEM(data)
	if err != nil {
		return nil, fmt.Errorf("remote: CA 证书损坏: %w", err)
	}
	if !cert.IsCA {
		return nil, fmt.Errorf("remote: %s 不是 CA 证书", caCertFile)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), nil
}

func parseCertPEM(data []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("不是 PEM 编码的 CERTIFICATE")
	}
	return x509.ParseCertificate(b.Bytes)
}

func encodeECKeyPEM(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("编码私钥: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), nil
}

func parseECKeyPEM(data []byte) (*ecdsa.PrivateKey, error) {
	b, _ := pem.Decode(data)
	if b == nil || b.Type != "PRIVATE KEY" {
		return nil, errors.New("不是 PEM 编码的 PRIVATE KEY")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, err
	}
	ec, ok := k.(*ecdsa.PrivateKey)
	if !ok {
		return nil, errors.New("不是 ECDSA 私钥")
	}
	return ec, nil
}

func newSerial() (*big.Int, error) {
	n, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
	if err != nil {
		return nil, fmt.Errorf("生成证书序列号: %w", err)
	}
	return n.Add(n, big.NewInt(1)), nil // 序列号必须为正
}

// readPrivateFile 读取私有目录里的文件：先打开，再按同一个句柄校验权限（POSIX 没有组与其他用户的权限位，
// Windows 的 DACL 只允许本人、SYSTEM 与 Administrators），所以没有“先检查、再读取”之间被替换的间隙。
func readPrivateFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if err := checkKeyFile(f, fi, path); err != nil {
		return nil, err
	}
	return readBoundedFile(f, path)
}

// writePrivateFile 把 data 原子写进私有目录 dir 的 name：在同一目录建临时文件，收紧权限（Windows 上复核继承来的
// DACL，复核失败就不落盘）、写入、fsync，再重命名覆盖。
func writePrivateFile(dir, name string, data []byte) (err error) {
	f, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	if err = restrictFile(f); err != nil {
		return err
	}
	if _, err = f.Write(data); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = os.Rename(tmp, filepath.Join(dir, name)); err != nil {
		return err
	}
	syncDir(dir)
	return nil
}
