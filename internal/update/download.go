package update

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/internal/egress"
)

// 受控下载（Issue #87 P8.2b-1）：把清单里的一个制品流式下载到调用方指定的暂存目录，边下边算 SHA-256，
// 并强制字节上限。所有网络出站只经 [egress]：目标必须精确出现在 [Downloader.Sources]，强制 HTTPS（含重定向降级），
// 不读取任何代理环境变量；白名单之外的目标在解析与拨号之前就被拒绝，不会有任何数据包发出。
//
// 白名单只能来自调用方内置的更新源常量，绝不能取自清单、环境变量、命令行参数或配置文件：
// 清单虽有签名，但“可下载自哪里”是比“下载什么”更早的信任边界，清单被攻破或签名密钥泄露时它仍要挡住出站。
// 测试里仅以 127.0.0.1 的模拟镜像作为唯一的白名单项。
//
// 校验口径（Fail-Closed）：
//   - 响应必须是 200；Content-Length 已声明且大于上限时在读取正文之前就拒绝；
//   - 上限是 min(制品声明的 size, Downloader.MaxBytes)，按“实际读出的字节”计，不信任 Content-Length；
//     超过上限立即中止（[ErrDownloadTooLarge]），读取不会越过上限一个字节；
//   - 字节数少于声明的 size 是 [ErrSizeMismatch]，摘要不符是 [ErrChecksumMismatch]；
//   - 正文读取结束时 ctx 已取消或超时，一律返回 ctx 的错误（离线模式相同），优先于读取错误、字节数与摘要的判断；
//   - 任何失败（含 ctx 取消、网络中断）都删除临时文件，成功才把它留给调用方，且文件已 fsync 并关闭；
//   - 传输层禁用自动解压：制品本身就是 .tar.gz，服务端若带 Content-Encoding: gzip，摘要仍须对线上原样字节成立。
//
// 已知边界：整体耗时只受调用方 ctx 约束（制品可达数百 MiB，不设固定总时限），传输层只限制建连、TLS 握手与响应头；
// 暂存文件落盘后到被安装器使用之间的篡改（TOCTOU）由私有暂存目录防护，见 [Updater]。

// 下载环节的哨兵错误，调用方用 errors.Is 判断。
var (
	// ErrChecksumMismatch 表示下载内容的 SHA-256 与清单声明不符；临时文件已删除。
	ErrChecksumMismatch = errors.New("制品 SHA-256 与清单声明不符")
	// ErrSizeMismatch 表示下载内容的字节数少于清单声明的 size；临时文件已删除。
	ErrSizeMismatch = errors.New("制品字节数与清单声明不符")
	// ErrDownloadTooLarge 表示下载内容超出字节上限（制品声明的 size 或 [Downloader.MaxBytes]）；临时文件已删除。
	ErrDownloadTooLarge = errors.New("制品超出字节上限")
	// ErrDownloadStatus 表示服务端响应不是 200。
	ErrDownloadStatus = errors.New("下载响应状态码不是 200")
	// ErrInvalidArtifact 表示传入的制品条目不是经 [Verifier] 解析得到的合法条目（摘要或大小非法、URL 缺失）。
	ErrInvalidArtifact = errors.New("制品条目非法")
	// ErrInvalidStagingDir 表示暂存目录不存在、不是目录或是符号链接。
	ErrInvalidStagingDir = errors.New("暂存目录非法")
)

const (
	maxRedirects        = 5
	responseHeaderWait  = 30 * time.Second
	downloadFilePattern = ".duohelm-download-*.part"
)

// Downloader 经 [egress] 下载制品。零值没有任何白名单，会拒绝一切下载。
type Downloader struct {
	// Sources 是内置更新源白名单，每项 `host:port`（规则同 [egress.Policy.Allow]）。来源必须是调用方的内置常量。
	Sources []string
	// MaxBytes 是单个制品的绝对字节上限，0 表示使用 [MaxArtifactSize]；实际上限还会取制品声明的 size 的较小者。
	MaxBytes int64

	// RootCAs 非 nil 时，下载与 [Downloader.FetchBytes] 用它校验服务端证书，而不是系统根证书。
	// 只用于自建镜像或测试里的自签证书；内置的正式更新源应保持 nil（使用系统根证书与默认校验）。
	// 它只换“信任哪些证书”，不放宽白名单与强制 HTTPS。
	RootCAs *x509.CertPool
	// LocalDir 非空表示离线模式（duohelm update --offline-dir）：制品从该目录里读取，不经网络，也不使用 Sources。
	// 文件名取自制品 URL 路径的最后一段，必须是该目录里的普通文件（不跟随符号链接）；
	// 字节上限、size、SHA-256 与失败清理的口径与网络下载完全一致。
	LocalDir string

	// tlsConfig 只供测试注入模拟镜像的自签证书，生产路径恒为 nil（使用系统根证书与默认校验）。
	tlsConfig *tls.Config
}

// Downloaded 描述一个已通过校验、留在暂存目录里的制品文件。
type Downloaded struct {
	Path   string // 暂存文件的完整路径，调用方负责使用后删除
	SHA256 string // 小写十六进制，等于清单声明
	Size   int64
}

func (d *Downloader) limit(declared int64) (int64, error) {
	max := d.MaxBytes
	if max == 0 {
		max = MaxArtifactSize
	}
	if max < 0 {
		return 0, fmt.Errorf("%w: MaxBytes 不能为负", ErrInvalidArtifact)
	}
	if declared > max {
		return 0, fmt.Errorf("%w: 清单声明 %d 字节，上限 %d 字节", ErrDownloadTooLarge, declared, max)
	}
	return declared, nil
}

func (d *Downloader) client() *http.Client {
	tr := egress.NewTransport(egress.Policy{Allow: d.Sources}, true)
	tr.DisableCompression = true
	tr.ResponseHeaderTimeout = responseHeaderWait
	switch {
	case d.tlsConfig != nil:
		tr.TLSClientConfig = d.tlsConfig.Clone()
	case d.RootCAs != nil:
		tr.TLSClientConfig = &tls.Config{RootCAs: d.RootCAs, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= maxRedirects {
				return fmt.Errorf("重定向超过 %d 次", maxRedirects)
			}
			return nil
		},
	}
}

// Download 把 art 下载到 stagingDir 下的临时文件并校验。stagingDir 应与最终安装目录位于同一分区，
// 且是更新器自己创建的私有目录（见 [Updater]）。失败时返回的错误不含 URL 的路径与查询（可能带令牌）。
func (d *Downloader) Download(ctx context.Context, art Artifact, stagingDir string) (_ *Downloaded, err error) {
	if !sha256HexRe.MatchString(art.SHA256) || art.Size <= 0 || art.URL == "" {
		return nil, fmt.Errorf("%w: sha256 / size / url 不合规", ErrInvalidArtifact)
	}
	limit, err := d.limit(art.Size)
	if err != nil {
		return nil, err
	}
	if err := checkStagingDir(stagingDir); err != nil {
		return nil, err
	}
	body, err := d.open(ctx, art, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = body.Close() }()

	f, err := os.CreateTemp(stagingDir, downloadFilePattern)
	if err != nil {
		return nil, fmt.Errorf("创建暂存文件: %w", err)
	}
	path := f.Name()
	closed := false
	defer func() {
		if err == nil {
			return
		}
		if !closed {
			_ = f.Close()
		}
		if rmErr := os.Remove(path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("删除暂存文件 %s 失败: %w", path, rmErr))
		}
	}()

	h := sha256.New()
	// 最多多读 1 字节：读到 limit+1 字节就证明超限，不会把无限流读完。
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(body, limit+1))
	// 先于 err 判断：取消与正文结束竞态时，读到的可能是正常 EOF 或其他读取错误，不能据此报“字节数不符”或当作成功。
	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("读取制品正文: %w", cerr)
	}
	if err != nil {
		return nil, fmt.Errorf("读取制品正文: %w", redactURLError(err))
	}
	if n > limit {
		return nil, fmt.Errorf("%w: 实际读出超过 %d 字节", ErrDownloadTooLarge, limit)
	}
	if n < art.Size {
		return nil, fmt.Errorf("%w: 声明 %d 字节，实际 %d 字节", ErrSizeMismatch, art.Size, n)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != art.SHA256 {
		return nil, fmt.Errorf("%w: 期望 %s，实际 %s", ErrChecksumMismatch, art.SHA256, got)
	}
	if err := f.Sync(); err != nil {
		return nil, fmt.Errorf("同步暂存文件: %w", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("关闭暂存文件: %w", err)
	}
	return &Downloaded{Path: path, SHA256: art.SHA256, Size: n}, nil
}

// open 打开制品内容：离线模式读 [Downloader.LocalDir] 里的文件，否则经 egress 发出 GET 并检查状态码与 Content-Length。
func (d *Downloader) open(ctx context.Context, art Artifact, limit int64) (io.ReadCloser, error) {
	if d.LocalDir != "" {
		return openLocalArtifact(d.LocalDir, art.URL)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, art.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: url 无法构造请求", ErrInvalidArtifact)
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载制品失败: %w", redactURLError(err))
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: %s", ErrDownloadStatus, resp.Status)
	}
	if resp.ContentLength > limit {
		_ = resp.Body.Close()
		return nil, fmt.Errorf("%w: Content-Length %d，上限 %d", ErrDownloadTooLarge, resp.ContentLength, limit)
	}
	return resp.Body, nil
}

// ErrOfflineArtifact 表示离线目录里找不到制品文件，或它不是目录内的普通文件。
var ErrOfflineArtifact = errors.New("离线目录里的制品文件不可用")

// OfflineFileName 返回制品 URL 在离线目录里对应的文件名：URL 路径的最后一段。
// 路径为空或以 "/" 结尾（指向目录）、"."、".."、含路径分隔符或反斜杠、盘符冒号、控制字符的名字一律拒绝，保证结果只能是 dir 下的直接子项。
func OfflineFileName(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", fmt.Errorf("%w: url 非法", ErrOfflineArtifact)
	}
	name := path.Base(u.Path)
	if u.Path == "" || strings.HasSuffix(u.Path, "/") || name == "." || name == ".." || name == "/" || strings.ContainsAny(name, "/\\:") {
		return "", fmt.Errorf("%w: 无法从 url 得到文件名", ErrOfflineArtifact)
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("%w: 文件名含控制字符", ErrOfflineArtifact)
		}
	}
	return name, nil
}

// openLocalArtifact 打开离线目录里与 rawURL 对应的普通文件。目录本身必须是真目录；文件用 Lstat 判定，符号链接与非普通文件一律拒绝。
func openLocalArtifact(dir, rawURL string) (io.ReadCloser, error) {
	if err := checkStagingDir(dir); err != nil {
		return nil, fmt.Errorf("%w: 离线目录: %v", ErrOfflineArtifact, err)
	}
	name, err := OfflineFileName(rawURL)
	if err != nil {
		return nil, err
	}
	p := filepath.Join(dir, name)
	st, err := os.Lstat(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrOfflineArtifact, name, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s 不是普通文件", ErrOfflineArtifact, name)
	}
	f, err := os.Open(p)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrOfflineArtifact, name, err)
	}
	return f, nil
}

// FetchBytes 经 egress 取一个小文件（更新清单与签名）并读入内存，正文最多 maxBytes 字节，多一个字节即 [ErrDownloadTooLarge]。
// 与 [Downloader.Download] 同一套白名单与 HTTPS 约束；响应必须是 200。离线模式（[Downloader.LocalDir]）不使用本方法。
// 正文读取结束时 ctx 已取消或超时则返回 ctx 的错误，不返回内容。返回的错误不含 URL 的路径与查询。
func (d *Downloader) FetchBytes(ctx context.Context, rawURL string, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("%w: maxBytes 必须为正", ErrInvalidArtifact)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: url 无法构造请求", ErrInvalidArtifact)
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载失败: %w", redactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s", ErrDownloadStatus, resp.Status)
	}
	if resp.ContentLength > maxBytes {
		return nil, fmt.Errorf("%w: Content-Length %d，上限 %d", ErrDownloadTooLarge, resp.ContentLength, maxBytes)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	// 先于 err 判断，理由同 Download：否则取消时可能把截断的正文当作成功返回。
	if cerr := ctx.Err(); cerr != nil {
		return nil, fmt.Errorf("读取正文: %w", cerr)
	}
	if err != nil {
		return nil, fmt.Errorf("读取正文: %w", redactURLError(err))
	}
	if int64(len(b)) > maxBytes {
		return nil, fmt.Errorf("%w: 实际读出超过 %d 字节", ErrDownloadTooLarge, maxBytes)
	}
	return b, nil
}

// checkStagingDir 要求暂存目录是已存在的真目录（Lstat，不跟随符号链接）。
func checkStagingDir(dir string) error {
	if dir == "" {
		return fmt.Errorf("%w: 路径为空", ErrInvalidStagingDir)
	}
	fi, err := os.Lstat(dir)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidStagingDir, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s 不是目录（或是符号链接）", ErrInvalidStagingDir, dir)
	}
	return nil
}

// redactURLError 去掉 *url.Error 里的 URL（路径与查询可能带令牌），保留底层原因供 errors.Is 判断。
func redactURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err
	}
	return err
}
