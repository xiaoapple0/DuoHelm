package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// archive 渠道（Issue #87 P8.2b-2）：压缩包安装，安装目录用户可写。固定步骤：
//
//	解压更新包到暂存目录 → 找到新二进制（压缩包根或唯一的顶层目录里与旧二进制同名的普通文件）→ 复制为 <exe>.new（同目录、POSIX 0755）
//	→ 旧二进制重命名为 <exe>.bak → <exe>.new 重命名为 <exe> → 运行新二进制 --version，输出里必须有清单声明的版本
//	→ 通过才删除 .bak；任一步失败立即把 .bak 还原回原路径并报错。
//
// 新二进制先复制到同目录再重命名，而不是从暂存目录直接移动：暂存目录与安装目录不在同一分区时 rename 会失败（EXDEV），
// 而复制发生在动旧文件之前，失败时安装目录毫发无损。所有可能失败的准备工作都在重命名旧二进制之前完成，备份窗口里只剩两次 rename 与一次冒烟。
//
// Windows 语义：正在运行的 .exe 不能被删除或覆盖，但可以被重命名——更新器多半正是从被替换的 duohelm.exe 里运行的，
// 所以才用“先改名、再就位”而不是覆盖。同一原因，更新成功后旧二进制若仍在运行，删除 .bak 会失败：这不算更新失败，
// .bak 留在原地，下一次更新开头会清掉它；在 POSIX 上则立即删除。
//
// 回滚只还原“本安装器这一次 Install 自己改名出去的备份”（见 [archiveState]），不看磁盘上恰好有没有 .bak：
// 上一次遗留的 .bak 是陈旧版本，被还原回去会把一份好的安装覆盖掉。
//
// 已知边界：
//   - 只替换主二进制，不替换同一压缩包里的其他文件（插件、uv 等）；Windows 桌面绿色版因此不走替换，只提示手动升级（见 [ArchiveInstaller.Preflight]）；
//   - 上一次更新在“旧二进制已改名、新二进制未就位”之间被强杀会留下缺失的 <exe>，本包不负责自动恢复（此时 DetectChannel 也无法工作）；
//     之前遗留的 .bak 在下一次 Install 开头被视为过期直接清除；
//   - 冒烟只证明新二进制能启动并自报声明的版本，不证明它功能完好。

const defaultSmokeTimeout = 30 * time.Second

// ArchiveInstaller 是 archive 渠道的 [Installer]。
type ArchiveInstaller struct {
	// ExePath 是被替换的可执行文件的绝对路径，必须是普通文件（符号链接须先解析，见 [DetectChannel]）。
	ExePath string
	Runner  Runner
	// Limits 是解压限额，零值表示 [DefaultLimits]。
	Limits Limits
	// SmokeEnv 是冒烟运行时追加到最小环境之上的 KEY=VALUE。
	SmokeEnv []string
	// SmokeTimeout 是冒烟的时限，0 表示 30 秒。
	SmokeTimeout time.Duration

	// lstat 查询同目录的桌面外壳，nil 表示 os.Lstat（仅测试注入）。
	lstat func(string) (os.FileInfo, error)

	mu sync.Mutex
	st archiveState
}

// archiveState 记录本次 Install 已经改动了什么，Rollback 只撤销这些。
type archiveState struct {
	newCreated bool // <exe>.new 已创建且尚未就位
	backedUp   bool // 旧二进制已改名为 <exe>.bak
}

// Channel 实现 [Installer]。
func (*ArchiveInstaller) Channel() string { return ChannelArchive }

// desktopShellName 是 Windows 桌面外壳的文件名：它与 duohelm.exe 同目录就说明这是桌面绿色版（packaging 的 desktop:archive）。
// 其他平台的桌面外壳没有 .exe 后缀，所以不必判断操作系统，AppImage 落地目录等布局也不受影响。
const desktopShellName = "duohelm-desktop.exe"

// DesktopManualUpgradeError 是 Windows 桌面绿色版的手动升级提示，满足 errors.Is(err, [ErrManualUpgrade])。
// 它不带清单里的下载地址：更新按组件 duohelm 选制品，那是命令行版压缩包，不含桌面外壳。
type DesktopManualUpgradeError struct {
	CurrentVersion string
	TargetVersion  string
	// Dir 是程序所在目录。
	Dir string
}

func (e *DesktopManualUpgradeError) Error() string {
	return fmt.Sprintf("%v：有新版本 %s（当前 %s）。桌面绿色版不会自动替换自己；请从 DuoHelm 的发布页下载 duohelm-desktop-%s-windows-amd64.zip，"+
		"从托盘退出 DuoHelm 并运行 duohelm shutdown，把 %s 改名留作备份，再把解压出来的新文件夹改成原来的名字后启动（详见包内 README.txt）。设置与数据在用户数据目录里，不受影响",
		ErrManualUpgrade, stripControl(e.TargetVersion), e.CurrentVersion, stripControl(e.TargetVersion), e.Dir)
}

// Is 让 errors.Is(err, ErrManualUpgrade) 成立。
func (e *DesktopManualUpgradeError) Is(target error) bool { return target == ErrManualUpgrade }

// Preflight 实现 [Preflighter]：桌面绿色版返回 [DesktopManualUpgradeError]。本安装器只替换主二进制，而桌面外壳、插件与 wheels
// 必须与它同版本，只换一个会得到新旧混用的安装却报告成功。“不存在”以外的查询错误按未知处理，同样拒绝，不当成命令行版放行。
func (a *ArchiveInstaller) Preflight(_ context.Context, p Plan) error {
	lstat := a.lstat
	if lstat == nil {
		lstat = os.Lstat
	}
	dir := filepath.Dir(a.ExePath)
	_, err := lstat(filepath.Join(dir, desktopShellName))
	switch {
	case err == nil:
		return &DesktopManualUpgradeError{CurrentVersion: p.CurrentVersion, TargetVersion: p.TargetVersion, Dir: dir}
	case errors.Is(err, os.ErrNotExist):
		return nil
	}
	return fmt.Errorf("无法确认是否为桌面绿色版，拒绝更新: %w", err)
}

// Install 实现 [Installer]。
func (a *ArchiveInstaller) Install(ctx context.Context, req InstallRequest) (err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.st = archiveState{}
	if !filepath.IsAbs(a.ExePath) {
		return fmt.Errorf("%w: ArchiveInstaller.ExePath 必须是绝对路径", ErrInvalidUpdater)
	}
	st, err := os.Lstat(a.ExePath)
	if err != nil {
		return fmt.Errorf("读取待替换的可执行文件: %w", err)
	}
	if !st.Mode().IsRegular() {
		return fmt.Errorf("%w: %s 不是普通文件", ErrInvalidUpdater, a.ExePath)
	}
	// 防御：绕过 [Updater.Apply] 直接调用时同样拒绝桌面绿色版。
	if err := a.Preflight(ctx, req.Plan); err != nil {
		return err
	}
	if f := req.Artifact.Format; f != "tar.gz" && f != "zip" {
		return fmt.Errorf("%w: archive 渠道只支持 tar.gz 与 zip，实际 %q", ErrBadPackage, f)
	}
	lim := a.Limits
	if lim == (Limits{}) {
		lim = DefaultLimits()
	}
	extractDir := filepath.Join(req.StagingDir, "extract")
	if err := Extract(req.ArtifactPath, req.Artifact.Format, extractDir, lim); err != nil {
		return fmt.Errorf("解压更新包: %w", err)
	}
	src, err := findNewBinary(extractDir, filepath.Base(a.ExePath))
	if err != nil {
		return err
	}

	newPath, bak := a.ExePath+".new", a.ExePath+".bak"
	// 复制必须在动旧文件之前；之后任何失败都要先撤销已做的改动再返回。
	defer func() {
		if err != nil {
			if rbErr := a.rollbackLocked(); rbErr != nil {
				err = errors.Join(err, fmt.Errorf("%w: %w", ErrRollbackFailed, rbErr))
			}
		}
	}()
	if err := removeIfExists(newPath); err != nil {
		return fmt.Errorf("清除上一次遗留的 %s: %w", newPath, err)
	}
	a.st.newCreated = true
	if err := copyExecutable(src, newPath); err != nil {
		return fmt.Errorf("准备新二进制: %w", err)
	}
	// 过期备份：上一次成功更新后无法删除的 .bak，或被打断的更新遗留物。清不掉就不开始，宁可不更新也不覆盖它。
	if err := removeIfExists(bak); err != nil {
		return fmt.Errorf("清除上一次遗留的备份 %s（旧版本可能仍在运行）: %w", bak, err)
	}
	if err := os.Rename(a.ExePath, bak); err != nil {
		return fmt.Errorf("备份旧二进制: %w", err)
	}
	a.st.backedUp = true
	if err := os.Rename(newPath, a.ExePath); err != nil {
		return fmt.Errorf("放置新二进制: %w", err)
	}
	a.st.newCreated = false

	timeout := a.SmokeTimeout
	if timeout <= 0 {
		timeout = defaultSmokeTimeout
	}
	out, err := runCmd(ctx, runnerOrDefault(a.Runner), timeout, Command{Path: a.ExePath, Args: []string{"--version"}, Env: a.SmokeEnv})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSmokeFailed, err)
	}
	if err := checkVersionOutput(out, req.TargetVersion); err != nil {
		return fmt.Errorf("%w: %w", ErrSmokeFailed, err)
	}

	// 冒烟通过，更新已经成功。清理失败（Windows 上旧二进制仍在运行）不是更新失败。
	a.st = archiveState{}
	_ = os.Remove(bak)
	return nil
}

// ErrSmokeFailed 表示新二进制的 --version 冒烟没有通过；此时 Install 已经把旧二进制还原。
var ErrSmokeFailed = errors.New("新二进制冒烟自检失败")

// Rollback 实现 [Installer]：撤销本次 Install 已做的改动；什么也没改过时是空操作，可重复调用。
func (a *ArchiveInstaller) Rollback(context.Context, InstallRequest) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rollbackLocked()
}

func (a *ArchiveInstaller) rollbackLocked() error {
	if a.st.backedUp {
		// rename 在目标已存在时原子替换（POSIX rename、Windows MoveFileEx REPLACE_EXISTING），所以新二进制就位与否都能还原。
		if err := os.Rename(a.ExePath+".bak", a.ExePath); err != nil {
			return fmt.Errorf("还原旧二进制: %w", err)
		}
		a.st.backedUp = false
	}
	if a.st.newCreated {
		if err := removeIfExists(a.ExePath + ".new"); err != nil {
			return fmt.Errorf("清除 %s.new: %w", a.ExePath, err)
		}
		a.st.newCreated = false
	}
	return nil
}

// findNewBinary 在解压目录里找名为 name 的普通文件：先看根目录，再看唯一的顶层目录。其他布局一律拒绝，不做递归搜索。
func findNewBinary(dir, name string) (string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", fmt.Errorf("读取解压目录: %w", err)
	}
	candidates := []string{filepath.Join(dir, name)}
	if len(entries) == 1 && entries[0].IsDir() {
		candidates = append(candidates, filepath.Join(dir, entries[0].Name(), name))
	}
	var found string
	for _, c := range candidates {
		st, err := os.Lstat(c)
		if err != nil {
			continue
		}
		if !st.Mode().IsRegular() || st.Size() == 0 {
			return "", fmt.Errorf("%w: %s 不是非空的普通文件", ErrBadPackage, name)
		}
		if found != "" {
			return "", fmt.Errorf("%w: %s 出现在多个位置", ErrBadPackage, name)
		}
		found = c
	}
	if found == "" {
		return "", fmt.Errorf("%w: 更新包的根目录或唯一顶层目录里没有 %s", ErrBadPackage, name)
	}
	return found, nil
}

// copyExecutable 把 src 复制为全新的 dst（不覆盖已存在的文件），POSIX 上权限恰为 0755，写完 fsync。失败时删除 dst。
func copyExecutable(src, dst string) (err error) {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = out.Close()
			_ = os.Remove(dst)
		}
	}()
	if _, err = io.Copy(out, in); err != nil {
		return err
	}
	// 创建时的权限受 umask 影响，显式设置才能保证 0755。
	if runtime.GOOS != "windows" {
		if err = out.Chmod(0o755); err != nil {
			return err
		}
	}
	if err = out.Sync(); err != nil {
		return err
	}
	return out.Close()
}
