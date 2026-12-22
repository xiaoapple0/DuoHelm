// Package updatecli 是 duohelm 与 duohelm-gateway 共用的 `update check|apply` 命令实现（Issue #87 P8.2c）：
// 把命令行参数、更新清单来源（镜像站 URL 或离线目录）、信任公钥、安装渠道判定与 [update.Updater] 编排接在一起。
// 纯 Go、不依赖 kernel 与 gateway（archtest R3），两个二进制的 cobra 命令只做参数绑定与退出码映射。
//
// # 来源与信任
//
//   - `--manifest-url`：经 [update.Downloader] 取 manifest.json 与 manifest.json.sig（URL 加 ".sig"），之后制品也经它下载。
//     出站只经 egress：目标必须精确出现在 [Env.Sources]（调用方内置的更新源常量，绝不取自命令行、环境变量或清单），强制 HTTPS，
//     不读代理环境变量。没有内置更新源时任何 --manifest-url 都被拒绝（宁可不更新）；
//   - `--offline-dir`：目录里放 manifest.json、manifest.json.sig 与清单 URL 最后一段命名的制品文件，不发任何网络请求；
//     清单签名、size、SHA-256 与防降级的校验与在线完全一致；
//   - 两者互斥；都不给时用 [Env.DefaultManifestURL]，它也为空则是用法错误；
//   - `--pubkey-file`：duohelm-sign 生成的公钥文件（见 [update.ParsePublicKeys]），给出时只信任其中的公钥；不给时用 [Env.TrustKeys]；
//     两者都没有是用法错误。信任集只能由使用者在本机提供，清单自己不能声明信任谁。
//
// # check 与 apply
//
// [Check] 只读：验签并比较版本，报告有没有可用更新、当前渠道与制品是否存在；已是最新（[update.ErrUpToDate]）不是错误。
// 降级、过期、签名无效、当前是 dev 构建一律是错误，不当作“没有更新”。
//
// [Apply] 先要求确认（--yes，或标准输入是终端并输入 update；非终端且无 --yes 以 [UsageError] 拒绝，且发生在任何网络请求与文件改动之前），
// 再判定安装渠道、验签、比较版本并交给 [update.Updater.Apply]：验签 → 下载校验 → 门禁 → 停 daemon → 渠道替换 → 失败回滚。
// 停 daemon 由调用方经 [StopFunc] 注入：它在门禁之后、替换之前被调用，并拿到本次更新的 [update.Plan]（目标版本与制品 SHA-256），
// 内核运行时 CLI 据此经 kernel/client 调 Shutdown，让 daemon 写入 kernel.shutdown 审计（本包与 CLI 都不写审计，R1）。
//
// # 已知边界
//
//   - 本包不重启 daemon：更新（或失败回滚）之后 daemon 保持停止，输出会提示用户自行启动；
//   - 确认提示读标准输入，这个读取本身无法被 ctx 中断：ctx 取消时 [Apply] 立即返回，但读取用的 goroutine 要等输入到来或进程退出才结束；
//   - 渠道判定失败（例如从源码目录运行的开发构建）时 check 仍能报告版本比较结果，只是不报告制品；apply 直接拒绝。
package updatecli

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/internal/update"
)

// ConfirmWord 是交互确认时要求输入的词。
const ConfirmWord = "update"

// maxPubkeyFileSize 是 --pubkey-file 的字节数上限（每行约 80 字节，足够放下几十把轮换中的公钥）。
const maxPubkeyFileSize = 64 << 10

// UsageError 表示命令行用法错误（调用方映射为退出码 2），区别于运行期失败。
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

func usagef(format string, a ...any) error { return &UsageError{Msg: fmt.Sprintf(format, a...)} }

// Env 是一个二进制的更新环境。除 Component 与 CurrentVersion 外全部可空，空值取生产默认。
type Env struct {
	// Component 是清单里的组件名（"duohelm" 或 "duohelm-gateway"），选择制品用。必填。
	Component string
	// CurrentVersion 是本二进制 -ldflags 注入的版本，"dev" 表示开发构建（拒绝更新）。必填。
	CurrentVersion string

	// Sources 是内置更新源白名单（`host:port`），必须是调用方的内置常量。为空表示没有内置更新源：--manifest-url 一律被拒绝。
	Sources []string
	// TrustKeys 是内置信任公钥（key_id → 公钥）；--pubkey-file 给出时被它取代。
	TrustKeys map[string]ed25519.PublicKey
	// DefaultManifestURL 是不给 --manifest-url 与 --offline-dir 时使用的清单地址。
	DefaultManifestURL string
	// RootCAs 非 nil 时用它校验镜像站证书而不是系统根证书（自建镜像与测试）。
	RootCAs *x509.CertPool

	// OS 与 Arch 选择制品，空表示运行本进程的平台。
	OS, Arch string
	// Detect 判定当前安装渠道，nil 表示 [update.DetectCurrent]。
	Detect func() (update.Detection, error)
	// Installer 是 [update.NewInstaller] 的可选项（含可注入的外部命令 Runner）。
	Installer update.InstallerOptions
	// StagingParent 是暂存目录的父目录，空表示按渠道取与安装位置同分区的目录（见 [stagingParentFor]）。
	StagingParent string
	// Now 是取当前时间的来源（清单防冻结），nil 表示 time.Now。
	Now func() time.Time
}

// Options 是一次调用的命令行参数。
type Options struct {
	ManifestURL string
	OfflineDir  string
	PubkeyFile  string
	// Yes 是 --yes：跳过交互确认（仅 apply）。
	Yes bool
}

// IO 是 apply 的交互环境。Stdin 与 IsTerminal 共同决定能否交互确认；任一为 nil 视为非终端（Fail-Closed）。
type IO struct {
	Stdin      io.Reader
	IsTerminal func(io.Reader) bool
	// Prompt 是确认提示的输出位置（应为 stderr，保证 --json 时 stdout 只有结果文档）。
	Prompt io.Writer
}

func (e *Env) osName() string {
	if e.OS != "" {
		return e.OS
	}
	return runtime.GOOS
}

func (e *Env) arch() string {
	if e.Arch != "" {
		return e.Arch
	}
	return runtime.GOARCH
}

func (e *Env) now() time.Time {
	if e.Now != nil {
		return e.Now()
	}
	return time.Now()
}

func (e *Env) detect() (update.Detection, error) {
	if e.Detect != nil {
		return e.Detect()
	}
	return update.DetectCurrent()
}

func (e *Env) validate() error {
	if e.Component == "" || e.CurrentVersion == "" {
		return errors.New("updatecli: Env 缺少 Component 或 CurrentVersion")
	}
	return nil
}

// source 是已解析好的清单来源与信任集。
type source struct {
	manifest, sig []byte
	dl            *update.Downloader
	verifier      *update.Verifier
}

// load 校验参数组合、加载信任集并取得清单与签名。任何一步失败都没有改动本机文件。
func (e *Env) load(ctx context.Context, o Options) (*source, error) {
	if o.ManifestURL != "" && o.OfflineDir != "" {
		return nil, usagef("--manifest-url 与 --offline-dir 互斥，只能给一个")
	}
	manifestURL := o.ManifestURL
	if manifestURL == "" && o.OfflineDir == "" {
		manifestURL = e.DefaultManifestURL
	}
	if manifestURL == "" && o.OfflineDir == "" {
		return nil, usagef("必须用 --manifest-url 指定更新清单地址，或用 --offline-dir 指定离线更新目录")
	}
	trust, err := e.trustSet(o.PubkeyFile)
	if err != nil {
		return nil, err
	}
	src := &source{verifier: &update.Verifier{Trust: trust, Now: e.now}}
	if o.OfflineDir != "" {
		dir, err := filepath.Abs(o.OfflineDir)
		if err != nil {
			return nil, fmt.Errorf("解析 --offline-dir: %w", err)
		}
		if src.manifest, err = readRegular(filepath.Join(dir, "manifest.json"), update.MaxManifestSize); err != nil {
			return nil, fmt.Errorf("读取离线清单: %w", err)
		}
		if src.sig, err = readRegular(filepath.Join(dir, "manifest.json.sig"), update.MaxManifestSize); err != nil {
			return nil, fmt.Errorf("读取离线清单签名: %w", err)
		}
		src.dl = &update.Downloader{LocalDir: dir}
		return src, nil
	}
	sigURL, err := signatureURL(manifestURL)
	if err != nil {
		return nil, err
	}
	src.dl = &update.Downloader{Sources: e.Sources, RootCAs: e.RootCAs}
	if src.manifest, err = src.dl.FetchBytes(ctx, manifestURL, update.MaxManifestSize); err != nil {
		return nil, fmt.Errorf("获取更新清单: %w", err)
	}
	if src.sig, err = src.dl.FetchBytes(ctx, sigURL, update.MaxManifestSize); err != nil {
		return nil, fmt.Errorf("获取更新清单签名: %w", err)
	}
	return src, nil
}

// signatureURL 在清单 URL 的路径后追加 ".sig"，查询串原样保留。
func signatureURL(manifestURL string) (string, error) {
	u, err := url.Parse(manifestURL)
	if err != nil || u.Host == "" || u.Path == "" || strings.HasSuffix(u.Path, "/") {
		return "", usagef("--manifest-url 必须是指向 manifest.json 的完整地址")
	}
	u.Path += ".sig"
	u.RawPath = ""
	return u.String(), nil
}

func (e *Env) trustSet(pubkeyFile string) (*update.TrustSet, error) {
	keys := e.TrustKeys
	if pubkeyFile != "" {
		raw, err := readRegular(pubkeyFile, maxPubkeyFileSize)
		if err != nil {
			return nil, fmt.Errorf("读取 --pubkey-file: %w", err)
		}
		if keys, err = update.ParsePublicKeys(raw); err != nil {
			return nil, fmt.Errorf("解析 --pubkey-file %s: %w", pubkeyFile, err)
		}
	}
	if len(keys) == 0 {
		return nil, usagef("没有可用的信任公钥：本构建未内置更新公钥，请用 --pubkey-file 指定 duohelm-sign 生成的 .pub 文件")
	}
	ts, err := update.NewTrustSet(keys)
	if err != nil {
		return nil, fmt.Errorf("构造信任集: %w", err)
	}
	return ts, nil
}

// readRegular 读取普通文件（不跟随符号链接）并限制字节数；超限或不是普通文件都是错误。
func readRegular(path string, limit int64) ([]byte, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s 不是普通文件", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s 超过 %d 字节", path, limit)
	}
	return b, nil
}

// ArtifactInfo 描述清单里与当前平台、组件和渠道匹配的制品（不含下载地址，地址可能带令牌）。
type ArtifactInfo struct {
	Format string `json:"format"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// CheckResult 是 check 的结果；JSON 字段名固定，只追加不改名。
type CheckResult struct {
	Component       string `json:"component"`
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version"`
	UpdateAvailable bool   `json:"update_available"`
	// Channel 是当前安装渠道；判不出来时为空，原因在 ChannelError。渠道已知但确认不了能否替换时，两者都有值。
	Channel      string `json:"channel,omitempty"`
	ChannelError string `json:"channel_error,omitempty"`
	// Artifact 只在 UpdateAvailable 且清单里有匹配当前平台与渠道的制品时有值。
	Artifact *ArtifactInfo `json:"artifact,omitempty"`
	// ManualUpgrade 非空表示该安装方式（deb、Windows 桌面绿色版）不自动替换，内容是手动升级提示。
	ManualUpgrade string `json:"manual_upgrade,omitempty"`
}

// Check 验签并比较版本，返回是否有可用更新。已是最新不是错误（UpdateAvailable 为 false）。
func Check(ctx context.Context, env Env, o Options) (*CheckResult, error) {
	if err := env.validate(); err != nil {
		return nil, err
	}
	if env.CurrentVersion == update.DevVersion {
		return nil, update.ErrDevVersion
	}
	src, err := env.load(ctx, o)
	if err != nil {
		return nil, err
	}
	m, err := src.verifier.Open(src.manifest, src.sig)
	if err != nil {
		return nil, err
	}
	res := &CheckResult{Component: env.Component, CurrentVersion: env.CurrentVersion, LatestVersion: m.Version.String()}
	switch err := m.CheckUpgrade(env.CurrentVersion); {
	case err == nil:
		res.UpdateAvailable = true
	case errors.Is(err, update.ErrUpToDate):
		return res, nil
	default:
		return nil, err
	}
	det, err := env.detect()
	if err != nil {
		res.ChannelError = err.Error()
		return res, nil
	}
	res.Channel = det.Channel
	art, found := m.Find(env.osName(), env.arch(), env.Component, det.Channel)
	plan := update.Plan{CurrentVersion: env.CurrentVersion, TargetVersion: res.LatestVersion, Channel: det.Channel, Artifact: art}
	if inst, err := update.NewInstaller(det, env.Installer); err == nil {
		if pf, ok := inst.(update.Preflighter); ok {
			switch err := pf.Preflight(ctx, plan); {
			case errors.Is(err, update.ErrManualUpgrade):
				res.ManualUpgrade = err.Error()
				return res, nil
			case err != nil:
				// apply 会以同样的原因拒绝：如实报告，不给出一个应用不了的制品。
				res.ChannelError = err.Error()
				return res, nil
			}
		}
	}
	if found {
		res.Artifact = &ArtifactInfo{Format: art.Format, SHA256: art.SHA256, Size: art.Size}
	}
	return res, nil
}

// WriteCheckHuman 以面向人阅读的文本输出 check 结果（不保证稳定，脚本请用 JSON）。
func WriteCheckHuman(w io.Writer, r *CheckResult) error {
	var b strings.Builder
	switch {
	case !r.UpdateAvailable:
		fmt.Fprintf(&b, "%s 已是最新版本 %s（清单版本 %s）\n", r.Component, r.CurrentVersion, r.LatestVersion)
	default:
		fmt.Fprintf(&b, "%s 有可用更新：%s → %s\n", r.Component, r.CurrentVersion, r.LatestVersion)
		switch {
		case r.ManualUpgrade != "":
			fmt.Fprintf(&b, "渠道 %s 不自动替换：%s\n", r.Channel, r.ManualUpgrade)
		case r.ChannelError != "":
			fmt.Fprintf(&b, "无法确认安装方式，不能应用更新：%s\n", r.ChannelError)
		case r.Artifact == nil:
			fmt.Fprintf(&b, "渠道 %s：清单里没有匹配当前平台的制品\n", r.Channel)
		default:
			fmt.Fprintf(&b, "渠道 %s，制品 %s，%d 字节，sha256 %s\n用 update apply 应用更新\n", r.Channel, r.Artifact.Format, r.Artifact.Size, r.Artifact.SHA256)
		}
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// StopFunc 在门禁通过之后、替换文件之前被调用，必须在 daemon 确认退出之后才返回 nil 错误；p 是本次更新的计划。
// stopped 如实报告“本次是否真的停掉了一个运行中的 daemon”（本机没有 daemon 在运行时为 false、err 为 nil：本包总是调用它，不是跳过），
// 出错时 stopped 仍要如实给出（可能已经停了一半），本包据此提示用户重新启动。
type StopFunc func(ctx context.Context, p update.Plan) (stopped bool, err error)

// ApplyResult 是 apply 的结果；JSON 字段名固定，只追加不改名。
type ApplyResult struct {
	Component      string `json:"component"`
	FromVersion    string `json:"from_version"`
	ToVersion      string `json:"to_version"`
	Updated        bool   `json:"updated"`
	Channel        string `json:"channel,omitempty"`
	DaemonStopped  bool   `json:"daemon_stopped"`
	ArtifactSHA256 string `json:"artifact_sha256,omitempty"`
}

// Apply 执行一次更新，顺序见包注释。已是最新时返回 Updated=false 且不是错误。
// 失败时返回的 [ApplyResult]（若非 nil）如实说明 daemon 是否已被停掉，供调用方提示用户。
func Apply(ctx context.Context, env Env, o Options, in IO, stop StopFunc) (*ApplyResult, error) {
	if err := env.validate(); err != nil {
		return nil, err
	}
	if stop == nil {
		return nil, errors.New("updatecli: Apply 缺少 StopFunc")
	}
	// 非终端且无 --yes：在任何网络请求与文件改动之前拒绝。
	if !o.Yes && (in.Stdin == nil || in.IsTerminal == nil || !in.IsTerminal(in.Stdin)) {
		return nil, usagef("应用更新需要确认：标准输入不是终端，请加 --yes 显式确认")
	}
	if env.CurrentVersion == update.DevVersion {
		return nil, update.ErrDevVersion
	}
	det, err := env.detect()
	if err != nil {
		return nil, fmt.Errorf("判定安装渠道: %w", err)
	}
	inst, err := update.NewInstaller(det, env.Installer)
	if err != nil {
		return nil, err
	}
	src, err := env.load(ctx, o)
	if err != nil {
		return nil, err
	}
	m, err := src.verifier.Open(src.manifest, src.sig)
	if err != nil {
		return nil, err
	}
	res := &ApplyResult{Component: env.Component, FromVersion: env.CurrentVersion, ToVersion: m.Version.String(), Channel: det.Channel}
	switch err := m.CheckUpgrade(env.CurrentVersion); {
	case err == nil:
	case errors.Is(err, update.ErrUpToDate):
		return res, nil
	default:
		return nil, err
	}
	// 渠道可以在确认之前拒绝（deb 与 Windows 桌面绿色版只提示不替换），不让用户白白确认一次。
	if pf, ok := inst.(update.Preflighter); ok {
		art, _ := m.Find(env.osName(), env.arch(), env.Component, det.Channel)
		if err := pf.Preflight(ctx, update.Plan{CurrentVersion: env.CurrentVersion, TargetVersion: res.ToVersion, Channel: det.Channel, Artifact: art}); err != nil {
			return nil, err
		}
	}
	if !o.Yes {
		if err := confirm(ctx, in, env.Component, env.CurrentVersion, res.ToVersion, det.Channel); err != nil {
			return nil, err
		}
	}

	var (
		plan          update.Plan
		daemonStopped bool
	)
	u := &update.Updater{
		Verifier:   src.verifier,
		Downloader: src.dl,
		// 门禁恒放行（平台阶段没有业务状态可检查），同时记下本次计划，交给停机钩子写进 kernel.shutdown 审计。
		Guard: update.GuardFunc(func(_ context.Context, p update.Plan) error { plan = p; return nil }),
		StopDaemon: func(ctx context.Context) error {
			var err error
			daemonStopped, err = stop(ctx, plan)
			return err
		},
		Installer:     inst,
		StagingParent: env.stagingParent(det),
	}
	_, err = u.Apply(ctx, update.ApplyRequest{
		ManifestRaw: src.manifest, SigRaw: src.sig, CurrentVersion: env.CurrentVersion,
		OS: env.osName(), Arch: env.arch(), Component: env.Component,
	})
	res.DaemonStopped = daemonStopped
	res.ArtifactSHA256 = plan.Artifact.SHA256
	if err != nil {
		return res, err
	}
	res.Updated = true
	return res, nil
}

// stagingParent 返回暂存目录的父目录：显式配置优先；archive 取可执行文件所在目录，macos-app 取 .app 的父目录
// （与最终安装位置同分区，安装器才能原子重命名）；nsis 与 deb 不在安装目录里改文件，用系统临时目录。
func (e *Env) stagingParent(d update.Detection) string {
	switch {
	case e.StagingParent != "":
		return e.StagingParent
	case d.Channel == update.ChannelArchive:
		return filepath.Dir(d.ExePath)
	case d.Channel == update.ChannelMacOSApp && d.BundlePath != "":
		return filepath.Dir(d.BundlePath)
	}
	return os.TempDir()
}

// confirm 在终端里提示并要求输入 [ConfirmWord]；其他输入或 ctx 取消都不更新。
func confirm(ctx context.Context, in IO, component, from, to, channel string) error {
	if in.Prompt != nil {
		if _, err := fmt.Fprintf(in.Prompt, "将把 %s 从 %s 更新到 %s（渠道 %s），期间会停止本机运行中的 daemon。确认请输入 %s 并回车：",
			component, from, to, channel, ConfirmWord); err != nil {
			return err
		}
	}
	type line struct {
		s   string
		err error
	}
	ch := make(chan line, 1)
	go func() {
		s, err := bufio.NewReader(in.Stdin).ReadString('\n')
		ch <- line{s, err}
	}()
	select {
	case <-ctx.Done():
		return fmt.Errorf("已取消，未更新: %w", ctx.Err())
	case l := <-ch:
		if strings.TrimSpace(l.s) != ConfirmWord {
			return errors.New("没有输入 " + ConfirmWord + "，已取消，未更新")
		}
		return nil
	}
}

// WriteApplyHuman 以面向人阅读的文本输出 apply 结果。
func WriteApplyHuman(w io.Writer, r *ApplyResult) error {
	var msg string
	switch {
	case !r.Updated:
		msg = fmt.Sprintf("%s 已是最新版本 %s（清单版本 %s），没有更新\n", r.Component, r.FromVersion, r.ToVersion)
	default:
		msg = fmt.Sprintf("%s 已从 %s 更新到 %s（渠道 %s）\n", r.Component, r.FromVersion, r.ToVersion, r.Channel)
		if r.DaemonStopped {
			msg += "更新前运行中的 daemon 已停止，请重新启动它（新版本启动时会补写 kernel.updated 审计）\n"
		}
	}
	_, err := io.WriteString(w, msg)
	return err
}

// WriteJSON 把 v 写成缩进的 JSON 文档。
func WriteJSON(w io.Writer, v any) error {
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", raw)
	return err
}
