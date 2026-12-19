package update

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// 渠道安装器的测试辅助（Issue #87 P8.2b-2）。
//
// 真实可执行文件：测试二进制自己重入，不依赖宿主机上的任何程序。TestMain 在 helperEnv 非空时按“假 duohelm”响应并退出，
// 或在可执行文件名是 setupHelperName / shellExecHelperName 时按“假 NSIS 安装包”响应（这两个名字下运行不经环境变量，
// 因为 NSIS 命令不追加环境，ShellExecuteEx 也无法传环境）：
//
//	DUOHELM_UPDATE_TEST_HELPER=version:<v>   --version 输出 "duohelm <v>"，退出 0
//	DUOHELM_UPDATE_TEST_HELPER=crash         输出 boom，退出 3
//	DUOHELM_UPDATE_TEST_HELPER=hang          一直睡眠，直到被强杀
//	DUOHELM_UPDATE_TEST_HELPER=sleep         同 hang，用来当“正在运行的旧二进制”
const (
	helperEnv           = "DUOHELM_UPDATE_TEST_HELPER"
	setupHelperName     = "duohelm-update-setup.exe"
	shellExecHelperName = "shellexec-helper.exe"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(helperMain(mode))
	}
	switch filepath.Base(os.Args[0]) {
	case setupHelperName:
		// 把收到的原始命令行写到自己旁边，供测试核对 /D= 是否原样、无引号。
		_ = os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), "setup-cmdline.txt"), []byte(rawCommandLine()), 0o600)
		os.Exit(0)
	case shellExecHelperName:
		code := 0
		if len(os.Args) > 1 && os.Args[1] == "exit7" {
			code = 7
		}
		_ = os.WriteFile(filepath.Join(filepath.Dir(os.Args[0]), "shellexec-args.txt"), []byte(strings.Join(os.Args[1:], "|")), 0o600)
		os.Exit(code)
	}
	os.Exit(m.Run())
}

func helperMain(mode string) int {
	switch {
	case strings.HasPrefix(mode, "version:"):
		if len(os.Args) == 2 && os.Args[1] == "--version" {
			fmt.Printf("duohelm %s\n", strings.TrimPrefix(mode, "version:"))
			return 0
		}
		return 2
	case mode == "envcheck":
		if os.Getenv("DUOHELM_SECRET_TOKEN") != "" {
			fmt.Println("LEAK")
			return 5
		}
		fmt.Println("clean")
		return 0
	case mode == "crash":
		fmt.Println("boom")
		return 3
	case mode == "hang" || mode == "sleep":
		time.Sleep(2 * time.Minute)
		return 0
	}
	return 4
}

// helperBytes 返回测试二进制自身的内容，用作“新版本二进制”。
var (
	helperOnce sync.Once
	helperData []byte
	helperErr  error
)

func helperBytes(t testing.TB) []byte {
	t.Helper()
	helperOnce.Do(func() {
		var exe string
		if exe, helperErr = os.Executable(); helperErr == nil {
			helperData, helperErr = os.ReadFile(exe)
		}
	})
	if helperErr != nil {
		t.Fatal(helperErr)
	}
	return helperData
}

func envFor(mode string) []string { return []string{helperEnv + "=" + mode} }

// exeName 是各平台上 duohelm 主二进制的文件名。
func exeName() string {
	if runtime.GOOS == "windows" {
		return "duohelm.exe"
	}
	return "duohelm"
}

func writeFile(t testing.TB, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func readFile(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// startSleeper 把 exePath（须是测试二进制的副本）作为“正在运行的旧二进制”启动，并保证测试结束前它已被强杀并回收。
func startSleeper(t *testing.T, exePath string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(exePath)
	cmd.Env = append(os.Environ(), helperEnv+"=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	killed := false
	kill := func() {
		if !killed {
			killed = true
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	t.Cleanup(kill)
	return cmd
}

// stopSleeper 强杀并回收 startSleeper 启动的进程（Windows 上进程退出后文件锁的释放可能略有延迟，所以等一小会儿）。
func stopSleeper(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	time.Sleep(200 * time.Millisecond)
}

// fakeRunner 记录每次调用并交给 fn 处理；fn 为 nil 时返回空输出与成功。
type fakeRunner struct {
	mu    sync.Mutex
	calls []Command
	fn    func(ctx context.Context, c Command) ([]byte, error)
}

func (f *fakeRunner) Run(ctx context.Context, c Command) ([]byte, error) {
	f.mu.Lock()
	f.calls = append(f.calls, c)
	f.mu.Unlock()
	if f.fn == nil {
		return nil, nil
	}
	return f.fn(ctx, c)
}

func (f *fakeRunner) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		out = append(out, baseName(c.Path)+" "+strings.Join(c.Args, " "))
	}
	return out
}

func versionRunner(v string) *fakeRunner {
	return &fakeRunner{fn: func(context.Context, Command) ([]byte, error) { return []byte("duohelm " + v + "\n"), nil }}
}

// dirSnapshot 返回 dir 下所有条目（相对路径）到内容的映射，目录的值为 "<dir>"，用于断言“什么都没改”。
func dirSnapshot(t testing.TB, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			out[filepath.ToSlash(rel)] = "<dir>"
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func sameSnapshot(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || !bytes.Equal([]byte(v), []byte(w)) {
			return false
		}
	}
	return true
}

// installReq 构造一次安装请求：artifact 内容写进私有暂存目录里的 artifact 文件。
func installReq(t testing.TB, format string, artifact []byte, target string) InstallRequest {
	t.Helper()
	stage := t.TempDir()
	path := filepath.Join(stage, "artifact")
	writeFile(t, path, artifact, 0o600)
	return InstallRequest{
		Plan:         Plan{CurrentVersion: "1.1.0", TargetVersion: target, Channel: "x", Artifact: Artifact{Format: format, URL: "https://updates.example/duohelm"}},
		ArtifactPath: path,
		StagingDir:   stage,
	}
}

var (
	tarMu    sync.Mutex
	tarCache = map[string][]byte{}
)

// helperTarGz 返回只含一个条目 name（内容是测试二进制自身）的 tar.gz；按名字缓存，因为压缩十几 MiB 的二进制不便宜。
func helperTarGz(t testing.TB, name string) []byte {
	t.Helper()
	tarMu.Lock()
	defer tarMu.Unlock()
	if b, ok := tarCache[name]; ok {
		return b
	}
	b := buildTarGz(t, []tarEnt{{name: name, body: string(helperBytes(t)), mode: 0o755}})
	tarCache[name] = b
	return b
}
