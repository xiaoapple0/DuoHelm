package update

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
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
	if d.tlsConfig != nil {
		tr.TLSClientConfig = d.tlsConfig.Clone()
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
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, art.URL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: url 无法构造请求", ErrInvalidArtifact)
	}
	resp, err := d.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("下载制品失败: %w", redactURLError(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s", ErrDownloadStatus, resp.Status)
	}
	if resp.ContentLength > limit {
		return nil, fmt.Errorf("%w: Content-Length %d，上限 %d", ErrDownloadTooLarge, resp.ContentLength, limit)
	}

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
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, limit+1))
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
