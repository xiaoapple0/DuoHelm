package update

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// macOS 渠道的测试在任何平台上用假 Runner 驱动：codesign / hdiutil / ditto 的调用顺序、参数与失败回滚都在这里核对。
// 真实 codesign 只存在于 macOS，见 TestMacOSRealCodesignRejectsUnsignedApp（其他平台 Skip，如实标注 Not run）。

const (
	oldApp = "OLD-APP-EXECUTABLE"
	newApp = "NEW-APP-EXECUTABLE"
)

type macEnv struct {
	root, bundle string
	inst         *MacOSAppInstaller
	r            *fakeRunner
	req          InstallRequest
}

func appZip(t testing.TB, appName, body string) []byte {
	return buildZip(t, []zipEnt{
		{name: appName + "/Contents/Info.plist", body: "<plist/>"},
		{name: appName + "/Contents/MacOS/duohelm-desktop", body: body, mode: 0o755},
		{name: appName + "/Contents/Resources/icon.icns", body: "icon"},
	})
}

// newMacEnv 构造安装现场：/Applications 的替身 root 下有旧 DuoHelm.app（含一个只存在于旧包的文件），更新包是 zip 格式的新 .app。
func newMacEnv(t *testing.T, fn func(ctx context.Context, c Command) ([]byte, error)) *macEnv {
	t.Helper()
	root := t.TempDir()
	bundle := filepath.Join(root, "DuoHelm.app")
	writeFile(t, filepath.Join(bundle, "Contents", "MacOS", "duohelm-desktop"), []byte(oldApp), 0o755)
	writeFile(t, filepath.Join(bundle, "Contents", "Resources", "only-in-old.txt"), []byte("old"), 0o644)
	r := &fakeRunner{fn: fn}
	e := &macEnv{root: root, bundle: bundle, r: r, inst: &MacOSAppInstaller{BundlePath: bundle, Runner: r}}
	e.req = installReq(t, "zip", appZip(t, "DuoHelm.app", newApp), "1.2.0")
	// 暂存目录必须与安装位置在同一分区：把它放进 root 里。
	stage, err := os.MkdirTemp(root, ".duohelm-update-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(e.req.ArtifactPath, filepath.Join(stage, "artifact")); err != nil {
		t.Fatal(err)
	}
	e.req.StagingDir, e.req.ArtifactPath = stage, filepath.Join(stage, "artifact")
	return e
}

func (e *macEnv) exe() string { return filepath.Join(e.bundle, "Contents", "MacOS", "duohelm-desktop") }

func (e *macEnv) wantOldIntact(t *testing.T) {
	t.Helper()
	if got := readFile(t, e.exe()); got != oldApp {
		t.Fatalf("旧 .app 应完整保留，实际 %q", got)
	}
	if readFile(t, filepath.Join(e.bundle, "Contents", "Resources", "only-in-old.txt")) != "old" {
		t.Fatal("旧 .app 的其他文件也应完整保留")
	}
	for _, leftover := range []string{e.bundle + ".bak", e.bundle + ".new"} {
		if exists(leftover) {
			t.Fatalf("不应残留 %s", leftover)
		}
	}
	if names := entries(t, e.root); len(names) != 2 { // DuoHelm.app 与暂存目录
		t.Fatalf("安装目录旁不应有其他残留：%v", names)
	}
}

func TestMacOSReplacesWholeBundleVerifyingBeforeAndAfter(t *testing.T) {
	var e *macEnv
	var states []string
	e = newMacEnv(t, func(_ context.Context, c Command) ([]byte, error) {
		states = append(states, strings.Join(c.Args, " ")+" | bundle="+readFile(t, e.exe())+" bak="+map[bool]string{true: "yes", false: "no"}[exists(e.bundle+".bak")])
		return nil, nil
	})
	if err := e.inst.Install(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	if len(e.r.calls) != 2 || e.r.calls[0].Path != "codesign" || e.r.calls[1].Path != "codesign" {
		t.Fatalf("应恰好两次 codesign：%v", e.r.names())
	}
	before, after := e.r.calls[0], e.r.calls[1]
	wantFlags := "--verify --deep --strict"
	if strings.Join(before.Args[:3], " ") != wantFlags || strings.Join(after.Args[:3], " ") != wantFlags {
		t.Fatalf("codesign 参数应为 %s：%v / %v", wantFlags, before.Args, after.Args)
	}
	// 替换前验的是暂存目录里的新包，替换后验的是最终路径。
	if !strings.HasPrefix(before.Args[3], e.req.StagingDir) || !strings.HasSuffix(before.Args[3], "DuoHelm.app") {
		t.Fatalf("替换前应验暂存目录里的新 .app：%v", before.Args)
	}
	if after.Args[3] != e.bundle {
		t.Fatalf("替换后应验最终路径 %s：%v", e.bundle, after.Args)
	}
	if !strings.HasSuffix(states[0], "bundle="+oldApp+" bak=no") || !strings.HasSuffix(states[1], "bundle="+newApp+" bak=yes") {
		t.Fatalf("替换前旧包原位、替换后新包就位且 .bak 保存旧包（成功前不得清理）：%v", states)
	}
	if got := readFile(t, e.exe()); got != newApp {
		t.Fatalf("实际 %q", got)
	}
	if exists(filepath.Join(e.bundle, "Contents", "Resources", "only-in-old.txt")) {
		t.Fatal("必须整体替换：旧包里独有的文件不得留在新包里（否则就是逐文件覆盖）")
	}
	if exists(e.bundle+".bak") || exists(e.bundle+".new") {
		t.Fatal("成功后应清理 .bak 与 .new")
	}
	if err := e.inst.Rollback(context.Background(), e.req); err != nil || readFile(t, e.exe()) != newApp {
		t.Fatalf("成功之后的 Rollback 必须是空操作：%v", err)
	}
}

// 替换前验签失败：安装目录一个字节都不动。
func TestMacOSPreVerifyFailureLeavesInstallUntouched(t *testing.T) {
	e := newMacEnv(t, func(context.Context, Command) ([]byte, error) {
		return []byte("a sealed resource is missing"), errors.New("exit status 1")
	})
	err := e.inst.Install(context.Background(), e.req)
	if !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("实际 %v", err)
	}
	if len(e.r.calls) != 1 {
		t.Fatalf("替换前验签失败后不得继续：%v", e.r.names())
	}
	e.wantOldIntact(t)
	if err := e.inst.Rollback(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	e.wantOldIntact(t)
}

// 替换后验签失败：删掉新包、把旧 .app 整体还原。
func TestMacOSPostVerifyFailureRestoresOldBundle(t *testing.T) {
	n := 0
	e := newMacEnv(t, func(context.Context, Command) ([]byte, error) {
		n++
		if n == 2 {
			return []byte("invalid signature"), errors.New("exit status 1")
		}
		return nil, nil
	})
	err := e.inst.Install(context.Background(), e.req)
	if !errors.Is(err, ErrSignatureInvalid) || errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("应是签名失败且回滚成功：%v", err)
	}
	e.wantOldIntact(t)
	if err := e.inst.Rollback(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	e.wantOldIntact(t)
}

func TestMacOSRejectsBadPackagesBeforeTouchingInstall(t *testing.T) {
	for name, tc := range map[string]struct {
		pkg    []byte
		format string
	}{
		"没有 .app":     {buildZip(t, []zipEnt{{name: "README", body: "x"}}), "zip"},
		"两个 .app":     {buildZip(t, []zipEnt{{name: "A.app/Contents/x", body: "x"}, {name: "B.app/Contents/x", body: "x"}}), "zip"},
		".app 是个文件":   {buildZip(t, []zipEnt{{name: "A.app", body: "x"}}), "zip"},
		"格式 exe":      {appZip(t, "DuoHelm.app", newApp), "exe"},
		"格式 deb":      {appZip(t, "DuoHelm.app", newApp), "deb"},
		"tar.gz 路径穿越": {buildTarGz(t, []tarEnt{{name: "../DuoHelm.app/Contents/x", body: "x"}}), "tar.gz"},
	} {
		e := newMacEnv(t, nil)
		req := installReq(t, tc.format, tc.pkg, "1.2.0")
		req.StagingDir = e.req.StagingDir
		if err := os.Rename(req.ArtifactPath, filepath.Join(req.StagingDir, "artifact")); err != nil {
			t.Fatal(err)
		}
		req.ArtifactPath = filepath.Join(req.StagingDir, "artifact")
		if err := e.inst.Install(context.Background(), req); err == nil {
			t.Errorf("%s：应被拒绝", name)
		}
		if len(e.r.calls) != 0 {
			t.Errorf("%s：不得运行 codesign：%v", name, e.r.names())
		}
		e.wantOldIntact(t)
	}
}

func TestMacOSRejectsInvalidBundlePath(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "X.app")
	writeFile(t, file, []byte("not a dir"), 0o644)
	for name, p := range map[string]string{
		"相对路径":       "DuoHelm.app",
		"不以 .app 结尾": root,
		"文件而非目录":     file,
		"不存在":        filepath.Join(root, "Missing.app"),
		"只有 .app":    filepath.Join(root, ".app"),
		"空":          "",
	} {
		r := &fakeRunner{}
		inst := &MacOSAppInstaller{BundlePath: p, Runner: r}
		if err := inst.Install(context.Background(), installReq(t, "zip", appZip(t, "DuoHelm.app", newApp), "1.2.0")); !errors.Is(err, ErrInvalidUpdater) {
			t.Errorf("%s：应是 ErrInvalidUpdater，实际 %v", name, err)
		}
		if len(r.calls) != 0 {
			t.Errorf("%s：不得运行命令", name)
		}
	}
}

// 回滚只撤销本次 Install 自己做的改动：遗留的 .bak 是陈旧的，绝不能在没做过替换时被还原。
func TestMacOSRollbackNeverRestoresForeignBackup(t *testing.T) {
	e := newMacEnv(t, nil)
	writeFile(t, filepath.Join(e.bundle+".bak", "Contents", "MacOS", "duohelm-desktop"), []byte("STALE"), 0o755)
	if err := e.inst.Rollback(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	if readFile(t, e.exe()) != oldApp || !exists(e.bundle+".bak") {
		t.Fatal("没有做过替换时 Rollback 不得动 .app 与遗留的 .bak")
	}
	// 准备阶段失败（更新包没有 .app）同样不得触碰。
	req := installReq(t, "zip", buildZip(t, []zipEnt{{name: "README", body: "x"}}), "1.2.0")
	if err := e.inst.Install(context.Background(), req); !errors.Is(err, ErrBadPackage) {
		t.Fatalf("实际 %v", err)
	}
	if err := e.inst.Rollback(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if readFile(t, e.exe()) != oldApp {
		t.Fatal("准备阶段失败后 Rollback 不得把陈旧 .bak 还原到当前安装上")
	}
}

// dmg：hdiutil attach → ditto → hdiutil detach，再按同样流程验签并替换。fake 在挂载点里变出一个 .app（旁边还有 /Applications 链接的替身文件）。
func dmgRunner(t *testing.T, calls *[]string, failAt string) func(ctx context.Context, c Command) ([]byte, error) {
	return func(_ context.Context, c Command) ([]byte, error) {
		*calls = append(*calls, c.Path+" "+strings.Join(c.Args[:min(len(c.Args), 2)], " "))
		switch {
		case c.Path == "hdiutil" && c.Args[0] == "attach":
			mnt := c.Args[len(c.Args)-2] // ... -mountpoint <mnt> <dmg>
			writeFile(t, filepath.Join(mnt, "DuoHelm.app", "Contents", "MacOS", "duohelm-desktop"), []byte(newApp), 0o755)
			writeFile(t, filepath.Join(mnt, ".background", "bg.png"), []byte("bg"), 0o644)
		case c.Path == "ditto":
			if failAt == "ditto" {
				return []byte("ditto: no space"), errors.New("exit status 1")
			}
			if err := os.CopyFS(c.Args[1], os.DirFS(c.Args[0])); err != nil {
				t.Fatal(err)
			}
		case c.Path == "hdiutil" && c.Args[0] == "detach" && failAt == "detach" && len(c.Args) == 2:
			return []byte("busy"), errors.New("exit status 16")
		}
		return nil, nil
	}
}

func TestMacOSDMGMountsCopiesDetachesThenReplaces(t *testing.T) {
	var calls []string
	e := newMacEnv(t, dmgRunner(t, &calls, ""))
	e.req.Artifact.Format = "dmg"
	if err := e.inst.Install(context.Background(), e.req); err != nil {
		t.Fatal(err)
	}
	want := []string{"hdiutil attach -nobrowse", "ditto", "hdiutil detach", "codesign --verify", "codesign --verify"}
	if len(calls) != len(want) {
		t.Fatalf("调用序列应为 attach → ditto → detach → codesign ×2：%v", calls)
	}
	for i, w := range want {
		if !strings.HasPrefix(calls[i], strings.TrimSpace(w)) {
			t.Fatalf("第 %d 步应以 %q 开头：%v", i, w, calls)
		}
	}
	attach := e.r.calls[0]
	if strings.Join(attach.Args[:4], " ") != "attach -nobrowse -readonly -noautoopen" || attach.Args[len(attach.Args)-1] != e.req.ArtifactPath {
		t.Fatalf("attach 应只读、不进访达、不自动打开，且挂载传入的 dmg：%v", attach.Args)
	}
	if got := readFile(t, e.exe()); got != newApp {
		t.Fatalf("实际 %q", got)
	}
	if exists(filepath.Join(e.bundle, ".background")) || exists(filepath.Join(e.bundle, "..", ".background")) {
		t.Fatal("只复制 .app，不带出 dmg 里的其他内容")
	}
}

// 无论复制是否成功，挂载的 dmg 都必须卸载；卸载失败再强制卸载。
func TestMacOSDMGAlwaysDetaches(t *testing.T) {
	var calls []string
	e := newMacEnv(t, dmgRunner(t, &calls, "ditto"))
	e.req.Artifact.Format = "dmg"
	if err := e.inst.Install(context.Background(), e.req); err == nil || !strings.Contains(err.Error(), "no space") {
		t.Fatalf("复制失败应返回错误并带上输出：%v", err)
	}
	if last := calls[len(calls)-1]; !strings.HasPrefix(last, "hdiutil detach") {
		t.Fatalf("复制失败后仍要卸载：%v", calls)
	}
	e.wantOldIntact(t)

	calls = nil
	e = newMacEnv(t, dmgRunner(t, &calls, "detach"))
	e.req.Artifact.Format = "dmg"
	if err := e.inst.Install(context.Background(), e.req); err != nil {
		t.Fatalf("普通卸载失败但强制卸载成功时更新应继续：%v", err)
	}
	var forced bool
	for _, c := range e.r.calls {
		if c.Path == "hdiutil" && len(c.Args) == 3 && c.Args[1] == "-force" {
			forced = true
		}
	}
	if !forced {
		t.Fatalf("普通卸载失败后应改用 detach -force：%v", e.r.names())
	}
}

// 真实 codesign 只在 macOS 上存在：一个没有签名的 .app 必须被 --verify 拒绝，并回滚旧包。
func TestMacOSRealCodesignRejectsUnsignedApp(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Not run: 需要 macOS 的 codesign（当前 " + runtime.GOOS + "）")
	}
	if _, err := exec.LookPath("codesign"); err != nil {
		t.Skip("Not run: 未找到 codesign：" + err.Error())
	}
	e := newMacEnv(t, nil)
	e.inst.Runner = nil // 默认 ExecRunner
	err := e.inst.Install(context.Background(), e.req)
	if !errors.Is(err, ErrSignatureInvalid) {
		t.Fatalf("没有签名的 .app 应被 codesign --verify 拒绝：%v", err)
	}
	e.wantOldIntact(t)
}
