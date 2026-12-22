package pyenv

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"
)

// 假 uv：测试二进制自己重入。TestMain 在 PYENV_TEST_FAKE_UV 非空时按 uv 的方式响应并退出，
// 因此 EnsureEnv 启动的“uv”就是这个测试二进制，不依赖宿主机上有没有真的 uv。
//
//	PYENV_TEST_RECORD   每次 sync 调用追加一行 JSON（参数、工作目录、关键环境变量）
//	PYENV_TEST_MODE     ok（默认）| fail | hang | nopython | mutatelock
//	PYENV_TEST_VERSION  覆盖 --version 的输出
const (
	fakeEnv    = "PYENV_TEST_FAKE_UV"
	recordEnv  = "PYENV_TEST_RECORD"
	modeEnv    = "PYENV_TEST_MODE"
	versionEnv = "PYENV_TEST_VERSION"
	// systemPythonEnv 非空时，假 uv 以该目录里的 Python 为基础解释器（模拟 uv 选用系统 Python）。
	systemPythonEnv = "PYENV_TEST_SYSTEM_PYTHON"
)

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) != "" {
		os.Exit(fakeUV(os.Args[1:]))
	}
	os.Exit(m.Run())
}

type syncRecord struct {
	Args []string          `json:"args"`
	Cwd  string            `json:"cwd"`
	Env  map[string]string `json:"env"`
}

var recordedEnvNames = []string{
	"UV_PROJECT_ENVIRONMENT", "UV_PYTHON_INSTALL_DIR", "UV_CACHE_DIR", "UV_PYTHON_DOWNLOADS", "UV_PYTHON_PREFERENCE", "UV_NO_PROGRESS", "UV_NO_CONFIG",
	"UV_INDEX_URL", "UV_OFFLINE", "PIP_INDEX_URL", "VIRTUAL_ENV", "PYTHONPATH", "KEEP_ME",
}

func fakeUV(args []string) int {
	if len(args) == 1 && args[0] == "--version" {
		if v := os.Getenv(versionEnv); v != "" {
			fmt.Println(v)
		} else {
			fmt.Println("uv 0.13.9 (fake 2026-01-01)")
		}
		return 0
	}
	if len(args) == 0 || args[0] != "sync" {
		fmt.Fprintln(os.Stderr, "fake uv: 只支持 sync 与 --version")
		return 64
	}
	cwd, _ := os.Getwd()
	rec := syncRecord{Args: args, Cwd: cwd, Env: map[string]string{}}
	for _, n := range recordedEnvNames {
		if v, ok := os.LookupEnv(n); ok {
			rec.Env[n] = v
		}
	}
	if path := os.Getenv(recordEnv); path != "" {
		line, _ := json.Marshal(rec)
		f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			fmt.Fprintln(os.Stderr, "fake uv: 写记录失败:", err)
			return 65
		}
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
	envDir := os.Getenv("UV_PROJECT_ENVIRONMENT")
	mode := os.Getenv(modeEnv)
	switch mode {
	case "fail":
		_ = os.MkdirAll(envDir, 0o755) // 留下半成品，用来验证失败清理
		_ = os.WriteFile(filepath.Join(envDir, "pyvenv.cfg"), []byte("half"), 0o644)
		fmt.Fprintln(os.Stderr, "error: No solution found: fake failure marker")
		return 3
	case "hang":
		_ = os.MkdirAll(envDir, 0o755)
		time.Sleep(time.Hour)
		return 0
	case "mutatelock":
		for i, a := range args {
			if a == "--directory" && i+1 < len(args) {
				f, err := os.OpenFile(filepath.Join(args[i+1], LockName), os.O_APPEND|os.O_WRONLY, 0)
				if err == nil {
					_, _ = f.WriteString("# changed during sync\n")
					_ = f.Close()
				}
			}
		}
	}
	// 与真实 uv 一致：非空却没有 pyvenv.cfg 的目录不是虚拟环境，拒绝使用；重建时先删掉旧环境。
	if ents, _ := os.ReadDir(envDir); len(ents) > 0 {
		if _, err := os.Lstat(filepath.Join(envDir, "pyvenv.cfg")); err != nil {
			fmt.Fprintln(os.Stderr, "error: project virtual environment directory is not a valid Python environment")
			return 2
		}
	}
	if err := os.RemoveAll(envDir); err != nil {
		fmt.Fprintln(os.Stderr, "fake uv:", err)
		return 69
	}
	if err := os.MkdirAll(envDir, 0o755); err != nil {
		fmt.Fprintln(os.Stderr, "fake uv:", err)
		return 66
	}
	if err := writeFakeVenvConfig(envDir); err != nil {
		fmt.Fprintln(os.Stderr, "fake uv:", err)
		return 68
	}
	if mode != "nopython" {
		py := pythonPath(envDir, runtime.GOOS)
		_ = os.MkdirAll(filepath.Dir(py), 0o755)
		if err := os.WriteFile(py, []byte("fake python"), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, "fake uv:", err)
			return 67
		}
	}
	return 0
}

// writeFakeVenvConfig 按真实 uv 0.13.9 的字段写 pyvenv.cfg：home 是基础解释器所在目录（Windows 是安装根目录，POSIX 是其 bin）。
// 基础解释器取 UV_PYTHON_INSTALL_DIR 里已有的 cpython-*，没有就建一个（相当于 uv 下载）。
func writeFakeVenvConfig(envDir string) error {
	base := os.Getenv("UV_PYTHON_INSTALL_DIR")
	name := "cpython-3.12.16-fake"
	if ents, _ := os.ReadDir(base); len(ents) > 0 && strings.HasPrefix(ents[0].Name(), "cpython-") {
		name = ents[0].Name()
	}
	home, exe := filepath.Join(base, name), "python.exe"
	if runtime.GOOS != "windows" {
		home, exe = filepath.Join(home, "bin"), "python3"
	}
	if sys := os.Getenv(systemPythonEnv); sys != "" {
		home = sys
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(home, exe), []byte("fake base python"), 0o755); err != nil {
		return err
	}
	cfg := "home = " + home + "\nimplementation = CPython\nuv = 0.13.9\nversion_info = 3.12.16\ninclude-system-site-packages = false\n"
	return os.WriteFile(filepath.Join(envDir, "pyvenv.cfg"), []byte(cfg), 0o644)
}

func selfExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// useFakeUV 让子进程里的“uv”是本测试二进制，并返回它的路径与调用记录文件路径。
func useFakeUV(t *testing.T, mode string) (uvBin, record string) {
	t.Helper()
	record = filepath.Join(t.TempDir(), "record.jsonl")
	t.Setenv(fakeEnv, "1")
	t.Setenv(recordEnv, record)
	t.Setenv(modeEnv, mode)
	return selfExe(t), record
}

func readRecords(t *testing.T, path string) []syncRecord {
	t.Helper()
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("打开记录: %v", err)
	}
	defer func() { _ = f.Close() }()
	var out []syncRecord
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var r syncRecord
		if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
			t.Fatalf("解析记录 %q: %v", sc.Text(), err)
		}
		out = append(out, r)
	}
	return out
}

const (
	validManifest  = "[plugin]\nid = \"cn.duohelm.sim.echo\"\nname = \"x\"\n"
	validPyproject = "[project]\nname = \"x\"\nversion = \"0.1.0\"\n"
	validLock      = "version = 1\nrequires-python = \">=3.11\"\n"
)

// newPluginDir 建一个合法的插件目录并返回路径。
func newPluginDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "plugin")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, ManifestName), validManifest)
	writeFile(t, filepath.Join(dir, PyprojectName), validPyproject)
	writeFile(t, filepath.Join(dir, LockName), validLock)
	return dir
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// snapshotTree 返回目录下全部条目的清单（文件记相对路径、大小与修改时间，目录只记相对路径），用来断言目录没有被写入。
func snapshotTree(t *testing.T, root string) string {
	t.Helper()
	var lines []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			// 不记目录的时间与大小：Windows 可能延迟刷新目录的修改时间，没有新写入时两次读到的值也会不同。
			lines = append(lines, rel+" dir")
			return nil
		}
		lines = append(lines, fmt.Sprintf("%s %d %d", rel, fi.Size(), fi.ModTime().UnixNano()))
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

func copyFile(t *testing.T, dst, src string, mode os.FileMode) {
	t.Helper()
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
}

// Windows 可能延迟刷新目录的修改时间：目录时间变化不算改动，文件变化与条目增减仍要能看出来。
func TestSnapshotTreeIgnoresDirTimes(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	file := filepath.Join(sub, "f")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshotTree(t, root)
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(sub, later, later); err != nil {
		t.Fatal(err)
	}
	if after := snapshotTree(t, root); after != before {
		t.Fatalf("只有目录时间变化，快照不应改变:\n前:\n%s\n后:\n%s", before, after)
	}
	if err := os.Chtimes(file, later, later); err != nil {
		t.Fatal(err)
	}
	changed := snapshotTree(t, root)
	if changed == before {
		t.Fatal("文件被改写，快照应改变")
	}
	if err := os.Mkdir(filepath.Join(sub, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	if snapshotTree(t, root) == changed {
		t.Fatal("新增空目录，快照应改变")
	}
}
