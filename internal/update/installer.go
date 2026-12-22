package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// 分渠道安装器（Issue #87 P8.2b-2）：把 [Installer] 的四个真实实现与渠道判定 [DetectChannel] 接起来。
//
//	archive   压缩包安装，目录用户可写：旧二进制 → <exe>.bak，新二进制就位，--version 冒烟，失败还原（install_archive.go）；
//	          Windows 桌面绿色版（同目录有 duohelm-desktop.exe）只提示手动升级，不替换
//	macos-app 整体替换 .app 包，替换前后 codesign --verify，失败还原旧包（install_macos.go）
//	nsis      静默执行已验签的 NSIS 安装包，再校验安装后版本号；安装包自己负责替换，无法回滚（install_nsis.go）
//	deb       只提示新版本与升级方式，绝不替换（install_deb.go）
//
// 共同口径：
//   - 每个安装器的 Install 与 Rollback 都可以在“什么也没改动”或“已回滚”的状态下重复调用（见 [Installer]）；
//     Rollback 只撤销本安装器这一次 Install 自己做过的改动，不依据磁盘上“恰好存在的备份”行事——
//     上一次遗留的备份与这一次无关，把它还原回去会把一份好的新安装覆盖成陈旧版本；
//   - 渠道不匹配、路径不合规、缺少必填项一律拒绝，不回退到别的渠道；
//   - 新版本是否真的是清单声明的版本，由 --version 输出中与 [Plan.TargetVersion] 完全相等的词判定（[ErrVersionMismatch]）。

// 渠道安装环节的哨兵错误，调用方用 errors.Is 判断。
var (
	// ErrManualUpgrade 表示该安装方式（deb、Windows 桌面绿色版）不支持自动替换，错误里带有手动升级提示；此时未下载、未停 daemon、未改动任何文件。
	ErrManualUpgrade = errors.New("该安装方式不支持自动替换，请手动升级")
	// ErrVersionMismatch 表示新二进制 --version 的输出里没有清单声明的版本号。
	ErrVersionMismatch = errors.New("新版本自检的版本号与清单不符")
	// ErrBadPackage 表示更新包的内容不符合渠道约定（找不到目标二进制 / .app、有多个候选、格式不被该渠道支持）。
	ErrBadPackage = errors.New("更新包内容不符合渠道要求")
	// ErrSignatureInvalid 表示 codesign --verify 拒绝了 .app 包（替换前的新包或替换后的安装结果）。
	ErrSignatureInvalid = errors.New("macOS 代码签名校验失败")
	// ErrRollbackUnsupported 表示渠道已经开始改动安装目录、而它没有回滚手段（NSIS 安装包执行之后）。
	ErrRollbackUnsupported = errors.New("该渠道在安装包执行之后无法自动回滚")
)

// Preflighter 是可选接口：[Updater.Apply] 在选出制品之后、创建暂存目录与下载之前调用它。
// 返回非 nil 就中止更新，不下载、不过门禁、不停 daemon、不改动任何文件。deb 渠道与 Windows 桌面绿色版借此只给出升级提示而不白白停掉 daemon。
// 制品在清单里不存在时 plan.Artifact 为零值，Preflight 仍会被调用（deb 的提示不依赖制品）。
type Preflighter interface {
	Preflight(ctx context.Context, p Plan) error
}

// InstallerOptions 是 [NewInstaller] 的可选项。
type InstallerOptions struct {
	// Runner 执行外部命令；nil 表示 [ExecRunner]。
	Runner Runner
	// DebPackage 是 deb 渠道提示里的软件包名，空表示提示里不写具体包名。
	DebPackage string
	// NSISInstallDir 是传给 NSIS 安装包 /D= 的安装目录，空表示不传（由安装包按注册表里的原安装目录或默认目录处理）。
	NSISInstallDir string
}

// NewInstaller 按渠道判定结果构造对应的 [Installer]。未知渠道返回 [ErrUnknownChannel]。
func NewInstaller(d Detection, o InstallerOptions) (Installer, error) {
	if d.ExePath == "" {
		return nil, fmt.Errorf("%w: 判定结果缺少可执行文件路径", ErrInvalidUpdater)
	}
	switch d.Channel {
	case ChannelArchive:
		return &ArchiveInstaller{ExePath: d.ExePath, Runner: o.Runner}, nil
	case ChannelMacOSApp:
		if d.BundlePath == "" {
			return nil, fmt.Errorf("%w: macos-app 判定结果缺少 .app 路径", ErrInvalidUpdater)
		}
		return &MacOSAppInstaller{BundlePath: d.BundlePath, Runner: o.Runner}, nil
	case ChannelNSIS:
		return &NSISInstaller{InstalledExe: d.ExePath, InstallDir: o.NSISInstallDir, Runner: o.Runner}, nil
	case ChannelDeb:
		return &DebInstaller{Package: o.DebPackage}, nil
	}
	return nil, fmt.Errorf("%w: %q", ErrUnknownChannel, d.Channel)
}

func runnerOrDefault(r Runner) Runner {
	if r == nil {
		return ExecRunner{}
	}
	return r
}

// removeIfExists 删除 path（文件或目录树）；不存在不算错误。
func removeIfExists(path string) error {
	if _, err := os.Lstat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return os.RemoveAll(path)
}

// stripControl 去掉控制字符，用于把清单或外部程序给出的文本放进提示与错误信息。
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}
