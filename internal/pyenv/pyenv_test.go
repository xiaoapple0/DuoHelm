package pyenv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

func lockHash(content string) string {
	s := sha256.Sum256([]byte(content))
	return hex.EncodeToString(s[:])
}

func baseOpts(t *testing.T, uvBin string) Options {
	t.Helper()
	return Options{PluginDir: newPluginDir(t), DataDir: filepath.Join(t.TempDir(), "data"), UVBin: uvBin}
}

func TestSyncArgs(t *testing.T) {
	cases := []struct {
		name string
		o    Options
		want []string
	}{
		{"在线", Options{PluginDir: "/p"}, []string{"sync", "--frozen", "--no-dev", "--directory", "/p"}},
		{"离线", Options{PluginDir: "/p", Offline: true}, []string{"sync", "--frozen", "--no-dev", "--directory", "/p", "--offline", "--no-index"}},
		{"离线加 wheel 目录", Options{PluginDir: "/p", Offline: true, WheelDir: "/w"},
			[]string{"sync", "--frozen", "--no-dev", "--directory", "/p", "--offline", "--no-index", "--find-links", "/w"}},
		{"在线加 wheel 目录", Options{PluginDir: "/p", WheelDir: "/w"},
			[]string{"sync", "--frozen", "--no-dev", "--directory", "/p", "--find-links", "/w"}},
	}
	for _, c := range cases {
		if got := syncArgs(c.o); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

func TestSyncEnvStripsInheritedAndIsolates(t *testing.T) {
	base := []string{
		"PATH=/bin", "KEEP_ME=1", "uv_index_url=evil", "UV_OFFLINE=0", "Pip_Index_Url=evil", "VIRTUAL_ENV=/host/venv",
		"PYTHONPATH=/host", "PYTHONHOME=/host", "UV_PROJECT_ENVIRONMENT=/host/env", "=C:=C:\\x",
	}
	o := Options{PythonDir: "/py", CacheDir: "/cache", Offline: true}
	got := syncEnv(base, o, "/env")
	m := map[string]string{}
	for _, kv := range got {
		k, v, _ := strings.Cut(kv, "=")
		if _, dup := m[k]; dup && k != "" {
			t.Errorf("环境变量 %s 重复出现", k)
		}
		m[k] = v
	}
	for _, bad := range []string{"uv_index_url", "UV_OFFLINE", "Pip_Index_Url", "VIRTUAL_ENV", "PYTHONPATH", "PYTHONHOME"} {
		if _, ok := m[bad]; ok {
			t.Errorf("继承来的 %s 必须被剔除", bad)
		}
	}
	want := map[string]string{
		"PATH": "/bin", "KEEP_ME": "1", "UV_PROJECT_ENVIRONMENT": "/env", "UV_PYTHON_INSTALL_DIR": "/py",
		"UV_CACHE_DIR": "/cache", "UV_PYTHON_DOWNLOADS": "never", "UV_NO_PROGRESS": "1", "UV_NO_CONFIG": "1",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %q，期望 %q", k, m[k], v)
		}
	}
	if _, ok := m[""]; !ok {
		t.Error("Windows 内部变量（空名）应原样保留")
	}
	// 在线模式不设 UV_PYTHON_DOWNLOADS，但同样禁止读取宿主机的 uv.toml。
	online := syncEnv(base, Options{PythonDir: "/py", CacheDir: "/c"}, "/env")
	for _, kv := range online {
		if strings.HasPrefix(kv, "UV_PYTHON_DOWNLOADS=") {
			t.Errorf("在线模式不应设置 %s", kv)
		}
	}
	if !slices.Contains(online, "UV_NO_CONFIG=1") {
		t.Errorf("在线模式也必须设置 UV_NO_CONFIG=1: %v", online)
	}
}

func TestEnsureEnvFirstSyncAndIdempotent(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	// 宿主 shell 里可能有的 UV_* / VIRTUAL_ENV 必须到不了 uv，而 KEEP_ME 这类无关变量要保留。
	t.Setenv("UV_INDEX_URL", "http://evil.invalid/simple")
	t.Setenv("VIRTUAL_ENV", filepath.Join(t.TempDir(), "host-venv"))
	t.Setenv("KEEP_ME", "1")
	o := baseOpts(t, uv)
	before := snapshotTree(t, o.PluginDir)

	res, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatalf("EnsureEnv: %v", err)
	}
	wantSHA := lockHash(validLock)
	wantDir := filepath.Join(o.DataDir, "venvs", "cn.duohelm.sim.echo-"+wantSHA[:12])
	if !res.Synced || res.PluginID != "cn.duohelm.sim.echo" || res.LockSHA256 != wantSHA || res.EnvDir != wantDir || res.Python != PythonPath(wantDir) {
		t.Fatalf("结果不符: %+v（期望 EnvDir=%s sha=%s）", res, wantDir, wantSHA)
	}
	recs := readRecords(t, record)
	if len(recs) != 1 {
		t.Fatalf("应调用 uv 一次，实际 %d 次", len(recs))
	}
	wantArgs := []string{"sync", "--frozen", "--no-dev", "--directory", o.PluginDir}
	if !reflect.DeepEqual(recs[0].Args, wantArgs) {
		t.Errorf("参数 %v，期望 %v", recs[0].Args, wantArgs)
	}
	env := recs[0].Env
	if env["UV_PROJECT_ENVIRONMENT"] != wantDir ||
		env["UV_PYTHON_INSTALL_DIR"] != filepath.Join(o.DataDir, "python") ||
		env["UV_CACHE_DIR"] != filepath.Join(o.DataDir, "uv-cache") ||
		env["UV_NO_CONFIG"] != "1" ||
		env["KEEP_ME"] != "1" {
		t.Errorf("环境变量不符: %v", env)
	}
	for _, leaked := range []string{"UV_INDEX_URL", "VIRTUAL_ENV", "UV_PYTHON_DOWNLOADS"} {
		if v, ok := env[leaked]; ok {
			t.Errorf("在线模式下 %s=%q 不应到达 uv", leaked, v)
		}
	}
	if mb, err := os.ReadFile(filepath.Join(wantDir, MarkerName)); err != nil || strings.TrimSpace(string(mb)) != wantSHA {
		t.Errorf("标记 = %q, %v，期望 %s", mb, err, wantSHA)
	}
	if after := snapshotTree(t, o.PluginDir); after != before {
		t.Errorf("插件目录被写入:\n前:\n%s\n后:\n%s", before, after)
	}
	if left, _ := filepath.Glob(filepath.Join(wantDir, ".duohelm-lock-*.tmp")); len(left) != 0 {
		t.Errorf("残留临时标记文件: %v", left)
	}

	// 幂等：第二次不再调用 uv。
	res2, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatalf("第二次 EnsureEnv: %v", err)
	}
	if res2.Synced || res2.EnvDir != res.EnvDir {
		t.Fatalf("第二次应跳过: %+v", res2)
	}
	if n := len(readRecords(t, record)); n != 1 {
		t.Fatalf("幂等跳过后 uv 被调用了 %d 次", n)
	}
}

func TestEnsureEnvOfflineArgsAndDirs(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	o.Offline = true
	o.WheelDir = t.TempDir()
	o.PythonDir = filepath.Join(t.TempDir(), "py")
	o.CacheDir = filepath.Join(t.TempDir(), "cache")
	if _, err := EnsureEnv(context.Background(), o); err != nil {
		t.Fatalf("EnsureEnv: %v", err)
	}
	recs := readRecords(t, record)
	if len(recs) != 1 {
		t.Fatalf("uv 调用 %d 次", len(recs))
	}
	want := []string{"sync", "--frozen", "--no-dev", "--directory", o.PluginDir, "--offline", "--no-index", "--find-links", o.WheelDir}
	if !reflect.DeepEqual(recs[0].Args, want) {
		t.Errorf("离线参数 %v，期望 %v", recs[0].Args, want)
	}
	e := recs[0].Env
	if e["UV_PYTHON_INSTALL_DIR"] != o.PythonDir || e["UV_CACHE_DIR"] != o.CacheDir || e["UV_PYTHON_DOWNLOADS"] != "never" {
		t.Errorf("离线环境变量不符: %v", e)
	}
	for _, d := range []string{o.PythonDir, o.CacheDir} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("隔离目录 %s 应已创建: %v", d, err)
		}
	}
}

func TestEnsureEnvWheelDirMustBeDir(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	o.WheelDir = filepath.Join(t.TempDir(), "missing")
	if _, err := EnsureEnv(context.Background(), o); err == nil {
		t.Fatal("WheelDir 不存在应失败")
	}
	f := filepath.Join(t.TempDir(), "file")
	writeFile(t, f, "x")
	o.WheelDir = f
	if _, err := EnsureEnv(context.Background(), o); err == nil {
		t.Fatal("WheelDir 是文件应失败")
	}
	if n := len(readRecords(t, record)); n != 0 {
		t.Fatalf("参数非法时不应启动 uv，实际 %d 次", n)
	}
}

func TestEnsureEnvLockChangeResyncs(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	r1, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	newLock := validLock + "# v2\n"
	writeFile(t, filepath.Join(o.PluginDir, LockName), newLock)
	r2, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !r2.Synced || r2.EnvDir == r1.EnvDir || r2.LockSHA256 != lockHash(newLock) {
		t.Fatalf("锁文件变化应重新同步到新目录: r1=%+v r2=%+v", r1, r2)
	}
	if n := len(readRecords(t, record)); n != 2 {
		t.Fatalf("uv 调用 %d 次，期望 2", n)
	}
	// 旧环境保持不动（本包不自动清理）。
	if !markerReady(r1.EnvDir, r1.LockSHA256) {
		t.Error("旧环境不应被破坏")
	}
}

func TestEnsureEnvUnknownStateResyncs(t *testing.T) {
	cases := []struct {
		name   string
		damage func(t *testing.T, r Result)
	}{
		{"标记缺失", func(t *testing.T, r Result) { mustRemove(t, filepath.Join(r.EnvDir, MarkerName)) }},
		{"标记内容不符", func(t *testing.T, r Result) {
			writeFile(t, filepath.Join(r.EnvDir, MarkerName), strings.Repeat("0", 64))
		}},
		{"标记为空", func(t *testing.T, r Result) { writeFile(t, filepath.Join(r.EnvDir, MarkerName), "") }},
		{"标记是目录", func(t *testing.T, r Result) {
			p := filepath.Join(r.EnvDir, MarkerName)
			mustRemove(t, p)
			if err := os.Mkdir(p, 0o755); err != nil {
				t.Fatal(err)
			}
		}},
		{"标记是非空目录", func(t *testing.T, r Result) {
			p := filepath.Join(r.EnvDir, MarkerName)
			mustRemove(t, p)
			if err := os.Mkdir(p, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(p, "child"), "x")
		}},
		{"解释器缺失", func(t *testing.T, r Result) { mustRemove(t, r.Python) }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testsandbox.New(t)
			uv, record := useFakeUV(t, "ok")
			o := baseOpts(t, uv)
			r, err := EnsureEnv(context.Background(), o)
			if err != nil {
				t.Fatal(err)
			}
			c.damage(t, r)
			r2, err := EnsureEnv(context.Background(), o)
			if err != nil {
				t.Fatalf("重新同步失败: %v", err)
			}
			if !r2.Synced || len(readRecords(t, record)) != 2 {
				t.Fatalf("状态未知必须重新同步而不是跳过: %+v", r2)
			}
			if !markerReady(r2.EnvDir, r2.LockSHA256) {
				t.Fatal("重新同步后应就绪")
			}
		})
	}
}

func mustRemove(t *testing.T, p string) {
	t.Helper()
	if err := os.RemoveAll(p); err != nil {
		t.Fatal(err)
	}
}

func TestEnsureEnvRejectsBadPluginDir(t *testing.T) {
	symlinkTo := func(t *testing.T, link, target string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Skipf("当前环境不能创建符号链接（Windows 需要开发者模式或管理员）: %v", err)
		}
	}
	cases := []struct {
		name   string
		damage func(t *testing.T, dir string)
		want   string
	}{
		{"缺 duohelm.toml", func(t *testing.T, d string) { mustRemove(t, filepath.Join(d, ManifestName)) }, "不存在"},
		{"缺 pyproject.toml", func(t *testing.T, d string) { mustRemove(t, filepath.Join(d, PyprojectName)) }, "不存在"},
		{"缺 uv.lock", func(t *testing.T, d string) { mustRemove(t, filepath.Join(d, LockName)) }, "不存在"},
		{"uv.lock 是目录", func(t *testing.T, d string) {
			mustRemove(t, filepath.Join(d, LockName))
			if err := os.Mkdir(filepath.Join(d, LockName), 0o755); err != nil {
				t.Fatal(err)
			}
		}, "不是普通文件"},
		{"uv.lock 为空", func(t *testing.T, d string) { writeFile(t, filepath.Join(d, LockName), " \n") }, "内容为空"},
		{"duohelm.toml 超限", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), validManifest+"#"+strings.Repeat("x", maxManifestSize))
		}, "上限"},
		{"duohelm.toml 无法解析", func(t *testing.T, d string) { writeFile(t, filepath.Join(d, ManifestName), "[plugin\n") }, "解析"},
		{"pyproject.toml 无法解析", func(t *testing.T, d string) { writeFile(t, filepath.Join(d, PyprojectName), "a = = 1\n") }, "解析"},
		{"缺 plugin.id", func(t *testing.T, d string) { writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nname = \"x\"\n") }, "plugin.id"},
		{"plugin.id 含路径分隔符", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"a/b\"\n")
		}, "plugin.id"},
		{"plugin.id 以点开头", func(t *testing.T, d string) { writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"..\"\n") }, "plugin.id"},
		{"plugin.id 过长", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"a."+strings.Repeat("a", maxIDLen)+"\"\n")
		}, "plugin.id"},
		// 与 manifest.ValidatePluginID 同一口径：反向域名，小写字母数字（段内可含连字符），至少两段。
		{"plugin.id 含大写", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"Cn.duohelm.sim\"\n")
		}, "plugin.id"},
		{"plugin.id 只有单段", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"echo\"\n")
		}, "plugin.id"},
		{"plugin.id 含下划线", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"cn.duohelm.sim_echo\"\n")
		}, "plugin.id"},
		{"plugin.id 含连续点", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"cn..duohelm\"\n")
		}, "plugin.id"},
		{"plugin.id 以点结尾", func(t *testing.T, d string) {
			writeFile(t, filepath.Join(d, ManifestName), "[plugin]\nid = \"cn.duohelm.\"\n")
		}, "plugin.id"},
		{"uv.lock 是符号链接", func(t *testing.T, d string) {
			outside := filepath.Join(t.TempDir(), "outside.lock")
			writeFile(t, outside, validLock)
			mustRemove(t, filepath.Join(d, LockName))
			symlinkTo(t, filepath.Join(d, LockName), outside)
		}, "符号链接"},
		{"duohelm.toml 是符号链接", func(t *testing.T, d string) {
			outside := filepath.Join(t.TempDir(), "outside.toml")
			writeFile(t, outside, validManifest)
			mustRemove(t, filepath.Join(d, ManifestName))
			symlinkTo(t, filepath.Join(d, ManifestName), outside)
		}, "符号链接"},
		{"pyproject.toml 是符号链接", func(t *testing.T, d string) {
			outside := filepath.Join(t.TempDir(), "outside.toml")
			writeFile(t, outside, validPyproject)
			mustRemove(t, filepath.Join(d, PyprojectName))
			symlinkTo(t, filepath.Join(d, PyprojectName), outside)
		}, "符号链接"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			testsandbox.New(t)
			uv, record := useFakeUV(t, "ok")
			o := baseOpts(t, uv)
			c.damage(t, o.PluginDir)
			_, err := EnsureEnv(context.Background(), o)
			if !errors.Is(err, ErrInvalidPlugin) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("应返回含 %q 的 ErrInvalidPlugin，得到 %v", c.want, err)
			}
			if n := len(readRecords(t, record)); n != 0 {
				t.Fatalf("前置校验失败时不应启动 uv，实际 %d 次", n)
			}
			if _, statErr := os.Stat(filepath.Join(o.DataDir, "venvs")); statErr == nil {
				t.Error("前置校验失败时不应创建环境目录")
			}
		})
	}
}

func TestEnsureEnvSymlinkedPluginDirIsFine(t *testing.T) {
	// 插件目录本身经符号链接访问是允许的（例如 macOS 的 /var → /private/var）：只有目录内的三个文件不得是链接。
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(o.PluginDir, link); err != nil {
		t.Skipf("当前环境不能创建符号链接: %v", err)
	}
	o.PluginDir = link
	if _, err := EnsureEnv(context.Background(), o); err != nil {
		t.Fatalf("经链接访问的插件目录应可用: %v", err)
	}
}

func TestEnsureEnvSyncFailureCleansUp(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "fail")
	o := baseOpts(t, uv)
	_, err := EnsureEnv(context.Background(), o)
	if !errors.Is(err, ErrSync) || !strings.Contains(err.Error(), "fake failure marker") {
		t.Fatalf("应返回带 uv 输出的 ErrSync，得到 %v", err)
	}
	envDir := filepath.Join(o.DataDir, "venvs", EnvDirName("cn.duohelm.sim.echo", lockHash(validLock)))
	if _, statErr := os.Stat(envDir); !os.IsNotExist(statErr) {
		t.Fatalf("失败后环境目录应被删除: %v", statErr)
	}
	if n := len(readRecords(t, record)); n != 1 {
		t.Fatalf("uv 调用 %d 次", n)
	}
	// 失败不留后患：换成功模式后可正常建环境。
	t.Setenv(modeEnv, "ok")
	if r, err := EnsureEnv(context.Background(), o); err != nil || !r.Synced {
		t.Fatalf("失败之后应能重新同步: %+v %v", r, err)
	}
}

func TestEnsureEnvFailedResyncRemovesStaleMarker(t *testing.T) {
	// 已就绪的环境被判定为需要重同步（这里是解释器丢失）而同步又失败：不得留下仍写着旧哈希的标记。
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	r, err := EnsureEnv(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	mustRemove(t, r.Python)
	t.Setenv(modeEnv, "fail")
	if _, err := EnsureEnv(context.Background(), o); !errors.Is(err, ErrSync) {
		t.Fatalf("期望 ErrSync，得到 %v", err)
	}
	if _, statErr := os.Stat(r.EnvDir); !os.IsNotExist(statErr) {
		t.Fatalf("失败后环境目录应被删除: %v", statErr)
	}
}

func TestEnsureEnvMissingInterpreterAfterSuccessIsFailure(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "nopython")
	o := baseOpts(t, uv)
	_, err := EnsureEnv(context.Background(), o)
	if !errors.Is(err, ErrSync) || !strings.Contains(err.Error(), "解释器") {
		t.Fatalf("uv 成功但没有解释器应失败: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(o.DataDir, "venvs", EnvDirName("cn.duohelm.sim.echo", lockHash(validLock)))); !os.IsNotExist(statErr) {
		t.Fatal("失败后环境目录应被删除")
	}
}

func TestEnsureEnvLockChangedDuringSyncFails(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "mutatelock")
	o := baseOpts(t, uv)
	_, err := EnsureEnv(context.Background(), o)
	if !errors.Is(err, ErrSync) || !strings.Contains(err.Error(), "uv.lock 在同步期间发生变化") {
		t.Fatalf("同步期间锁文件变化应失败: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(o.DataDir, "venvs", EnvDirName("cn.duohelm.sim.echo", lockHash(validLock)))); !os.IsNotExist(statErr) {
		t.Fatal("失败后环境目录应被删除")
	}
}

func TestEnsureEnvTimeout(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "hang")
	o := baseOpts(t, uv)
	o.Timeout = 500 * time.Millisecond
	start := time.Now()
	_, err := EnsureEnv(context.Background(), o)
	if !errors.Is(err, ErrSync) || !strings.Contains(err.Error(), "超过") {
		t.Fatalf("应因超时返回 ErrSync: %v", err)
	}
	if d := time.Since(start); d > 30*time.Second {
		t.Fatalf("超时后应尽快返回，耗时 %v", d)
	}
	if _, statErr := os.Stat(filepath.Join(o.DataDir, "venvs", EnvDirName("cn.duohelm.sim.echo", lockHash(validLock)))); !os.IsNotExist(statErr) {
		t.Fatal("超时后环境目录应被删除")
	}
}

func TestEnsureEnvContextCancel(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "hang")
	o := baseOpts(t, uv)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(500*time.Millisecond, cancel)
	_, err := EnsureEnv(ctx, o)
	if !errors.Is(err, context.Canceled) || errors.Is(err, ErrSync) {
		t.Fatalf("取消应返回 context.Canceled（不是同步失败）: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(o.DataDir, "venvs", EnvDirName("cn.duohelm.sim.echo", lockHash(validLock)))); !os.IsNotExist(statErr) {
		t.Fatal("取消后环境目录应被删除")
	}
	// 取消发生在启动前同样不启动 uv。
	_, record := useFakeUV(t, "ok")
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if _, err := EnsureEnv(ctx2, o); !errors.Is(err, context.Canceled) {
		t.Fatalf("启动前已取消: %v", err)
	}
	if n := len(readRecords(t, record)); n != 0 {
		t.Fatalf("启动前已取消不应调用 uv，实际 %d 次", n)
	}
}

func TestEnsureEnvStartFailure(t *testing.T) {
	testsandbox.New(t)
	o := baseOpts(t, filepath.Join(t.TempDir(), "no-such-uv"))
	_, err := EnsureEnv(context.Background(), o)
	if !errors.Is(err, ErrSync) {
		t.Fatalf("uv 无法启动应返回 ErrSync: %v", err)
	}
}

func TestEnsureEnvConcurrentSingleSync(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	var wg sync.WaitGroup
	results := make([]Result, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], errs[i] = EnsureEnv(context.Background(), o)
		}()
	}
	wg.Wait()
	synced := 0
	for i := range results {
		if errs[i] != nil {
			t.Fatalf("并发调用 %d: %v", i, errs[i])
		}
		if results[i].Synced {
			synced++
		}
	}
	if synced != 1 || len(readRecords(t, record)) != 1 {
		t.Fatalf("同一环境并发准备只应同步一次：Synced=%d，uv 调用 %d 次", synced, len(readRecords(t, record)))
	}
}

func TestEnsureEnvRequiredOptions(t *testing.T) {
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	full := baseOpts(t, uv)
	for name, mut := range map[string]func(*Options){
		"PluginDir": func(o *Options) { o.PluginDir = "" },
		"DataDir":   func(o *Options) { o.DataDir = " " },
		"UVBin":     func(o *Options) { o.UVBin = "" },
	} {
		o := full
		mut(&o)
		if _, err := EnsureEnv(context.Background(), o); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("缺 %s 应报错并点名，得到 %v", name, err)
		}
	}
	//nolint:staticcheck // 故意传 nil 验证防御
	if _, err := EnsureEnv(nil, full); err == nil {
		t.Error("nil ctx 应报错")
	}
}

func TestPythonPath(t *testing.T) {
	if got, want := pythonPath("/e", "windows"), filepath.Join("/e", "Scripts", "python.exe"); got != want {
		t.Errorf("windows: %s want %s", got, want)
	}
	if got, want := pythonPath("/e", "linux"), filepath.Join("/e", "bin", "python"); got != want {
		t.Errorf("linux: %s want %s", got, want)
	}
	if PythonPath("/e") != pythonPath("/e", runtime.GOOS) {
		t.Error("PythonPath 应与当前平台一致")
	}
}

func TestMarkerReadyRequiresRegularInterpreterAndMarker(t *testing.T) {
	envDir := t.TempDir()
	sha := lockHash(validLock)
	if markerReady(envDir, sha) {
		t.Fatal("空目录不应就绪")
	}
	writeFile(t, filepath.Join(envDir, MarkerName), sha+"\n")
	if markerReady(envDir, sha) {
		t.Fatal("只有标记没有解释器不应就绪")
	}
	py := PythonPath(envDir)
	if err := os.MkdirAll(py, 0o755); err != nil { // 解释器路径是目录
		t.Fatal(err)
	}
	if markerReady(envDir, sha) {
		t.Fatal("解释器路径是目录不应就绪")
	}
	mustRemove(t, py)
	writeFile(t, py, "fake")
	if !markerReady(envDir, sha) {
		t.Fatal("标记与解释器都合法应就绪")
	}
	if markerReady(envDir, lockHash("other")) {
		t.Fatal("哈希不一致不应就绪")
	}
}

func TestEnsureEnvAcceptsUTF8BOM(t *testing.T) {
	// manifest.Load 会剥掉 UTF-8 BOM；Windows 编辑器保存的清单与 pyproject 在这里也必须通过（同一口径）。
	testsandbox.New(t)
	uv, _ := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	writeFile(t, filepath.Join(o.PluginDir, ManifestName), "\xef\xbb\xbf"+validManifest)
	writeFile(t, filepath.Join(o.PluginDir, PyprojectName), "\xef\xbb\xbf"+validPyproject)
	res, err := EnsureEnv(context.Background(), o)
	if err != nil || res.PluginID != "cn.duohelm.sim.echo" {
		t.Fatalf("带 BOM 的清单应通过: %+v %v", res, err)
	}
}

func TestEnvDirNameShortHashDoesNotPanic(t *testing.T) {
	if got := EnvDirName("a.b", "abc"); got != "a.b-abc" {
		t.Errorf("短哈希应原样拼接而不是 panic: %q", got)
	}
	if got, want := EnvDirName("a.b", lockHash(validLock)), "a.b-"+lockHash(validLock)[:HashPrefixLen]; got != want {
		t.Errorf("完整哈希应取前 %d 位: %q", HashPrefixLen, got)
	}
}

// 随包内置的受管 Python（Issue #87 门禁 PY_RUNTIME）：PythonDir 里的受管 Python 是唯一来源——不用系统 Python、不下载，
// 即使在线模式也一样；未启用时在线模式不设这两个变量（保持原行为）。
func TestSyncEnvManagedPythonOnly(t *testing.T) {
	env := func(o Options) map[string]string {
		m := map[string]string{}
		for _, kv := range syncEnv([]string{"UV_PYTHON_PREFERENCE=system", "UV_PYTHON_DOWNLOADS=automatic"}, o, "/env") {
			k, v, _ := strings.Cut(kv, "=")
			m[k] = v
		}
		return m
	}
	got := env(Options{PythonDir: "/bundled", CacheDir: "/c", ManagedPythonOnly: true}) // 在线 + 内置
	if got["UV_PYTHON_PREFERENCE"] != "only-managed" || got["UV_PYTHON_DOWNLOADS"] != "never" || got["UV_PYTHON_INSTALL_DIR"] != "/bundled" {
		t.Errorf("内置 Python 必须只用受管版本且不下载: %v", got)
	}
	plain := env(Options{PythonDir: "/py", CacheDir: "/c"})
	if v, ok := plain["UV_PYTHON_PREFERENCE"]; ok {
		t.Errorf("未启用内置 Python 时不得设置 UV_PYTHON_PREFERENCE（继承来的值也必须被剔除）: %q", v)
	}
	if v, ok := plain["UV_PYTHON_DOWNLOADS"]; ok {
		t.Errorf("在线且未启用内置 Python 时不得设置 UV_PYTHON_DOWNLOADS: %q", v)
	}
}

func TestEnsureEnvManagedPythonRequiresExistingPythonDir(t *testing.T) {
	testsandbox.New(t)
	uv, record := useFakeUV(t, "ok")
	o := baseOpts(t, uv)
	o.ManagedPythonOnly = true
	if _, err := EnsureEnv(context.Background(), o); err == nil || !strings.Contains(err.Error(), "PythonDir") {
		t.Fatalf("ManagedPythonOnly 缺 PythonDir 应失败并指明 PythonDir: %v", err)
	}
	o.PythonDir = filepath.Join(t.TempDir(), "missing")
	if _, err := EnsureEnv(context.Background(), o); err == nil || !strings.Contains(err.Error(), "PythonDir") {
		t.Fatalf("PythonDir 不存在应失败: %v", err)
	}
	f := filepath.Join(t.TempDir(), "file")
	writeFile(t, f, "x")
	o.PythonDir = f
	if _, err := EnsureEnv(context.Background(), o); err == nil {
		t.Fatal("PythonDir 是文件应失败")
	}
	if n := len(readRecords(t, record)); n != 0 {
		t.Errorf("参数无效时不得启动 uv，实际 %d 次", n)
	}
	o.PythonDir = t.TempDir()
	if _, err := EnsureEnv(context.Background(), o); err != nil {
		t.Fatalf("PythonDir 存在时应成功: %v", err)
	}
	if e := readRecords(t, record)[0].Env; e["UV_PYTHON_PREFERENCE"] != "only-managed" || e["UV_PYTHON_INSTALL_DIR"] != o.PythonDir {
		t.Errorf("uv 收到的环境不符: %v", e)
	}
}
