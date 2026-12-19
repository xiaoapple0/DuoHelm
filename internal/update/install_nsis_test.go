package update

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// nsisEnv 是一次 NSIS 安装的现场：假安装包是暂存目录里的一个文件，假 Runner 记录命令。
type nsisEnv struct {
	installedExe string
	inst         *NSISInstaller
	req          InstallRequest
	r            *fakeRunner
}

func newNSISEnv(t *testing.T, installDir string) *nsisEnv {
	t.Helper()
	r := &fakeRunner{}
	exe := filepath.Join(t.TempDir(), "duohelm.exe")
	e := &nsisEnv{installedExe: exe, r: r, req: installReq(t, "exe", []byte("FAKE-NSIS-SETUP"), "1.2.0")}
	e.inst = &NSISInstaller{InstalledExe: exe, InstallDir: installDir, Runner: r}
	return e
}

func TestNSISSilentInstallArgsAndPostInstallVersionCheck(t *testing.T) {
	// 含空格的绝对路径要在三个平台上都满足 filepath.IsAbs，所以以 t.TempDir() 为前缀，不硬编码盘符。
	dir := filepath.Join(t.TempDir(), "Program Files", "DuoHelm")
	e := newNSISEnv(t, dir)
	var setupAtRun string
	e.r.fn = func(_ context.Context, c Command) ([]byte, error) {
		if strings.HasSuffix(c.Path, "duohelm-update-setup.exe") {
			setupAtRun = readFile(t, c.Path) // 安装包此时必须已在暂存目录里并保持原内容
			return nil, nil
		}
		return []byte("duohelm 1.2.0\n"), nil
	}
	if err := e.inst.Install(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	if len(e.r.calls) != 2 {
		t.Fatalf("应先执行安装包再校验版本：%v", e.r.names())
	}
	setup, ver := e.r.calls[0], e.r.calls[1]
	if setup.Path != filepath.Join(e.req.StagingDir, "duohelm-update-setup.exe") || setupAtRun != "FAKE-NSIS-SETUP" {
		t.Fatalf("安装包路径或内容不符：%q %q", setup.Path, setupAtRun)
	}
	// NSIS 约定：/S 静默，/D= 必须最后且不加引号（路径含空格也一样），所以必须是 Verbatim。
	if got := strings.Join(setup.Args, "\x00"); got != "/S\x00/D="+dir || !setup.Verbatim {
		t.Fatalf("安装包参数应为 [/S /D=%s] 且 Verbatim，实际 %q verbatim=%v", dir, setup.Args, setup.Verbatim)
	}
	if ver.Path != e.installedExe || strings.Join(ver.Args, " ") != "--version" || ver.Verbatim {
		t.Fatalf("安装后应对 InstalledExe 运行 --version：%+v", ver)
	}
	if err := e.inst.Rollback(context.Background(), e.req); err == nil || !errors.Is(err, ErrRollbackUnsupported) {
		t.Fatalf("安装包执行过之后无法回滚，Rollback 应如实报告：%v", err)
	}
}

func TestNSISWithoutInstallDirOmitsD(t *testing.T) {
	e := newNSISEnv(t, "")
	e.r.fn = func(context.Context, Command) ([]byte, error) { return []byte("duohelm 1.2.0"), nil }
	if err := e.inst.Install(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(e.r.calls[0].Args, " "); got != "/S" {
		t.Fatalf("没有 InstallDir 时只传 /S，实际 %q", got)
	}
}

// 安装目录不合规时在启动安装包之前就拒绝：引号会破坏 /D= 的解析，控制字符可能注入额外参数。
func TestNSISRejectsUnsafeInstallDirBeforeRunning(t *testing.T) {
	// 除“相对路径”外，其余用例都以 t.TempDir() 为前缀：保证在所有平台上先通过绝对路径检查，真正命中引号与控制字符守卫。
	abs := filepath.Join(t.TempDir(), "Program Files")
	for name, dir := range map[string]string{
		"相对路径":  filepath.Join("Program Files", "DuoHelm"),
		"含引号":   abs + string(filepath.Separator) + `"x`,
		"含换行":   abs + "\n/S",
		"含 NUL": abs + "\x00",
	} {
		e := newNSISEnv(t, dir)
		if err := e.inst.Install(context.Background(), e.req); !errors.Is(err, ErrInvalidUpdater) {
			t.Errorf("%s：应拒绝，实际 %v", name, err)
		}
		if len(e.r.calls) != 0 {
			t.Errorf("%s：不得启动任何命令", name)
		}
		if err := e.inst.Rollback(context.Background(), e.req); err != nil {
			t.Errorf("%s：尚未启动安装包，Rollback 是空操作：%v", name, err)
		}
	}
	e := newNSISEnv(t, "")
	e.inst.InstalledExe = "duohelm.exe"
	if err := e.inst.Install(context.Background(), e.req); !errors.Is(err, ErrInvalidUpdater) {
		t.Errorf("InstalledExe 必须是绝对路径，实际 %v", err)
	}
}

func TestNSISInstallFailureAndVersionMismatch(t *testing.T) {
	// 安装包以非零状态退出：不再校验版本。
	e := newNSISEnv(t, "")
	e.r.fn = func(context.Context, Command) ([]byte, error) { return []byte("aborted"), errors.New("exit status 2") }
	err := e.inst.Install(context.Background(), e.req)
	if err == nil || !strings.Contains(err.Error(), "aborted") {
		t.Fatalf("应带上安装包输出：%v", err)
	}
	if len(e.r.calls) != 1 {
		t.Fatalf("安装包失败后不得再校验版本：%v", e.r.names())
	}
	if err := e.inst.Rollback(context.Background(), e.req); !errors.Is(err, ErrRollbackUnsupported) {
		t.Fatalf("实际 %v", err)
	}

	// 安装包成功但装出来的不是目标版本：失败，且同样无法回滚。
	for name, out := range map[string]string{"旧版本": "duohelm 1.1.0\n", "无输出": "", "子串": "duohelm 1.2.0-rc.1\n"} {
		e := newNSISEnv(t, "")
		e.r.fn = func(_ context.Context, c Command) ([]byte, error) {
			if c.Path == e.installedExe {
				return []byte(out), nil
			}
			return nil, nil
		}
		if err := e.inst.Install(context.Background(), e.req); !errors.Is(err, ErrVersionMismatch) {
			t.Errorf("%s：应是 ErrVersionMismatch，实际 %v", name, err)
		}
		if err := e.inst.Rollback(context.Background(), e.req); !errors.Is(err, ErrRollbackUnsupported) {
			t.Errorf("%s：实际 %v", name, err)
		}
	}
}

func TestNSISRejectsWrongFormatWithoutRunning(t *testing.T) {
	e := newNSISEnv(t, "")
	for _, f := range []string{"tar.gz", "zip", "dmg", "deb", ""} {
		e.req.Artifact.Format = f
		if err := e.inst.Install(context.Background(), e.req); !errors.Is(err, ErrBadPackage) {
			t.Errorf("格式 %q 应被拒绝，实际 %v", f, err)
		}
	}
	if len(e.r.calls) != 0 {
		t.Fatal("不得启动任何命令")
	}
	if err := e.inst.Rollback(context.Background(), e.req); err != nil {
		t.Fatalf("尚未启动安装包，Rollback 应为空操作：%v", err)
	}
}

// 再次 Install 会重置“已启动”状态：上一次失败不会让这一次（在启动之前就失败）的 Rollback 误报。
func TestNSISRollbackStateIsPerInstall(t *testing.T) {
	e := newNSISEnv(t, "")
	e.r.fn = func(context.Context, Command) ([]byte, error) { return nil, errors.New("exit status 1") }
	_ = e.inst.Install(context.Background(), e.req)
	e.req.Artifact.Format = "zip"
	_ = e.inst.Install(context.Background(), e.req)
	if err := e.inst.Rollback(context.Background(), e.req); err != nil {
		t.Fatalf("第二次 Install 在启动前就被拒绝，Rollback 应为空操作：%v", err)
	}
}

// 端到端：NSIS 安装失败后，编排层报告“安装失败”与“回滚失败”两个哨兵，而不是假装回滚成功。
func TestApplyNSISInstallFailureReportsRollbackFailure(t *testing.T) {
	h := newHarness(t)
	r := &fakeRunner{fn: func(context.Context, Command) ([]byte, error) { return nil, errors.New("exit status 1") }}
	h.u.Installer = &NSISInstaller{InstalledExe: filepath.Join(t.TempDir(), "duohelm.exe"), Runner: r}
	a := h.mirror.artifact(h.body, "/setup.exe")
	a.OS, a.Channel, a.Format = "windows", ChannelNSIS, "exe"
	h.setManifest(a)
	h.req.OS = "windows"
	res, err := h.apply()
	if !errors.Is(err, ErrInstallFailed) || !errors.Is(err, ErrRollbackFailed) || !errors.Is(err, ErrRollbackUnsupported) {
		t.Fatalf("应同时报告安装失败与回滚失败，实际 %v", err)
	}
	if !res.DaemonStopped || res.RolledBack {
		t.Fatalf("结果不符 %+v", res)
	}
	h.wantEvents("guard", "stop")
	h.wantNoLeftovers()
}
