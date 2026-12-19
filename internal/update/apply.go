package update

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// 更新编排骨架（Issue #87 P8.2b-1）：[Updater.Apply] 以固定顺序执行
//
//	验签清单（含防冻结、防降级）→ 下载并校验制品 → 安全门禁 → 停 daemon → Installer.Install → 失败时 Installer.Rollback
//
// 顺序固定且每一步都是后一步的前提：任何一步失败都不会进入后面的步骤——验签不过不会发出任何网络请求，
// 摘要不符不会跑门禁，门禁拒绝不会停 daemon，停 daemon 失败不会替换任何文件。只有 Install 失败才触发回滚，
// 因为只有它之后才可能已经改动了安装目录。
//
// 本包受 archtest R3 约束不得导入 kernel，所以“怎样停 daemon”“能不能现在更新”都由调用方经 [StopDaemonFunc] 与
// [PreApplyGuard] 注入（正式使用时，CLI 经 kernel/client 调用 Shutdown 并等待端口关闭）；真实的分渠道替换
// 由 [Installer] 的实现负责（P8.2b-2，渠道判定见 [DetectChannel]、构造见 [NewInstaller]）。
//
// 已知边界：
//   - 停 daemon 之后 Install 失败并回滚成功，旧版本文件完好，但 daemon 仍是停着的；本包不负责重启它，
//     [ApplyResult.DaemonStopped] 如实告知调用方，由调用方提示用户或自行拉起；
//   - 暂存目录是更新器自建的 0700（Windows 为仅本人可访问的 DACL）私有目录，下载完成后到 Install 之间不再重新校验摘要，
//     同一用户下的恶意进程不在防护范围；
//   - 门禁在停 daemon 之前检查一次，停机期间状态变化（例如新订单）不会重新检查。

// 编排环节的哨兵错误，调用方用 errors.Is 判断。
var (
	// ErrGuardRejected 表示安全门禁拒绝了本次更新；此时未停 daemon、未替换任何文件。
	ErrGuardRejected = errors.New("安全门禁拒绝应用更新")
	// ErrStopDaemonFailed 表示停 daemon 失败；此时未替换任何文件。
	ErrStopDaemonFailed = errors.New("停止 daemon 失败，中止更新")
	// ErrInstallFailed 表示渠道安装失败；编排层已调用 Rollback，是否成功见错误链里是否另有 [ErrRollbackFailed]。
	ErrInstallFailed = errors.New("安装更新失败")
	// ErrRollbackFailed 表示安装失败后的回滚本身也失败，安装目录可能处于不一致状态，需要人工介入。
	ErrRollbackFailed = errors.New("回滚失败，安装目录可能不一致")
	// ErrNoArtifact 表示清单里没有与目标平台、组件与安装渠道匹配的制品。
	ErrNoArtifact = errors.New("清单里没有匹配的制品")
	// ErrInvalidUpdater 表示 [Updater] 或 [ApplyRequest] 缺少必填项。缺项一律拒绝，不取“跳过该步骤”的默认。
	ErrInvalidUpdater = errors.New("更新器配置不完整")
)

// DefaultRollbackTimeout 是 [Updater.RollbackTimeout] 为 0 时回滚使用的时限。
const DefaultRollbackTimeout = 2 * time.Minute

// Plan 是交给门禁与安装器的更新计划，描述“将要发生什么”。
type Plan struct {
	CurrentVersion string
	TargetVersion  string
	Channel        string
	Artifact       Artifact
}

// PreApplyGuard 是替换前的安全门禁：调用方注入“现在能不能应用更新”的业务条件
// （平台阶段的默认条件见 [AllowAlways]；业务阶段接入“非交易时段且无在途订单”“无活跃阻断任务”等）。
// 返回非 nil 即拒绝，Fail-Closed：门禁自身出错（读不到状态、超时）同样返回 error，更新不会继续。
type PreApplyGuard interface {
	CheckApply(ctx context.Context, p Plan) error
}

// GuardFunc 把函数适配成 [PreApplyGuard]。
type GuardFunc func(ctx context.Context, p Plan) error

// CheckApply 实现 [PreApplyGuard]。
func (f GuardFunc) CheckApply(ctx context.Context, p Plan) error { return f(ctx, p) }

// AllowAlways 是平台阶段的门禁：没有任何业务状态可检查，恒放行。它必须由调用方显式选用，
// [Updater] 的 Guard 为 nil 时拒绝工作，而不是默认放行。
var AllowAlways PreApplyGuard = GuardFunc(func(context.Context, Plan) error { return nil })

// StopDaemonFunc 请求本机后台 daemon 有序退出，并在确认其已退出（端口关闭、文件锁释放）之后才返回 nil。
// 返回 nil 之前不得让更新继续替换文件。没有 daemon 可停的调用方也必须显式提供（返回 nil），而不是传 nil。
type StopDaemonFunc func(ctx context.Context) error

// InstallRequest 是交给 [Installer] 的一次安装。
type InstallRequest struct {
	Plan
	// ArtifactPath 是已通过 SHA-256 校验的制品文件，位于更新器管理的私有暂存目录里；Install 返回后该目录即被删除。
	ArtifactPath string
	// StagingDir 是同一个私有暂存目录，安装器解压或备份可以放在其中，Apply 返回前会整体清理。
	StagingDir string
}

// Installer 是一个安装渠道的替换实现（archive / macos-app / nsis / deb，见 installer.go；可选实现 [Preflighter] 以便在下载之前拒绝）。
type Installer interface {
	// Channel 返回渠道名（[ChannelArchive] 等），用来在清单里选择对应的制品。
	Channel() string
	// Install 用 req 里已校验的制品替换当前安装。失败时返回 error；它可以已经做过局部回滚，
	// 但编排层仍会随后调用 Rollback，所以两者都必须能在“什么也没改动”或“已回滚”的状态下安全重复调用。
	Install(ctx context.Context, req InstallRequest) error
	// Rollback 把安装恢复到 Install 之前的状态。只在 Install 返回 error 之后被调用。
	Rollback(ctx context.Context, req InstallRequest) error
}

// Updater 持有一次更新所需的全部依赖。所有字段必填，缺任何一项 [Updater.Apply] 都拒绝运行。
type Updater struct {
	Verifier   *Verifier
	Downloader *Downloader
	Guard      PreApplyGuard
	StopDaemon StopDaemonFunc
	Installer  Installer
	// StagingParent 是暂存目录的父目录，应与最终安装位置在同一分区（让安装器能原子重命名），且必须已存在。
	StagingParent string
	// RollbackTimeout 是回滚的时限，0 表示 [DefaultRollbackTimeout]。回滚不受 Apply 的 ctx 取消影响。
	RollbackTimeout time.Duration
}

// ApplyRequest 是一次更新的输入。
type ApplyRequest struct {
	ManifestRaw, SigRaw []byte
	CurrentVersion      string
	// OS、Arch 与 Component 选择制品，与清单里的取值一致（如 "linux"、"amd64"、"duohelm"）。全部必填。
	OS, Arch, Component string
}

// ApplyResult 如实描述 Apply 做到了哪一步，失败时同样返回（非 nil），供调用方决定如何提示用户。
type ApplyResult struct {
	CurrentVersion string
	TargetVersion  string // 验签通过后才有值
	// DaemonStopped 为 true 表示 daemon 已被停掉（无论之后安装成功与否）；失败后调用方应提示或拉起它。
	DaemonStopped bool
	// RolledBack 为 true 表示 Install 失败后 Rollback 已成功执行。
	RolledBack bool
}

func (u *Updater) validate(r ApplyRequest) error {
	var missing []string
	if u.Verifier == nil {
		missing = append(missing, "Verifier")
	}
	if u.Downloader == nil {
		missing = append(missing, "Downloader")
	}
	if u.Guard == nil {
		missing = append(missing, "Guard")
	}
	if u.StopDaemon == nil {
		missing = append(missing, "StopDaemon")
	}
	if u.Installer == nil {
		missing = append(missing, "Installer")
	}
	if u.StagingParent == "" {
		missing = append(missing, "StagingParent")
	}
	if r.CurrentVersion == "" {
		missing = append(missing, "CurrentVersion")
	}
	if r.OS == "" || r.Arch == "" || r.Component == "" {
		missing = append(missing, "OS/Arch/Component")
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: 缺少 %v", ErrInvalidUpdater, missing)
	}
	return nil
}

// Apply 按固定顺序执行一次更新，见本文件顶部说明。返回的 [ApplyResult] 恒非 nil。
func (u *Updater) Apply(ctx context.Context, r ApplyRequest) (*ApplyResult, error) {
	res := &ApplyResult{CurrentVersion: r.CurrentVersion}
	if err := u.validate(r); err != nil {
		return res, err
	}
	if err := ctx.Err(); err != nil {
		return res, err
	}

	// 1. 验签清单（含防冻结、防降级、min_from_version）。
	m, err := u.Verifier.Check(r.ManifestRaw, r.SigRaw, r.CurrentVersion)
	if err != nil {
		return res, err
	}
	res.TargetVersion = m.Version.String()
	channel := u.Installer.Channel()
	art, found := m.Find(r.OS, r.Arch, r.Component, channel)
	plan := Plan{CurrentVersion: r.CurrentVersion, TargetVersion: res.TargetVersion, Channel: channel, Artifact: art}
	// 渠道可以在任何下载与停机之前拒绝（deb 只提示不替换）；此时制品可能并不存在，所以它先于 ErrNoArtifact。
	if pf, ok := u.Installer.(Preflighter); ok {
		if err := pf.Preflight(ctx, plan); err != nil {
			return res, err
		}
	}
	if !found {
		return res, fmt.Errorf("%w: os=%s arch=%s component=%s channel=%s", ErrNoArtifact, r.OS, r.Arch, r.Component, channel)
	}

	stage, err := newStagingDir(u.StagingParent)
	if err != nil {
		return res, err
	}
	defer func() { _ = os.RemoveAll(stage) }()

	// 2. 下载并校验。
	dl, err := u.Downloader.Download(ctx, art, stage)
	if err != nil {
		return res, err
	}
	req := InstallRequest{Plan: plan, ArtifactPath: dl.Path, StagingDir: stage}

	// 3. 安全门禁。
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if err := u.Guard.CheckApply(ctx, plan); err != nil {
		return res, fmt.Errorf("%w: %w", ErrGuardRejected, err)
	}

	// 4. 停 daemon。无论返回什么都不能假定它仍在运行：失败时也可能已经停了一半，所以失败同样不进入安装。
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if err := u.StopDaemon(ctx); err != nil {
		return res, fmt.Errorf("%w: %w", ErrStopDaemonFailed, err)
	}
	res.DaemonStopped = true

	// 5. 安装；失败则回滚。回滚不受 ctx 取消影响（取消正是安装中途失败的常见原因），但有独立时限。
	installErr := u.Installer.Install(ctx, req)
	if installErr == nil {
		return res, nil
	}
	timeout := u.RollbackTimeout
	if timeout <= 0 {
		timeout = DefaultRollbackTimeout
	}
	rbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), timeout)
	defer cancel()
	if rbErr := u.Installer.Rollback(rbCtx, req); rbErr != nil {
		return res, errors.Join(fmt.Errorf("%w: %w", ErrInstallFailed, installErr), fmt.Errorf("%w: %w", ErrRollbackFailed, rbErr))
	}
	res.RolledBack = true
	return res, fmt.Errorf("%w: %w", ErrInstallFailed, installErr)
}

// newStagingDir 在 parent 下创建全新的私有暂存目录（随机名，POSIX 0700，Windows 仅本人可访问的 DACL）。
func newStagingDir(parent string) (string, error) {
	if err := checkStagingDir(parent); err != nil {
		return "", err
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("生成暂存目录名: %w", err)
	}
	dir := filepath.Join(parent, ".duohelm-update-"+hex.EncodeToString(b[:]))
	if err := mkPrivateDir(dir); err != nil {
		return "", fmt.Errorf("创建暂存目录: %w", err)
	}
	return dir, nil
}
