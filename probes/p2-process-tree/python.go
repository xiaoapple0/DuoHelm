package main

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed plugin_stub.py
var pluginStub string

// pythonEnv 是场景 5 需要的环境：一个 uv 管理的项目目录（含 .venv）与固定的 uv 环境变量。
type pythonEnv struct {
	uv, projDir, venvPython, script string
	env                             []string
	versions                        string
}

// preparePython 在 root 下建一个无依赖的 uv 项目与 .venv。全程离线（UV_PYTHON_DOWNLOADS=never，--offline），
// uv 缓存放在 root 内，不读写用户目录。basePython 为空时让 uv 自选已安装的解释器。
func preparePython(root, uv, basePython string) (*pythonEnv, error) {
	uvPath, err := exec.LookPath(uv)
	if err != nil {
		return nil, fmt.Errorf("找不到 uv（%q）：%w", uv, err)
	}
	proj := filepath.Join(root, "pyproj")
	if err := os.MkdirAll(proj, 0o755); err != nil {
		return nil, err
	}
	pyproject := "[project]\nname = \"p2-stub\"\nversion = \"0.0.0\"\nrequires-python = \">=3.10\"\ndependencies = []\n"
	if err := os.WriteFile(filepath.Join(proj, "pyproject.toml"), []byte(pyproject), 0o644); err != nil {
		return nil, err
	}
	script := filepath.Join(proj, "plugin_stub.py")
	if err := os.WriteFile(script, []byte(pluginStub), 0o644); err != nil {
		return nil, err
	}
	e := &pythonEnv{uv: uvPath, projDir: proj, script: script}
	e.env = []string{
		"UV_CACHE_DIR=" + filepath.Join(root, "uv-cache"),
		"UV_PYTHON_DOWNLOADS=never",
		"UV_NO_PROGRESS=1",
		"UV_NO_CONFIG=1", // 不读宿主机的 uv.toml / pyproject 里的 [tool.uv]，保持离线探针可重复
		"UV_PROJECT_ENVIRONMENT=" + filepath.Join(proj, ".venv"),
	}
	args := []string{"venv", "--offline", filepath.Join(proj, ".venv")}
	if basePython != "" {
		args = append(args, "--python", basePython)
	}
	if out, err := runWithEnv(proj, e.env, uvPath, args...); err != nil {
		return nil, fmt.Errorf("uv venv 失败：%v\n%s", err, out)
	}
	if runtime.GOOS == "windows" {
		e.venvPython = filepath.Join(proj, ".venv", "Scripts", "python.exe")
	} else {
		e.venvPython = filepath.Join(proj, ".venv", "bin", "python")
	}
	out, err := runWithEnv(proj, e.env, e.venvPython, "-c", "import sys; print(sys.version.split()[0], sys.base_prefix)")
	if err != nil {
		return nil, fmt.Errorf(".venv 里的 python 无法运行：%v\n%s", err, out)
	}
	uvv, _ := runWithEnv(proj, e.env, uvPath, "--version")
	e.versions = fmt.Sprintf("uv=%s python=%s", strings.TrimSpace(uvv), strings.TrimSpace(out))
	// 冒烟：uv run 必须能离线、不同步地启动 .venv 里的解释器。
	if out, err := runWithEnv(proj, e.env, uvPath, "run", "--offline", "--no-sync", "python", "-c", "print('ok')"); err != nil {
		return nil, fmt.Errorf("uv run 冒烟失败：%v\n%s", err, out)
	}
	return e, nil
}

func runWithEnv(dir string, env []string, name string, args ...string) (string, error) {
	// CommandContext 在超时时由 os/exec 自己终止进程并回收：没有跨协程读取 c.Process，也就没有数据竞态与 nil 解引用。
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.WaitDelay = 5 * time.Second // 超时杀掉 uv/python 后，即使有后代还握着输出管道，CombinedOutput 也不会无限等下去
	c.Dir = dir
	c.Env = append(os.Environ(), env...)
	out, err := c.CombinedOutput()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return string(out), fmt.Errorf("超时")
	}
	return string(out), err
}

// pythonCases 比较两种启动方式：直接启动 .venv 内的 python，与 `uv run` 包装进程。
func pythonCases(goos string, e *pythonEnv) []testCase {
	launchers := []struct {
		name string
		argv []string
	}{
		{"direct", []string{e.venvPython, e.script}},
		{"uvrun", []string{e.uv, "run", "--offline", "--no-sync", "python", e.script}},
	}
	rec := recommended(goos)
	pyAll := []string{} // 期望零残留
	var cs []testCase
	for _, l := range launchers {
		base := testCase{scenario: 5, plugin: l.argv, pluginDir: e.projDir, env: e.env}
		with := func(id, title, mech, act string, mut func(*testCase)) {
			tc := base
			tc.id, tc.title, tc.mech, tc.act = "S5-"+l.name+"-"+id+"/"+mech, l.name+"："+title, mech, act
			tc.wantAlive = pyAll
			if mut != nil {
				mut(&tc)
			}
			cs = append(cs, tc)
		}
		with("graceful", "正常停用（Shutdown 消息 → 整树强杀）", rec, actGraceful, func(tc *testCase) {
			tc.checks = []check{{file: "plugin.graceful", contains: "shutdown"}}
		})
		with("sigkill", "父进程被强杀后的整树清理", rec, actWait, func(tc *testCase) { tc.kill = "kernel" })
		with("sigkill", "对照：无机制时父进程被强杀后的残留", mechNone, actWait, func(tc *testCase) {
			tc.kill = "kernel"
			tc.info = true
		})
		with("direct-term", "只向直接子进程发礼貌终止信号后，脚本是否收到、各层是否还在", rec, actDirectTerm, func(tc *testCase) {
			tc.info = true
			tc.kill = "kernel"
			if goos == "windows" {
				tc.extra = []string{extraCtrlBreak}
			}
		})
		with("direct-kill", "只强杀直接子进程后，各层是否还在", rec, actDirectKill, func(tc *testCase) {
			tc.info = true
			tc.kill = "kernel"
		})
	}
	return cs
}
