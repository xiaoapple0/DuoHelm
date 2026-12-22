package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Windows 桌面绿色版（Issue #160）：archive 渠道且同目录有桌面外壳时只提示手动升级。

func desktopPlan() Plan {
	return Plan{
		CurrentVersion: "1.1.0", TargetVersion: "1.2.0", Channel: ChannelArchive,
		// 选制品固定按组件 duohelm，这里是命令行版压缩包：提示里绝不能把它当作桌面版的下载地址。
		Artifact: Artifact{Component: "duohelm", Channel: ChannelArchive, Format: "zip", URL: "https://mirror.invalid/duohelm-1.2.0-windows-amd64.zip"},
	}
}

func TestArchivePreflightRefusesDesktopInstall(t *testing.T) {
	for name, mk := range map[string]func(string) error{
		"普通文件": func(p string) error { return os.WriteFile(p, []byte("shell"), 0o755) },
		// 名字被别的东西占着也说明这不是一份普通的命令行版，不放行。
		"目录": func(p string) error { return os.Mkdir(p, 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			exe := mkExe(t, dir)
			if err := mk(filepath.Join(dir, "duohelm-desktop.exe")); err != nil {
				t.Fatal(err)
			}
			err := (&ArchiveInstaller{ExePath: exe}).Preflight(context.Background(), desktopPlan())
			if !errors.Is(err, ErrManualUpgrade) {
				t.Fatalf("应返回 ErrManualUpgrade，实际 %v", err)
			}
			msg := err.Error()
			for _, want := range []string{"1.1.0", "1.2.0", "duohelm-desktop-1.2.0-windows-amd64.zip", "duohelm shutdown", dir} {
				if !strings.Contains(msg, want) {
					t.Errorf("提示缺少 %q：%s", want, msg)
				}
			}
			// 插件环境会随程序目录自动重建（Issue #167），不再要求把新文件夹改成原来的名字。
			for _, bad := range []string{"mirror.invalid", "apt", "dpkg", "原来的名字"} {
				if strings.Contains(msg, bad) {
					t.Errorf("提示不应含 %q：%s", bad, msg)
				}
			}
		})
	}
}

func TestArchivePreflightAllowsCLIInstall(t *testing.T) {
	dir := t.TempDir()
	exe := mkExe(t, dir)
	// 只认 Windows 桌面外壳的文件名：AppImage 落地目录等 POSIX 布局里没有 .exe 后缀，行为不变。
	writeFile(t, filepath.Join(dir, "duohelm-desktop"), []byte("x"), 0o755)
	if err := (&ArchiveInstaller{ExePath: exe}).Preflight(context.Background(), desktopPlan()); err != nil {
		t.Fatalf("命令行版应放行，实际 %v", err)
	}
}

// 判断不了是不是桌面版（“不存在”以外的错误）按未知处理：拒绝，且不能冒充成“请手动升级”。
func TestArchivePreflightUnknownIsRefused(t *testing.T) {
	denied := &os.PathError{Op: "lstat", Path: "duohelm-desktop.exe", Err: os.ErrPermission}
	inst := &ArchiveInstaller{ExePath: mkExe(t, t.TempDir()), lstat: func(string) (os.FileInfo, error) { return nil, denied }}
	err := inst.Preflight(context.Background(), desktopPlan())
	if !errors.Is(err, os.ErrPermission) || errors.Is(err, ErrManualUpgrade) {
		t.Fatalf("应原样报告无法确认的原因，实际 %v", err)
	}
	req := installReq(t, "zip", []byte("zip"), "1.2.0")
	if err := inst.Install(context.Background(), req); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Install 也应拒绝，实际 %v", err)
	}
}

// 绕过 Apply 直接调用 Install 同样拒绝，安装目录不变。
func TestArchiveInstallRefusesDesktopInstall(t *testing.T) {
	e := newArchiveEnv(t, newBin, versionRunner("1.2.0"))
	writeFile(t, filepath.Join(e.dir, "duohelm-desktop.exe"), []byte("OLD-SHELL"), 0o755)
	before := dirSnapshot(t, e.dir)
	if err := e.inst.Install(context.Background(), e.req); !errors.Is(err, ErrManualUpgrade) {
		t.Fatalf("Install 应拒绝，实际 %v", err)
	}
	if !sameSnapshot(before, dirSnapshot(t, e.dir)) {
		t.Fatal("安装目录不得改动")
	}
}

// 端到端：拒绝发生在下载、门禁与停 daemon 之前。
func TestApplyDesktopArchiveRefusesBeforeAnySideEffect(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()
	exe := mkExe(t, dir)
	writeFile(t, filepath.Join(dir, "duohelm-desktop.exe"), []byte("OLD-SHELL"), 0o755)
	before := dirSnapshot(t, dir)
	h.u.Installer = &ArchiveInstaller{ExePath: exe}
	res, err := h.apply()
	if !errors.Is(err, ErrManualUpgrade) {
		t.Fatalf("应返回 ErrManualUpgrade，实际 %v", err)
	}
	h.wantEvents()
	if h.mirror.hits.Load() != 0 {
		t.Fatal("不得下载")
	}
	if res.DaemonStopped || res.RolledBack {
		t.Fatalf("结果不符 %+v", res)
	}
	if !sameSnapshot(before, dirSnapshot(t, dir)) {
		t.Fatal("安装目录不得改动")
	}
	h.wantNoLeftovers()
}
