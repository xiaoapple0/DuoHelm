package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	oldBin = "OLD-BINARY"
	newBin = "NEW-BINARY"
)

// archiveEnv 是一次 archive 渠道安装的现场：dir 是安装目录，里面有“旧二进制”。
type archiveEnv struct {
	dir, exe string
	inst     *ArchiveInstaller
	req      InstallRequest
}

// newArchiveEnv 构造安装现场：旧二进制内容为 oldBin，更新包是只含新二进制（内容 body）的 tar.gz，目标版本 1.2.0。
func newArchiveEnv(t *testing.T, body string, r Runner) *archiveEnv {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, exeName())
	writeFile(t, exe, []byte(oldBin), 0o755)
	pkg := buildTarGz(t, []tarEnt{{name: exeName(), body: body, mode: 0o755}})
	return &archiveEnv{
		dir: dir, exe: exe,
		inst: &ArchiveInstaller{ExePath: exe, Runner: r, SmokeEnv: envFor("version:1.2.0")},
		req:  installReq(t, "tar.gz", pkg, "1.2.0"),
	}
}

func (e *archiveEnv) wantUntouched(t *testing.T) {
	t.Helper()
	if got := readFile(t, e.exe); got != oldBin {
		t.Fatalf("旧二进制应原样还原，实际 %q", got)
	}
	for _, leftover := range []string{e.exe + ".bak", e.exe + ".new"} {
		if exists(leftover) {
			t.Fatalf("不应残留 %s", leftover)
		}
	}
	if names := entries(t, e.dir); len(names) != 1 {
		t.Fatalf("安装目录里应只有旧二进制，实际 %v", names)
	}
}

func TestArchiveInstallReplacesBinaryRunsSmokeThenCleansBackup(t *testing.T) {
	var atSmoke struct{ exe, bak string }
	r := versionRunner("1.2.0")
	var env *archiveEnv
	inner := r.fn
	r.fn = func(ctx context.Context, c Command) ([]byte, error) {
		// 冒烟发生时：新二进制已就位、旧二进制还在 .bak 里（成功之前不得清理备份）。
		atSmoke.exe, atSmoke.bak = readFile(t, env.exe), readFile(t, env.exe+".bak")
		return inner(ctx, c)
	}
	env = newArchiveEnv(t, newBin, r)
	if err := env.inst.Install(context.Background(), env.req); err != nil {
		t.Fatal(err)
	}
	if atSmoke.exe != newBin || atSmoke.bak != oldBin {
		t.Fatalf("冒烟时应是新二进制就位且 .bak 保存旧二进制：%+v", atSmoke)
	}
	if len(r.calls) != 1 || r.calls[0].Path != env.exe || strings.Join(r.calls[0].Args, " ") != "--version" ||
		strings.Join(r.calls[0].Env, ",") != helperEnv+"=version:1.2.0" {
		t.Fatalf("冒烟应对已就位的二进制运行 --version 并带上 SmokeEnv：%+v", r.calls)
	}
	if got := readFile(t, env.exe); got != newBin {
		t.Fatalf("成功后应是新二进制，实际 %q", got)
	}
	if names := entries(t, env.dir); len(names) != 1 {
		t.Fatalf("成功后不应残留 .bak / .new，实际 %v", names)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(env.exe); st.Mode().Perm() != 0o755 {
			t.Fatalf("POSIX 上新二进制应为 0755，实际 %v", st.Mode().Perm())
		}
	}
	if err := env.inst.Rollback(context.Background(), env.req); err != nil || readFile(t, env.exe) != newBin {
		t.Fatalf("成功之后的 Rollback 必须是空操作（不得把旧版本还原回去）：%v", err)
	}
}

// 冒烟失败的各种形态都自动还原旧二进制，并清理 .new / 暂存副本；之后编排层再调 Rollback 是空操作。
func TestArchiveSmokeFailureRestoresOldBinary(t *testing.T) {
	cases := []struct {
		name string
		fn   func(ctx context.Context, c Command) ([]byte, error)
		want error
	}{
		{"命令非零退出", func(context.Context, Command) ([]byte, error) { return []byte("boom"), errors.New("exit status 3") }, ErrSmokeFailed},
		{"版本号不符", func(context.Context, Command) ([]byte, error) { return []byte("duohelm 1.1.0\n"), nil }, ErrVersionMismatch},
		{"没有任何输出", func(context.Context, Command) ([]byte, error) { return nil, nil }, ErrVersionMismatch},
		{"版本号只是子串", func(context.Context, Command) ([]byte, error) { return []byte("duohelm 11.2.0\n"), nil }, ErrVersionMismatch},
		{"ctx 已取消", func(ctx context.Context, _ Command) ([]byte, error) { return nil, context.Canceled }, ErrSmokeFailed},
	}
	for _, c := range cases {
		env := newArchiveEnv(t, newBin, &fakeRunner{fn: c.fn})
		err := env.inst.Install(context.Background(), env.req)
		if !errors.Is(err, c.want) || !errors.Is(err, ErrSmokeFailed) {
			t.Errorf("%s：期望 %v 与 ErrSmokeFailed，实际 %v", c.name, c.want, err)
		}
		if errors.Is(err, ErrRollbackFailed) {
			t.Errorf("%s：不应回滚失败 %v", c.name, err)
		}
		env.wantUntouched(t)
		if err := env.inst.Rollback(context.Background(), env.req); err != nil {
			t.Errorf("%s：Rollback 应是空操作，实际 %v", c.name, err)
		}
		env.wantUntouched(t)
	}
}

// 真实子进程的冒烟：新二进制是测试二进制的副本，按 SmokeEnv 的模式响应 --version。
func TestArchiveSmokeWithRealProcess(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		wantErr bool
	}{{"version:1.2.0", false}, {"version:1.1.0", true}, {"crash", true}} {
		dir := t.TempDir()
		exe := filepath.Join(dir, exeName())
		writeFile(t, exe, []byte(oldBin), 0o755)
		pkg := helperTarGz(t, "duohelm-1.2.0/"+exeName())
		inst := &ArchiveInstaller{ExePath: exe, SmokeEnv: envFor(tc.mode)}
		err := inst.Install(context.Background(), installReq(t, "tar.gz", pkg, "1.2.0"))
		if tc.wantErr != (err != nil) {
			t.Fatalf("%s：错误 = %v", tc.mode, err)
		}
		if tc.wantErr {
			if got := readFile(t, exe); got != oldBin {
				t.Fatalf("%s：冒烟失败后应还原旧二进制，实际长度 %d", tc.mode, len(got))
			}
			if names := entries(t, dir); len(names) != 1 {
				t.Fatalf("%s：残留 %v", tc.mode, names)
			}
		} else if got := readFile(t, exe); got == oldBin || len(got) != len(helperBytes(t)) {
			t.Fatalf("%s：应已替换为新二进制", tc.mode)
		}
	}
}

func TestArchiveSmokeTimeoutKillsProcessAndRollsBack(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, exeName())
	writeFile(t, exe, []byte(oldBin), 0o755)
	pkg := helperTarGz(t, exeName())
	inst := &ArchiveInstaller{ExePath: exe, SmokeEnv: envFor("hang"), SmokeTimeout: 300 * time.Millisecond}
	start := time.Now()
	err := inst.Install(context.Background(), installReq(t, "tar.gz", pkg, "1.2.0"))
	if !errors.Is(err, ErrSmokeFailed) {
		t.Fatalf("冒烟超时应是 ErrSmokeFailed，实际 %v", err)
	}
	if time.Since(start) > 30*time.Second {
		t.Fatal("冒烟超时后必须强杀子进程而不是等它睡完")
	}
	if got := readFile(t, exe); got != oldBin || len(entries(t, dir)) != 1 {
		t.Fatalf("超时后应还原且无残留：%v", entries(t, dir))
	}
}

// 更新包有问题时在动旧文件之前就拒绝：安装目录里什么都不变。
func TestArchiveRejectsBadPackagesBeforeTouchingInstall(t *testing.T) {
	good := func() []byte { return buildTarGz(t, []tarEnt{{name: exeName(), body: newBin, mode: 0o755}}) }
	for name, tc := range map[string]struct {
		pkg    []byte
		format string
		want   error
	}{
		"没有目标二进制":        {buildTarGz(t, []tarEnt{{name: "README", body: "x"}}), "tar.gz", ErrBadPackage},
		"目标二进制是空文件":      {buildTarGz(t, []tarEnt{{name: exeName(), body: ""}}), "tar.gz", ErrBadPackage},
		"目标二进制在深层目录":     {buildTarGz(t, []tarEnt{{name: "a/b/" + exeName(), body: newBin}}), "tar.gz", ErrBadPackage},
		"两个顶层目录":         {buildTarGz(t, []tarEnt{{name: "a/" + exeName(), body: newBin}, {name: "b/" + exeName(), body: newBin}}), "tar.gz", ErrBadPackage},
		"格式不被渠道支持":       {good(), "exe", ErrBadPackage},
		"dmg 不是 archive": {good(), "dmg", ErrBadPackage},
		"损坏的压缩包":         {[]byte("not a gzip"), "tar.gz", nil},
		"路径穿越":           {buildTarGz(t, []tarEnt{{name: "../" + exeName(), body: newBin}}), "tar.gz", ErrUnsafeArchive},
	} {
		r := versionRunner("1.2.0")
		env := newArchiveEnv(t, newBin, r)
		req := installReq(t, tc.format, tc.pkg, "1.2.0")
		err := env.inst.Install(context.Background(), req)
		if err == nil || (tc.want != nil && !errors.Is(err, tc.want)) {
			t.Errorf("%s：期望 %v，实际 %v", name, tc.want, err)
		}
		if len(r.calls) != 0 {
			t.Errorf("%s：不得运行任何命令", name)
		}
		env.wantUntouched(t)
	}
}

func TestArchiveFindsBinaryInSingleTopLevelDirectory(t *testing.T) {
	r := versionRunner("1.2.0")
	env := newArchiveEnv(t, newBin, r)
	pkg := buildTarGz(t, []tarEnt{
		{name: "duohelm-1.2.0/", typ: '5', mode: 0o755},
		{name: "duohelm-1.2.0/" + exeName(), body: newBin, mode: 0o755},
		{name: "duohelm-1.2.0/LICENSE", body: "x"},
	})
	if err := env.inst.Install(context.Background(), installReq(t, "tar.gz", pkg, "1.2.0")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, env.exe); got != newBin {
		t.Fatalf("实际 %q", got)
	}
	if names := entries(t, env.dir); len(names) != 1 {
		t.Fatalf("只替换主二进制，不带出包里的其他文件：%v", names)
	}
}

func TestArchiveZipFormat(t *testing.T) {
	r := versionRunner("1.2.0")
	env := newArchiveEnv(t, newBin, r)
	pkg := buildZip(t, []zipEnt{{name: exeName(), body: newBin, mode: 0o755}})
	if err := env.inst.Install(context.Background(), installReq(t, "zip", pkg, "1.2.0")); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, env.exe); got != newBin {
		t.Fatalf("实际 %q", got)
	}
}

func TestArchiveRejectsInvalidExePath(t *testing.T) {
	dir := t.TempDir()
	r := versionRunner("1.2.0")
	pkg := buildTarGz(t, []tarEnt{{name: exeName(), body: newBin}})
	for name, exe := range map[string]string{
		"相对路径": exeName(),
		"空路径":  "",
		"目录":   dir,
		"不存在":  filepath.Join(dir, "missing"),
	} {
		inst := &ArchiveInstaller{ExePath: exe, Runner: r}
		err := inst.Install(context.Background(), installReq(t, "tar.gz", pkg, "1.2.0"))
		if err == nil {
			t.Errorf("%s：应被拒绝", name)
		}
	}
	if len(r.calls) != 0 {
		t.Fatal("不得运行任何命令")
	}
}

// 回滚只撤销本次 Install 自己做的改动：磁盘上上一次遗留的 .bak 是陈旧版本，绝不能被“还原”回去覆盖当前安装。
func TestArchiveRollbackNeverRestoresForeignBackup(t *testing.T) {
	env := newArchiveEnv(t, newBin, versionRunner("1.2.0"))
	writeFile(t, env.exe+".bak", []byte("STALE-OLDER-VERSION"), 0o755)
	writeFile(t, env.exe+".new", []byte("STALE-NEW"), 0o755)
	before := dirSnapshot(t, env.dir)
	// 没有执行过 Install（或 Install 在备份之前就失败）时，Rollback 不得动任何文件。
	if err := env.inst.Rollback(context.Background(), env.req); err != nil {
		t.Fatal(err)
	}
	if !sameSnapshot(before, dirSnapshot(t, env.dir)) {
		t.Fatal("没有做过任何改动时 Rollback 不得动磁盘上已有的 .bak / .new")
	}

	// Install 在备份之前失败（更新包里没有二进制）：当前安装与遗留文件都不变。
	req := installReq(t, "tar.gz", buildTarGz(t, []tarEnt{{name: "README", body: "x"}}), "1.2.0")
	if err := env.inst.Install(context.Background(), req); !errors.Is(err, ErrBadPackage) {
		t.Fatalf("实际 %v", err)
	}
	if err := env.inst.Rollback(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !sameSnapshot(before, dirSnapshot(t, env.dir)) {
		t.Fatal("准备阶段失败后 Rollback 不得把陈旧 .bak 还原到当前二进制上")
	}
}

// 上一次遗留的 .bak / .new 在新一次安装开头被清除：成功时它们消失；冒烟失败时还原的是这一次的旧二进制而不是陈旧备份。
func TestArchiveClearsStaleLeftoversAndRestoresOwnBackup(t *testing.T) {
	ok := newArchiveEnv(t, newBin, versionRunner("1.2.0"))
	writeFile(t, ok.exe+".bak", []byte("STALE"), 0o755)
	writeFile(t, ok.exe+".new", []byte("STALE-NEW"), 0o755)
	if err := ok.inst.Install(context.Background(), ok.req); err != nil {
		t.Fatal(err)
	}
	if names := entries(t, ok.dir); len(names) != 1 || readFile(t, ok.exe) != newBin {
		t.Fatalf("成功后应只有新二进制：%v", names)
	}

	bad := newArchiveEnv(t, newBin, versionRunner("9.9.9"))
	writeFile(t, bad.exe+".bak", []byte("STALE"), 0o755)
	if err := bad.inst.Install(context.Background(), bad.req); !errors.Is(err, ErrSmokeFailed) {
		t.Fatalf("实际 %v", err)
	}
	bad.wantUntouched(t)
}

// 还原本身失败时必须如实报告（编排层据此报“回滚失败”），状态保留以便重试；之后 Rollback 可以补做。
func TestArchiveRollbackFailureIsReportedAndRetryable(t *testing.T) {
	r := &fakeRunner{}
	env := newArchiveEnv(t, newBin, r)
	r.fn = func(context.Context, Command) ([]byte, error) {
		// 冒烟时把 .bak 变成非空目录之外的障碍：删掉它，使“还原旧二进制”的 rename 失败。
		if err := os.Remove(env.exe + ".bak"); err != nil {
			t.Fatal(err)
		}
		return []byte("duohelm 0.0.1"), nil
	}
	err := env.inst.Install(context.Background(), env.req)
	if !errors.Is(err, ErrSmokeFailed) || !errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("应同时报告冒烟失败与回滚失败，实际 %v", err)
	}
	// 备份恢复后重试成功。
	writeFile(t, env.exe+".bak", []byte(oldBin), 0o755)
	if err := env.inst.Rollback(context.Background(), env.req); err != nil {
		t.Fatalf("重试应成功：%v", err)
	}
	env.wantUntouched(t)
}

// Windows 重命名语义：正在运行的 .exe 不能被删除或覆盖，但可以被重命名。archive 渠道正是靠“先改名再就位”替换自己。
// 本用例在所有平台运行，对“旧二进制仍在运行”的实际后果按平台断言：POSIX 立即清掉 .bak，Windows 上删不掉所以 .bak 留着、
// 更新照样成功，并在下一次更新（旧进程已退出）时清理。
func TestArchiveReplacesRunningBinary(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, exeName())
	// 旧二进制与新二进制字节相同（不向可执行文件追加标记，否则会破坏 macOS arm64 上 Mach-O 的 ad-hoc 签名而被内核杀掉），
	// 新旧靠旧文件上预先设置的固定 mtime 区分（重命名保留 mtime，新解压出的文件是当前时间）；
	// 不用 os.SameFile：Windows 上 os.Stat 的文件身份是按路径惰性取得的，替换前后会指向同一个新文件。
	writeFile(t, exe, helperBytes(t), 0o755)
	oldTime := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(exe, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	child := startSleeper(t, exe) // 返回时旧进程已打印就绪行
	if !child.alive() {
		t.Fatal("前提不成立：旧进程应在运行")
	}

	pkg := helperTarGz(t, exeName())
	inst := &ArchiveInstaller{ExePath: exe, SmokeEnv: envFor("version:1.2.0")}
	if err := inst.Install(context.Background(), installReq(t, "tar.gz", pkg, "1.2.0")); err != nil {
		t.Fatalf("替换正在运行的二进制应成功（重命名语义）：%v", err)
	}
	after, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	if after.ModTime().Equal(oldTime) || readFile(t, exe) != string(helperBytes(t)) {
		t.Fatalf("exe 应已被替换为新文件（mtime 仍是旧标记 %v）", after.ModTime())
	}
	if !child.alive() {
		t.Fatal("旧进程不应被更新器杀掉")
	}
	bak := exe + ".bak"
	if runtime.GOOS == "windows" {
		if !exists(bak) {
			t.Fatal("Windows 上正在运行的旧二进制删不掉，.bak 应保留而不是让更新失败")
		}
	} else if exists(bak) {
		t.Fatal("POSIX 上应立即清理 .bak")
	}

	child.stop()
	if err := inst.Install(context.Background(), installReq(t, "tar.gz", pkg, "1.2.0")); err != nil {
		t.Fatalf("下一次更新应能清掉遗留 .bak：%v", err)
	}
	if names := entries(t, dir); len(names) != 1 {
		t.Fatalf("旧进程退出后的下一次更新应清理干净：%v", names)
	}
}

// 过期的 .bak 可能是任何东西（这里是非空目录）：rename 不会覆盖它，只有开头先清除才能继续，所以清除是更新成功的前提。
func TestArchiveClearsStaleBackupThatRenameCannotReplace(t *testing.T) {
	env := newArchiveEnv(t, newBin, versionRunner("1.2.0"))
	writeFile(t, filepath.Join(env.exe+".bak", "sub", "x"), []byte("stale"), 0o644)
	if err := env.inst.Install(context.Background(), env.req); err != nil {
		t.Fatal(err)
	}
	if names := entries(t, env.dir); len(names) != 1 || readFile(t, env.exe) != newBin {
		t.Fatalf("成功后应只有新二进制：%v", names)
	}
}
