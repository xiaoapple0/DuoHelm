package update

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// nsis 渠道（Issue #87 P8.2b-2，仅 Windows）：安装目录通常在 Program Files、替换需要提权，所以更新器不自己动文件，
// 而是在 [Updater.Apply] 已经有序停掉 daemon 之后，静默执行下载并通过 SHA-256 校验的新 NSIS 安装包，由安装包自己完成替换，
// 随后运行安装后的 <InstalledExe> --version，要求版本号等于清单声明。
//
// 命令行是 `<安装包> /S [/D=<目录>]`。NSIS 的约定：/S 为静默；/D= 必须是最后一个参数，且路径不得加引号（即使含空格），
// 所以用 [Command.Verbatim] 原样拼接，不让 Go 的参数转义插手。安装包需要管理员权限而更新器未提权时，
// Windows 上 [ExecRunner] 改经 ShellExecuteEx 启动，由系统弹出 UAC 让用户确认（见 elevate_windows.go）。
//
// 回滚：NSIS 安装包一旦开始执行，更新器没有可靠手段还原它已经写入的文件，所以 Install 在执行之后失败时 Rollback 返回
// [ErrRollbackUnsupported]，由编排层如实报告“回滚失败、安装目录可能不一致”；安装包尚未启动就失败（暂存文件改名失败等）则无需回滚。
//
// 已知边界：不校验安装包自身的 Authenticode 签名，信任来自清单的 Ed25519 签名与 SHA-256；
// 版本号只证明 <InstalledExe> 是新版本，不证明安装目录里的其他文件都已就位。

const defaultInstallTimeout = 10 * time.Minute

// NSISInstaller 是 nsis 渠道的 [Installer]。
type NSISInstaller struct {
	// InstalledExe 是安装后用来校验版本号的可执行文件的绝对路径（通常就是当前正在运行的 duohelm.exe），必填。
	InstalledExe string
	// InstallDir 非空时作为 /D= 传给安装包；必须是绝对路径且不含引号与控制字符。
	InstallDir string
	Runner     Runner
	// InstallTimeout 是安装包执行的时限，0 表示 10 分钟（含用户在 UAC 提示上的响应时间）。
	InstallTimeout time.Duration
	// VersionTimeout 是安装后 --version 的时限，0 表示 30 秒。
	VersionTimeout time.Duration

	mu       sync.Mutex
	launched bool
}

// Channel 实现 [Installer]。
func (*NSISInstaller) Channel() string { return ChannelNSIS }

func (n *NSISInstaller) validate() error {
	if !filepath.IsAbs(n.InstalledExe) {
		return fmt.Errorf("%w: NSISInstaller.InstalledExe 必须是绝对路径", ErrInvalidUpdater)
	}
	if d := n.InstallDir; d != "" {
		if !filepath.IsAbs(d) || strings.ContainsAny(d, "\"") || stripControl(d) != d {
			return fmt.Errorf("%w: NSISInstaller.InstallDir 必须是不含引号与控制字符的绝对路径", ErrInvalidUpdater)
		}
	}
	return nil
}

// installerArgs 拼装静默安装参数：/S 在前，/D= 必须在最后。
func (n *NSISInstaller) installerArgs() []string {
	args := []string{"/S"}
	if n.InstallDir != "" {
		args = append(args, "/D="+n.InstallDir)
	}
	return args
}

// Install 实现 [Installer]。
func (n *NSISInstaller) Install(ctx context.Context, req InstallRequest) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.launched = false
	if err := n.validate(); err != nil {
		return err
	}
	if req.Artifact.Format != "exe" {
		return fmt.Errorf("%w: nsis 渠道只支持 exe 安装包，实际 %q", ErrBadPackage, req.Artifact.Format)
	}
	// 以 .exe 结尾的固定文件名：CreateProcess 对无扩展名的路径会追加 .exe，暂存文件的随机后缀会让它找错文件。
	setup := filepath.Join(req.StagingDir, "duohelm-update-setup.exe")
	if err := os.Rename(req.ArtifactPath, setup); err != nil {
		return fmt.Errorf("准备安装包: %w", err)
	}
	r := runnerOrDefault(n.Runner)
	n.launched = true
	timeout := n.InstallTimeout
	if timeout <= 0 {
		timeout = defaultInstallTimeout
	}
	if _, err := runCmd(ctx, r, timeout, Command{Path: setup, Args: n.installerArgs(), Verbatim: true}); err != nil {
		return fmt.Errorf("静默安装: %w", err)
	}
	vt := n.VersionTimeout
	if vt <= 0 {
		vt = defaultSmokeTimeout
	}
	out, err := runCmd(ctx, r, vt, Command{Path: n.InstalledExe, Args: []string{"--version"}})
	if err != nil {
		return fmt.Errorf("校验安装后版本: %w", err)
	}
	return checkVersionOutput(out, req.TargetVersion)
}

// Rollback 实现 [Installer]：安装包尚未启动时无事可做；已启动则无法回滚。
func (n *NSISInstaller) Rollback(context.Context, InstallRequest) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.launched {
		return errors.Join(ErrRollbackUnsupported, errors.New("请重新运行安装包或手动恢复"))
	}
	return nil
}
