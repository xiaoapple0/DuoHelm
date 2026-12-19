// Package update 是 DuoHelm 的自研更新模块（Issue #87 P8.2a-1 起）：更新清单契约、Ed25519 验签、更新包安全解压、受控下载与更新编排骨架。
// 纯 Go、无 CGO，不依赖 kernel、gateway（archtest R3），所以 duohelm、duohelm-desktop 与 duohelm-gateway 都可以共用；
// 除标准库外只依赖根 internal 的 egress（受控出站，R24 只允许本包与 gatewayclient 导入）与 winacl（Windows 私有暂存目录）。
// 目前交付三块：“清单是否可信、是否应当更新”的判定（P8.2a-1），把已校验的更新包安全解到全新目录的解压器（P8.2a-2，见 [Extract]），
// 以及经 egress 的流式下载校验 [Downloader]、安全门禁 [PreApplyGuard]、停机钩子 [StopDaemonFunc] 与固定顺序的编排 [Updater.Apply]（P8.2b-1，见 apply.go 与 download.go 顶部说明）；
// 安装渠道判定 [DetectChannel] 与四个真实 [Installer]（archive / macos-app / nsis / deb，P8.2b-2，见 installer.go 顶部说明）已经就绪；生产调用方是 internal/updatecli（P8.2c，duohelm update 与 duohelm-gateway update 共用，另有离线目录模式 [Downloader.LocalDir]、小文件下载 [Downloader.FetchBytes] 与公钥文件解析 [ParsePublicKeys]）。发布方的离线签名工具在子目录 cmd/duohelm-sign，不随客户端分发。
//
// # 清单与签名
//
// 发布方在制品旁放两个文件：manifest.json（字段见 [Manifest]：schema_version 固定 1、严格 SemVer 的 version 与 min_from_version、
// RFC 3339 的 published_at 与 expires_at、按 os / arch / component / channel 索引的 artifacts）和分离签名 manifest.json.sig
// （JSON，key_id + 标准 Base64 的 Ed25519 签名，见 [Signature]）。
//
// # 处理顺序（Fail-Closed）
//
// [Verifier.Open] 固定先验签、后解析：先对 manifest.json 的原样字节在 [TrustSet] 里验签，通过后才把同一份字节交给严格解码器，
// 不做任何规范化或重新序列化，所以“被签名的字节”与“被解析的字节”不可能分叉。解码器补上标准库缺失的口径：键名大小写敏感、
// 重复键与未知键拒绝、所有字段必填（缺字段与 null 都拒绝，不取零值）。之后检查防冻结（[ErrManifestExpired]，时钟可注入）。
// [Verifier.Check] 在此之上再做 [Manifest.CheckUpgrade]：dev 构建拒绝自动更新（[ErrDevVersion]）、目标版本低于当前（[ErrDowngrade]）、
// 等于当前（[ErrUpToDate]）、当前版本低于 min_from_version（[ErrBelowMinFrom]）。当前版本不是严格 SemVer 也不是 "dev" 时报
// [ErrInvalidVersion]，绝不当作“可更新”。
//
// # 安全解压
//
// [Extract]（与 [ExtractTarGz]、[ExtractZip]）只解压 .tar.gz 与 .zip，目标目录必须不存在或为空；条目只允许普通文件与目录，
// 符号链接、硬链接、设备等一律拒绝（[ErrUnsafeArchive]），路径必须是不含 ".."、反斜杠、盘符、冒号与 Windows 保留名的相对路径，
// 大小写折叠后重名也拒绝；条目数、单文件字节数与总解压字节数受 [Limits] 约束，按实际读出的字节计、不信任头里声明的大小
// （[ErrArchiveTooLarge]，防 Zip Bomb）。任何一项不合规整包拒绝，并清理已写出的内容。细则与已知边界见 extract.go 顶部注释。
//
// # 下载与编排
//
// [Downloader.Download] 只经 egress 下载：白名单 [Downloader.Sources] 必须是调用方内置的更新源常量（不得取自清单、环境变量或命令行），强制 HTTPS 且不读代理环境变量，
// 流式写入同分区暂存文件并边下边算 SHA-256，字节上限取清单 size 与 [Downloader.MaxBytes] 的较小者；摘要不符返回 [ErrChecksumMismatch]、超限返回 [ErrDownloadTooLarge]，失败一律删除临时文件。
// [Updater.Apply] 固定顺序执行“验签清单 → 下载校验 → 安全门禁 → 停 daemon → Installer.Install → 失败时 Installer.Rollback”，前一步失败绝不进入后一步；
// 任何依赖缺失都拒绝运行（nil 门禁不是放行，nil 停机钩子不是跳过）。
//
// # 渠道安装（P8.2b-2）
//
// [DetectChannel] 按安装标记文件 [ChannelMarkerName] 或无歧义的可执行文件位置判定渠道，判不出或自相矛盾返回 [ErrUnknownChannel]（不默认 archive）；
// [NewInstaller] 据此构造 [ArchiveInstaller]（旧二进制改名 .bak → 新二进制就位 → --version 冒烟 → 失败还原）、[MacOSAppInstaller]
// （整体替换 .app，替换前后 codesign --verify，失败还原）、[NSISInstaller]（静默执行安装包并校验安装后版本，执行后无法回滚）与
// [DebInstaller]（只经 [Preflighter] 在下载之前返回 [ManualUpgradeError]，绝不替换）。各安装器的回滚只撤销本次 Install 自己做过的改动；
// 外部命令经可注入的 [Runner]。已知边界见各 install_*.go 顶部注释。
//
// # 已知边界
//
//   - 防降级只比较清单声明的版本与调用方传入的当前版本；它不记录“曾经见过的最高版本”，所以攻击者无法让客户端装回旧版本，
//     但也无法阻止一份合法签名的旧清单在未过期前被重放给尚未升级的客户端（那只会得到 [ErrDowngrade] 或 [ErrUpToDate]）。
//     防冻结靠 expires_at 限定回放窗口。
//   - 预发布版本按 SemVer 优先级参与比较（1.2.0-rc.1 低于 1.2.0）；清单是否发布预发布版本由发布方决定，本包不区分更新通道。
//   - 签名只覆盖 manifest.json；制品本身靠清单里的 sha256 与 size 约束，由后续的下载环节校验。
//   - 信任集由调用方内置或从文件加载，本包不负责分发与吊销公钥；轮换靠同时放入新旧公钥。
package update

import (
	"errors"
	"fmt"
	"time"
)

// 哨兵错误。调用方用 errors.Is 判断；所有包装信息都不含清单内容之外的敏感数据。
var (
	// ErrInvalidManifest 表示清单大小越界或内容不符合契约（已通过验签之后才会出现内容类原因）。
	ErrInvalidManifest = errors.New("更新清单非法")
	// ErrInvalidSignature 表示 manifest.json.sig 不符合格式。
	ErrInvalidSignature = errors.New("清单签名文件非法")
	// ErrUnknownKey 表示签名声明的 key_id 不在信任集内。
	ErrUnknownKey = errors.New("签名的 key_id 不在信任集内")
	// ErrBadSignature 表示签名与清单字节不匹配（含清单被篡改）。
	ErrBadSignature = errors.New("清单签名校验失败")
	// ErrManifestExpired 表示当前时间晚于清单的 expires_at（防冻结）。
	ErrManifestExpired = errors.New("更新清单已过期")
	// ErrDowngrade 表示清单版本低于当前版本（防降级）。
	ErrDowngrade = errors.New("清单版本低于当前版本，拒绝降级")
	// ErrUpToDate 表示清单版本等于当前版本，没有可更新内容。
	ErrUpToDate = errors.New("当前已是清单声明的版本")
	// ErrBelowMinFrom 表示当前版本低于清单的 min_from_version，不能直接升级到该版本。
	ErrBelowMinFrom = errors.New("当前版本低于清单要求的 min_from_version，需先升级到中间版本")
	// ErrDevVersion 表示当前是未注入真实版本号的开发构建（版本为 "dev"），拒绝自动更新。
	ErrDevVersion = errors.New("当前是 dev 开发构建，不支持自动更新（请使用 -ldflags 注入真实 SemVer 的发布构建）")
	// ErrInvalidVersion 表示传入的当前版本既不是严格 SemVer 也不是 "dev"。
	ErrInvalidVersion = errors.New("当前版本号不是严格 SemVer")
)

// DevVersion 是未经 -ldflags 注入时二进制里 version 变量的默认值。
const DevVersion = "dev"

// Verifier 验证并解析更新清单。Now 为空时使用 time.Now；测试通过它注入时钟。
type Verifier struct {
	Trust *TrustSet
	Now   func() time.Time
}

func (v *Verifier) now() time.Time {
	if v.Now != nil {
		return v.Now()
	}
	return time.Now()
}

// Open 先对 manifestRaw 的原样字节验签，通过后才严格解析，最后检查是否过期。不比较当前版本。
func (v *Verifier) Open(manifestRaw, sigRaw []byte) (*Manifest, error) {
	if v == nil || v.Trust == nil {
		return nil, errors.New("Verifier 缺少信任集")
	}
	if _, err := v.Trust.Verify(manifestRaw, sigRaw); err != nil {
		return nil, err
	}
	m, err := parseManifest(manifestRaw)
	if err != nil {
		return nil, err
	}
	if v.now().After(m.ExpiresAt) {
		return nil, fmt.Errorf("%w: expires_at=%s", ErrManifestExpired, m.ExpiresAt.UTC().Format(time.RFC3339))
	}
	return m, nil
}

// Check 在 [Verifier.Open] 之外判定能否从 currentVersion 更新到清单版本。
// 当前版本为 "dev" 时先于一切处理直接拒绝，不读取清单。
func (v *Verifier) Check(manifestRaw, sigRaw []byte, currentVersion string) (*Manifest, error) {
	if currentVersion == DevVersion {
		return nil, ErrDevVersion
	}
	m, err := v.Open(manifestRaw, sigRaw)
	if err != nil {
		return nil, err
	}
	if err := m.CheckUpgrade(currentVersion); err != nil {
		return nil, err
	}
	return m, nil
}

// CheckUpgrade 判定能否从 currentVersion 更新到本清单的版本：
// 仅当 Version > currentVersion 且 currentVersion >= min_from_version 时返回 nil。
func (m *Manifest) CheckUpgrade(currentVersion string) error {
	if currentVersion == DevVersion {
		return ErrDevVersion
	}
	cur, err := ParseSemVer(currentVersion)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidVersion, err)
	}
	switch c := m.Version.Compare(cur); {
	case c < 0:
		return fmt.Errorf("%w: 当前 %s，清单 %s", ErrDowngrade, cur, m.Version)
	case c == 0:
		return fmt.Errorf("%w: %s", ErrUpToDate, cur)
	}
	if cur.Compare(m.MinFromVersion) < 0 {
		return fmt.Errorf("%w: 当前 %s，要求至少 %s", ErrBelowMinFrom, cur, m.MinFromVersion)
	}
	return nil
}
