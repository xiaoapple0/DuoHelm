package pyenv

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// 真实 uv 测试需要“已经预热好的本地资源”，因为测试本身不得联网：
//
//	PYENV_TEST_UV_CACHE        一个已含 sim-echo 全部依赖（含 hatchling）的 uv 缓存目录（必填；未设置则跳过）
//	PYENV_TEST_UV_PYTHON_DIR   一个 uv 管理的 Python 安装目录（可选；未设置时用 PATH 上的 Python）
//
// 预热方式（联网，一次性）：UV_CACHE_DIR=<目录> UV_PROJECT_ENVIRONMENT=<临时目录> uv sync --frozen --no-dev --directory plugins/sim-echo。
// 测试把它们复制进沙箱后再用，从不读写宿主机真实的 uv 缓存。
const (
	realCacheEnv  = "PYENV_TEST_UV_CACHE"
	realPythonEnv = "PYENV_TEST_UV_PYTHON_DIR"
)

func TestRealUVSimEchoOfflineFromLocalCache(t *testing.T) {
	cacheSrc := os.Getenv(realCacheEnv)
	pythonSrc := os.Getenv(realPythonEnv)
	if cacheSrc == "" {
		t.Skipf("未设置 %s（需要已预热的本地 uv 缓存；测试不联网）", realCacheEnv)
	}
	uv, err := ResolveUV("", "", true)
	if err != nil {
		t.Skipf("PATH 上没有可用的 uv: %v", err)
	}
	pluginDir, err := filepath.Abs(filepath.Join("..", "..", "plugins", "sim-echo"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(pluginDir, LockName)); err != nil {
		t.Fatalf("找不到 sim-echo 插件: %v", err)
	}

	sb := testsandbox.New(t)
	o := Options{
		PluginDir: pluginDir,
		DataDir:   filepath.Join(sb.Root, "data"),
		UVBin:     uv.Path,
		Offline:   true,
		PythonDir: filepath.Join(sb.Root, "uv-python"),
		CacheDir:  filepath.Join(sb.Root, "uv-cache"),
		Timeout:   5 * time.Minute,
	}
	copyTree(t, o.CacheDir, cacheSrc)
	if pythonSrc != "" {
		copyTree(t, o.PythonDir, pythonSrc)
	}
	before := snapshotTree(t, pluginDir)

	res, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatalf("真实 uv 离线同步 sim-echo 失败: %v", err)
	}
	if !res.Synced || !strings.HasPrefix(filepath.Base(res.EnvDir), "cn.duohelm.sim.echo-") {
		t.Fatalf("结果不符: %+v", res)
	}
	if !strings.HasPrefix(res.EnvDir, o.DataDir) {
		t.Fatalf("环境必须在数据目录下: %s", res.EnvDir)
	}
	// 先断言 uv 没有写插件目录，再做导入检查（导入会让解释器往 editable 源码目录写 __pycache__，所以禁掉字节码写入）。
	if after := snapshotTree(t, pluginDir); after != before {
		t.Errorf("插件目录被写入（含 .venv）:\n前:\n%s\n后:\n%s", before, after)
	}
	if _, err := os.Stat(filepath.Join(pluginDir, ".venv")); err == nil {
		t.Error("插件目录下不应出现 .venv")
	}
	cmd := exec.Command(res.Python, "-c", "import duohelm_sim_echo, duohelm_sdk, grpc; print('ok')")
	cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("环境内导入失败: %v\n%s", err, out)
	}
	// 幂等。
	if r2, err := EnsureEnv(context.Background(), o); err != nil || r2.Synced {
		t.Fatalf("第二次应跳过: %+v %v", r2, err)
	}
}

// copyTree 把 src 复制到 dst：保留普通文件的权限位（uv 管理的 Python 依赖 bin/python* 的可执行位），
// 并复制符号链接（bin/python → python3.x、lib/libpython*.so 等）；特殊文件跳过。
// 链接目标必须是相对路径且解析后仍在 src 内，否则测试失败，避免把宿主机其他位置带进沙箱。
func copyTree(t *testing.T, dst, src string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if filepath.IsAbs(link) {
				return fmt.Errorf("符号链接 %s 指向绝对路径 %s，拒绝复制", p, link)
			}
			resolved := filepath.Join(filepath.Dir(p), link)
			if inside, err := filepath.Rel(src, resolved); err != nil || inside == ".." || strings.HasPrefix(inside, ".."+string(filepath.Separator)) {
				return fmt.Errorf("符号链接 %s 指向 %s，逃出了 %s", p, link, src)
			}
			return os.Symlink(link, target)
		case d.Type().IsRegular():
			fi, err := d.Info()
			if err != nil {
				return err
			}
			copyFile(t, target, p, fi.Mode().Perm())
		}
		return nil
	})
	if err != nil {
		t.Fatalf("复制 %s: %v", src, err)
	}
}

func TestCopyTreePreservesModeAndRelativeSymlinks(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(src, "bin", "python3.12"), "fake")
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(src, "bin", "python3.12"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("python3.12", filepath.Join(src, "bin", "python")); err != nil {
		t.Skipf("当前环境不能创建符号链接: %v", err)
	}
	dst := filepath.Join(t.TempDir(), "copy")
	copyTree(t, dst, src)
	fi, err := os.Stat(filepath.Join(dst, "bin", "python3.12"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm()&0o111 == 0 {
		t.Errorf("可执行位被丢弃: %v", fi.Mode())
	}
	if link, err := os.Readlink(filepath.Join(dst, "bin", "python")); err != nil || link != "python3.12" {
		t.Errorf("符号链接应原样复制: %q %v", link, err)
	}
}
