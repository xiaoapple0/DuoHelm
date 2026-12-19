package update

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// deb 渠道（Issue #87 P8.2b-2）：只做“检查与提示”，绝不替换。deb 装的二进制归 root 且受 dpkg 管理，
// 重命名或覆盖会让 dpkg 数据库与磁盘不一致，卸载与升级都会出问题；升级只能由 apt 源或手动安装新 deb 完成。
//
// 拒绝发生在最早的位置：[DebInstaller.Preflight] 在 [Updater.Apply] 下载之前就返回 [ManualUpgradeError]，
// 所以不会白下载一个用不上的 deb、也不会白白停掉正在运行的 daemon。Install 自身同样拒绝（防御：有人绕过 Apply 直接调用它），
// Rollback 是空操作，因为它从不改动任何东西。

var debPackageRe = regexp.MustCompile(`^[a-z0-9][a-z0-9+.-]+$`)

// ManualUpgradeError 携带手动升级提示，满足 errors.Is(err, [ErrManualUpgrade])。
type ManualUpgradeError struct {
	CurrentVersion string
	TargetVersion  string
	// URL 是清单里 deb 制品的下载地址，清单里没有 deb 制品时为空。
	URL string
	// Package 是软件包名，空表示未配置。
	Package string
}

func (e *ManualUpgradeError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v：有新版本 %s（当前 %s）。deb 安装的程序由 dpkg 管理，更新器不会替换它", ErrManualUpgrade, e.TargetVersion, e.CurrentVersion)
	if p := e.Package; debPackageRe.MatchString(p) {
		fmt.Fprintf(&b, "；请运行：sudo apt update && sudo apt install --only-upgrade %s", p)
	} else {
		b.WriteString("；请通过 apt 升级 DuoHelm 软件包")
	}
	if u := stripControl(e.URL); u != "" {
		fmt.Fprintf(&b, "；或手动下载 %s 后运行 sudo apt install ./<下载的文件>", u)
	}
	return b.String()
}

// Is 让 errors.Is(err, ErrManualUpgrade) 成立。
func (e *ManualUpgradeError) Is(target error) bool { return target == ErrManualUpgrade }

// DebInstaller 是 deb 渠道的 [Installer]，只提示不替换。
type DebInstaller struct {
	// Package 是 apt 软件包名（小写字母、数字与 + . -），为空或不合规时提示里不写具体包名。
	Package string
}

// Channel 实现 [Installer]。
func (*DebInstaller) Channel() string { return ChannelDeb }

func (d *DebInstaller) advice(p Plan) error {
	return &ManualUpgradeError{CurrentVersion: p.CurrentVersion, TargetVersion: p.TargetVersion, URL: p.Artifact.URL, Package: d.Package}
}

// Preflight 实现 [Preflighter]，恒返回 [ManualUpgradeError]。
func (d *DebInstaller) Preflight(_ context.Context, p Plan) error { return d.advice(p) }

// Install 实现 [Installer]，恒拒绝，不改动任何文件。
func (d *DebInstaller) Install(_ context.Context, req InstallRequest) error {
	return d.advice(req.Plan)
}

// Rollback 实现 [Installer]：从未改动任何东西，无事可做。
func (*DebInstaller) Rollback(context.Context, InstallRequest) error { return nil }
