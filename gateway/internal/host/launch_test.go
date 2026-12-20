package host

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 网关宿主拉起插件的子进程环境必须强制 PYTHONDONTWRITEBYTECODE=1（Issue #151 U0），与内核 supervisor 同口径：
// 安装目录只读、macOS .app 签名封印不被运行期写入破坏。宿主环境里已有的同名变量不得覆盖它。
func TestDefaultCommandBuilderDisablesBytecodeCache(t *testing.T) {
	t.Setenv("PYTHONDONTWRITEBYTECODE", "0")
	dir := t.TempDir()
	py := venvPython(dir, runtime.GOOS)
	if err := os.MkdirAll(filepath.Dir(py), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(py, []byte("stub"), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd, err := defaultCommandBuilder(LaunchSpec{PluginDir: dir, Manifest: &Manifest{Entrypoint: "duohelm_sim_echo"}})
	if err != nil {
		t.Fatal(err)
	}
	has := map[string]bool{}
	for _, kv := range cmd.Env {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "PYTHONDONTWRITEBYTECODE") && v != "1" {
			t.Errorf("子进程环境含非 1 的 %q", kv)
		}
		has[kv] = true
	}
	for _, want := range []string{"PYTHONDONTWRITEBYTECODE=1", "PYTHONUNBUFFERED=1", "PYTHONUTF8=1"} {
		if !has[want] {
			t.Errorf("子进程环境缺少 %q", want)
		}
	}
}
