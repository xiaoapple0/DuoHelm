package pyenv

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 用真实 uv 与真实 Python 验证 Issue #167（离线、无第三方依赖的插件，不需要 uv 缓存；只需设置 PYENV_TEST_UV_PYTHON_DIR）：
// 旧环境的进程仍在运行时，另一份内置 Python 得到自己的环境，旧进程照常导入此前没加载过的模块；程序目录移动后原地重建。
func TestRealUVPythonMovedAndSharedDataDir(t *testing.T) {
	src := os.Getenv(realPythonEnv)
	if src == "" {
		t.Skipf("未设置 %s（uv 管理的 Python 安装目录）", realPythonEnv)
	}
	uv, err := ResolveUV("", "", true)
	if err != nil {
		t.Skipf("PATH 上没有可用的 uv: %v", err)
	}
	// 只取一个真实的版本目录：uv 建的小版本别名在 Windows 上是指向绝对路径的联接点，不能带进沙箱。
	ents, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	name := ""
	for _, e := range ents {
		if e.IsDir() && strings.HasPrefix(e.Name(), "cpython-") {
			name = e.Name()
		}
	}
	if name == "" {
		t.Fatalf("%s 下没有 cpython-* 目录", src)
	}
	sb := testsandbox.New(t)
	copyApp := func(app string) string {
		dir := filepath.Join(sb.Root, app, "python")
		copyTree(t, filepath.Join(dir, name), filepath.Join(src, name))
		return dir
	}
	o := Options{
		PluginDir: newPluginDir(t), DataDir: filepath.Join(sb.Root, "data"), UVBin: uv.Path, Offline: true,
		PythonDir: copyApp("app-a"), ManagedPythonOnly: true, Timeout: time.Minute,
	}
	writeFile(t, filepath.Join(o.PluginDir, PyprojectName), "[project]\nname = \"p\"\nversion = \"0.1.0\"\nrequires-python = \">=3.12\"\ndependencies = []\n")
	writeFile(t, filepath.Join(o.PluginDir, LockName), "version = 1\nrevision = 3\nrequires-python = \">=3.12\"\n\n[[package]]\nname = \"p\"\nversion = \"0.1.0\"\nsource = { virtual = \".\" }\n")

	ra := ensure(t, o, true)
	ensure(t, o, false)

	// 环境内放一个尚未导入的模块，再启动长期运行的旧进程：读到一行输入后才导入它。
	purelib, err := exec.Command(ra.Python, "-c", "import sysconfig; print(sysconfig.get_path('purelib'))").Output()
	if err != nil {
		t.Fatalf("旧环境不可运行: %v", err)
	}
	writeFile(t, filepath.Join(strings.TrimSpace(string(purelib)), "late_module.py"), "VALUE = 'late-ok'\n")
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	old := exec.CommandContext(ctx, ra.Python, "-c", "import sys\nprint('up', flush=True)\nsys.stdin.readline()\nimport late_module\nprint(late_module.VALUE, flush=True)")
	stdin, err := old.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := old.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = stdin.Close() // 关闭输入后进程自行结束，不留下转发程序派生的子进程
			_ = old.Wait()
		}
	}()
	lines := bufio.NewReader(stdout)
	if s, err := lines.ReadString('\n'); err != nil || strings.TrimSpace(s) != "up" {
		t.Fatalf("旧进程没有就绪: %q %v", s, err)
	}

	b := o
	b.PythonDir = copyApp("app-b")
	rb := ensure(t, b, true)
	if rb.EnvDir == ra.EnvDir {
		t.Fatal("旧环境的 Python 仍有效，不应复用它的目录")
	}
	if out, err := exec.Command(rb.Python, "-c", "print('ok')").CombinedOutput(); err != nil {
		t.Fatalf("新环境不可运行: %v\n%s", err, out)
	}
	if _, err := io.WriteString(stdin, "\n"); err != nil {
		t.Fatal(err)
	}
	s, err := lines.ReadString('\n')
	if err != nil || strings.TrimSpace(s) != "late-ok" {
		t.Fatalf("旧进程导入未加载过的模块失败: %q %v", s, err)
	}
	_ = stdin.Close()
	waited = true
	if err := old.Wait(); err != nil {
		t.Fatalf("旧进程异常退出: %v", err)
	}
	ensure(t, o, false)
	ensure(t, b, false)

	// 移动 a：旧环境的 Python 不存在了，原地重建并可运行。
	if err := os.Rename(filepath.Join(sb.Root, "app-a"), filepath.Join(sb.Root, "app-c")); err != nil {
		t.Fatal(err)
	}
	o.PythonDir = filepath.Join(sb.Root, "app-c", "python")
	rc := ensure(t, o, true)
	if rc.EnvDir != ra.EnvDir {
		t.Errorf("应原地重建: %s → %s", ra.EnvDir, rc.EnvDir)
	}
	if out, err := exec.Command(rc.Python, "-c", "print('ok')").CombinedOutput(); err != nil {
		t.Fatalf("重建后的环境不可运行: %v\n%s", err, out)
	}
	ensure(t, o, false)
}
