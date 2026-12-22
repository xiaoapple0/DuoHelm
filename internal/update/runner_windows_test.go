//go:build windows

package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// NSIS 要求 /D= 不带引号（即使路径含空格）。Verbatim 命令必须把参数原样拼进命令行：真实启动测试二进制的副本
// （文件名 duohelm-update-setup.exe 时它把收到的原始命令行写到自己旁边），核对没有引号被插进 /D= 里。
func TestExecRunnerVerbatimKeepsNSISDirUnquoted(t *testing.T) {
	stage := t.TempDir()
	setup := filepath.Join(stage, setupHelperName)
	writeFile(t, setup, helperBytes(t), 0o755)
	installDir := `C:\Program Files\Duo Helm`

	if _, err := (ExecRunner{}).Run(context.Background(), Command{Path: setup, Args: []string{"/S", "/D=" + installDir}, Verbatim: true}); err != nil {
		t.Fatal(err)
	}
	got := readFile(t, filepath.Join(stage, "setup-cmdline.txt"))
	if want := `"` + setup + `" /S /D=` + installDir; got != want {
		t.Fatalf("命令行应为 %q，实际 %q", want, got)
	}

	// 对照：不用 Verbatim 时 Go 会给含空格的参数加引号，正是 NSIS 不接受的形态。
	if _, err := (ExecRunner{}).Run(context.Background(), Command{Path: setup, Args: []string{"/S", "/D=" + installDir}}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "setup-cmdline.txt")); !strings.Contains(got, `"/D=`+installDir+`"`) {
		t.Fatalf("对照组应带引号，实际 %q", got)
	}
}

// 端到端：NSISInstaller 经真实 ExecRunner 执行（假安装包是测试二进制副本，不做任何安装），命令行里 /D= 原样。
func TestNSISInstallerRealExecUsesVerbatimCommandLine(t *testing.T) {
	stage := t.TempDir()
	art := filepath.Join(stage, "artifact")
	writeFile(t, art, helperBytes(t), 0o755)
	// 安装后的“duohelm.exe”：测试二进制副本，按 SmokeEnv 之外的方式拿不到环境，所以这里用 Runner 包装只对版本校验命令放行。
	inner := ExecRunner{}
	var setupRan bool
	r := runnerFunc(func(ctx context.Context, c Command) ([]byte, error) {
		if c.Verbatim {
			setupRan = true
			return inner.Run(ctx, c)
		}
		return []byte("duohelm 1.2.0\n"), nil
	})
	inst := &NSISInstaller{InstalledExe: filepath.Join(stage, "duohelm.exe"), InstallDir: `C:\Program Files\Duo Helm`, Runner: r}
	req := InstallRequest{Plan: Plan{TargetVersion: "1.2.0", Artifact: Artifact{Format: "exe"}}, ArtifactPath: art, StagingDir: stage}
	if err := inst.Install(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	if !setupRan {
		t.Fatal("安装包应被执行")
	}
	want := `"` + filepath.Join(stage, "duohelm-update-setup.exe") + `" /S /D=C:\Program Files\Duo Helm`
	if got := readFile(t, filepath.Join(stage, "setup-cmdline.txt")); got != want {
		t.Fatalf("命令行应为 %q，实际 %q", want, got)
	}
}

type runnerFunc func(ctx context.Context, c Command) ([]byte, error)

func (f runnerFunc) Run(ctx context.Context, c Command) ([]byte, error) { return f(ctx, c) }

// ShellExecuteEx 回退（UAC 路径）：启动、等待并检查退出码。本机无法制造“需要管理员权限”的清单，
// 所以这里只验证它作为独立函数能启动无需提权的程序、传参、等待退出并映射退出码；弹 UAC 本身 Not run。
func TestShellExecuteWaitRunsWaitsAndMapsExitCode(t *testing.T) {
	stage := t.TempDir()
	exe := filepath.Join(stage, shellExecHelperName)
	writeFile(t, exe, helperBytes(t), 0o755)

	if err := shellExecuteWait(context.Background(), exe, "/S /D=x"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(stage, "shellexec-args.txt")); got != "/S|/D=x" {
		t.Fatalf("参数应原样传给程序，实际 %q", got)
	}
	if err := shellExecuteWait(context.Background(), exe, "exit7"); err == nil || !strings.Contains(err.Error(), "7") {
		t.Fatalf("非零退出码必须变成错误：%v", err)
	}
	_ = os.Remove(exe)
	if err := shellExecuteWait(context.Background(), exe, ""); err == nil {
		t.Fatal("程序不存在应报错")
	}
}

func TestElevatedFallbackOnlyHandlesElevationRequired(t *testing.T) {
	if _, handled, _ := elevatedFallback(context.Background(), Command{Path: "x"}, os.ErrNotExist); handled {
		t.Fatal("只有 ERROR_ELEVATION_REQUIRED 才走回退，其他启动失败必须保留原错误")
	}
	// 有余量的 ctx：立即退出的程序正常完成。时限从启动之前就开始计，包含 ShellExecuteEx 与系统加载新写出的可执行文件的时间，
	// 本机实测单次启动就可能超过 1 秒，所以这里只作防挂死的宽上限，不得收紧成对启动速度的断言。
	stage := t.TempDir()
	exe := filepath.Join(stage, shellExecHelperName)
	writeFile(t, exe, helperBytes(t), 0o755)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := shellExecuteWait(ctx, exe, ""); err != nil {
		t.Fatal(err)
	}
}

// ctx 已取消时不得启动程序（否则会白白弹出 UAC 并运行安装包）。
func TestShellExecuteWaitDoesNotStartWhenContextCanceled(t *testing.T) {
	stage := t.TempDir()
	exe := filepath.Join(stage, shellExecHelperName)
	writeFile(t, exe, helperBytes(t), 0o755)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := shellExecuteWait(ctx, exe, "marker"); !errors.Is(err, context.Canceled) {
		t.Fatalf("应返回 context.Canceled，实际 %v", err)
	}
	if exists(filepath.Join(stage, "shellexec-args.txt")) {
		t.Fatal("ctx 已取消时不得启动程序")
	}
}
