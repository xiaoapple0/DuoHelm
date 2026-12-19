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

// macos-app 渠道（Issue #87 P8.2b-2）：**整体替换 .app 包**。替换包内单个文件会破坏代码签名的封印与公证票据，
// 所以更新包必须是一个完整的 .app，固定步骤：
//
//	取出新 .app 到暂存目录（zip / tar.gz 经 [Extract]；dmg 经 hdiutil attach → ditto → hdiutil detach）
//	→ codesign --verify 新包（替换前）→ 移到 <包>.new（同目录，与安装位置同分区）
//	→ 旧包改名 <包>.bak → <包>.new 改名为 <包> → codesign --verify 安装结果（替换后）→ 通过才删除 .bak。
//
// 任一步失败：删除已就位的新包、把 .bak 改名还原；回滚只撤销本安装器这一次 Install 自己做的改动（见 [macState]）。
// 两次验签用 `codesign --verify --deep --strict`：缺少 codesign（非 macOS 或未装命令行工具）、包未签名或封印被破坏都是失败，
// 没有“跳过验签”的开关——无签名环境下的开发构建本来就不会走自动更新（dev 版本被拒绝）。
//
// 已知边界：
//   - 验签只证明包内容与签名一致，不做 Gatekeeper 的公证评估（spctl），也不核对包内 Info.plist 的版本号；
//     “是不是清单声明的那个版本”由清单 SHA-256 保证；
//   - 暂存目录必须与安装位置在同一分区（见 [Updater.StagingParent]），否则 rename 失败并给出明确错误，不退化为逐文件复制；
//   - 正在运行的旧 .app 被改名后进程仍然存活，直到用户退出；更新器不负责重启它。

// MacOSAppInstaller 是 macos-app 渠道的 [Installer]。
type MacOSAppInstaller struct {
	// BundlePath 是被替换的 .app 目录的绝对路径，必须是名字以 .app 结尾的真实目录（不是符号链接）。
	BundlePath string
	Runner     Runner
	// Limits 是 zip / tar.gz 的解压限额，零值表示 [DefaultLimits]。
	Limits Limits
	// CommandTimeout 是每条 codesign / hdiutil / ditto 命令的时限，0 表示 2 分钟。
	CommandTimeout time.Duration

	mu sync.Mutex
	st macState
}

// macState 记录本次 Install 已经改动了什么，Rollback 只撤销这些。
type macState struct {
	newStaged bool // <包>.new 已存在且尚未就位
	oldMoved  bool // 旧包已改名为 <包>.bak
	newPlaced bool // 新包已改名到 <包> 的位置
}

// Channel 实现 [Installer]。
func (*MacOSAppInstaller) Channel() string { return ChannelMacOSApp }

func (m *MacOSAppInstaller) timeout() time.Duration {
	if m.CommandTimeout > 0 {
		return m.CommandTimeout
	}
	return 2 * time.Minute
}

func (m *MacOSAppInstaller) verify(ctx context.Context, r Runner, app string) error {
	if _, err := runCmd(ctx, r, m.timeout(), Command{Path: "codesign", Args: []string{"--verify", "--deep", "--strict", app}}); err != nil {
		return fmt.Errorf("%w: %w", ErrSignatureInvalid, err)
	}
	return nil
}

// Install 实现 [Installer]。
func (m *MacOSAppInstaller) Install(ctx context.Context, req InstallRequest) (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.st = macState{}
	bundle := m.BundlePath
	if !filepath.IsAbs(bundle) || !strings.HasSuffix(bundle, ".app") || len(filepath.Base(bundle)) <= len(".app") {
		return fmt.Errorf("%w: MacOSAppInstaller.BundlePath 必须是绝对的 .app 目录路径", ErrInvalidUpdater)
	}
	if st, err := os.Lstat(bundle); err != nil || !st.IsDir() {
		return fmt.Errorf("%w: %s 不是目录（或是符号链接）", ErrInvalidUpdater, bundle)
	}
	r := runnerOrDefault(m.Runner)

	staged, err := m.stageNewApp(ctx, r, req)
	if err != nil {
		return err
	}
	// 替换前验签：签名不对的包不会碰安装目录。
	if err := m.verify(ctx, r, staged); err != nil {
		return err
	}

	defer func() {
		if err != nil {
			if rbErr := m.rollbackLocked(); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", ErrRollbackFailed, rbErr))
			}
		}
	}()
	newPath, bak := bundle+".new", bundle+".bak"
	if err := removeIfExists(newPath); err != nil {
		return fmt.Errorf("清除上一次遗留的 %s: %w", newPath, err)
	}
	if err := os.Rename(staged, newPath); err != nil {
		return fmt.Errorf("把新 .app 移到安装目录旁（暂存目录必须与安装位置在同一分区）: %w", err)
	}
	m.st.newStaged = true
	if err := removeIfExists(bak); err != nil {
		return fmt.Errorf("清除上一次遗留的备份 %s: %w", bak, err)
	}
	if err := os.Rename(bundle, bak); err != nil {
		return fmt.Errorf("备份旧 .app: %w", err)
	}
	m.st.oldMoved = true
	if err := os.Rename(newPath, bundle); err != nil {
		return fmt.Errorf("放置新 .app: %w", err)
	}
	m.st.newStaged, m.st.newPlaced = false, true
	// 替换后验签：验的是最终路径上的实际结果。
	if err := m.verify(ctx, r, bundle); err != nil {
		return err
	}

	m.st = macState{}
	_ = os.RemoveAll(bak)
	return nil
}

// stageNewApp 把更新包里的 .app 取到 req.StagingDir 下，返回它的路径。
func (m *MacOSAppInstaller) stageNewApp(ctx context.Context, r Runner, req InstallRequest) (string, error) {
	switch f := req.Artifact.Format; f {
	case "tar.gz", "zip":
		lim := m.Limits
		if lim == (Limits{}) {
			lim = DefaultLimits()
		}
		dir := filepath.Join(req.StagingDir, "extract")
		if err := Extract(req.ArtifactPath, f, dir, lim); err != nil {
			return "", fmt.Errorf("解压更新包: %w", err)
		}
		return findSingleApp(dir)
	case "dmg":
		return m.stageFromDMG(ctx, r, req)
	default:
		return "", fmt.Errorf("%w: macos-app 渠道只支持 dmg、zip 与 tar.gz，实际 %q", ErrBadPackage, f)
	}
}

// stageFromDMG 挂载 dmg（只读、不进访达、不自动打开），用 ditto 把唯一的 .app 复制出来（保留符号链接、权限与扩展属性），然后卸载。
func (m *MacOSAppInstaller) stageFromDMG(ctx context.Context, r Runner, req InstallRequest) (staged string, err error) {
	mnt := filepath.Join(req.StagingDir, "mnt")
	if err := os.Mkdir(mnt, 0o700); err != nil {
		return "", fmt.Errorf("创建挂载点: %w", err)
	}
	attach := Command{Path: "hdiutil", Args: []string{"attach", "-nobrowse", "-readonly", "-noautoopen", "-mountpoint", mnt, req.ArtifactPath}}
	if _, err := runCmd(ctx, r, m.timeout(), attach); err != nil {
		return "", fmt.Errorf("挂载 dmg: %w", err)
	}
	defer func() {
		// 卸载不受 ctx 取消影响：取消正是挂载没卸掉的常见原因。先正常卸载，失败再强制。
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), m.timeout())
		defer cancel()
		if _, derr := runCmd(dctx, r, 0, Command{Path: "hdiutil", Args: []string{"detach", mnt}}); derr != nil {
			if _, ferr := runCmd(dctx, r, 0, Command{Path: "hdiutil", Args: []string{"detach", "-force", mnt}}); ferr != nil {
				err = errors.Join(err, fmt.Errorf("卸载 dmg 失败: %w", ferr))
			}
		}
	}()
	src, err := findSingleApp(mnt)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(req.StagingDir, "new", filepath.Base(src))
	if err := os.Mkdir(filepath.Dir(dst), 0o700); err != nil {
		return "", fmt.Errorf("创建暂存目录: %w", err)
	}
	if _, err := runCmd(ctx, r, m.timeout(), Command{Path: "ditto", Args: []string{src, dst}}); err != nil {
		return "", fmt.Errorf("复制 .app: %w", err)
	}
	return dst, nil
}

// findSingleApp 要求 dir 的顶层恰有一个名字以 .app 结尾的真实目录（其他条目如 /Applications 链接、背景图被忽略）。
func findSingleApp(dir string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("读取 %s: %w", dir, err)
	}
	var apps []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".app") && len(e.Name()) > len(".app") && e.Type().IsDir() {
			apps = append(apps, filepath.Join(dir, e.Name()))
		}
	}
	if len(apps) != 1 {
		return "", fmt.Errorf("%w: 顶层应恰有 1 个 .app，实际 %d 个", ErrBadPackage, len(apps))
	}
	return apps[0], nil
}

// Rollback 实现 [Installer]：撤销本次 Install 已做的改动；什么也没改过时是空操作，可重复调用。
func (m *MacOSAppInstaller) Rollback(context.Context, InstallRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rollbackLocked()
}

func (m *MacOSAppInstaller) rollbackLocked() error {
	bundle := m.BundlePath
	if m.st.newPlaced {
		// 最终路径上现在是不合格的新包，先删掉才能把旧包放回去。
		if err := os.RemoveAll(bundle); err != nil {
			return fmt.Errorf("删除未通过校验的新 .app: %w", err)
		}
		m.st.newPlaced = false
	}
	if m.st.oldMoved {
		if err := os.Rename(bundle+".bak", bundle); err != nil {
			return fmt.Errorf("还原旧 .app: %w", err)
		}
		m.st.oldMoved = false
	}
	if m.st.newStaged {
		if err := removeIfExists(bundle + ".new"); err != nil {
			return fmt.Errorf("清除 %s.new: %w", bundle, err)
		}
		m.st.newStaged = false
	}
	return nil
}
