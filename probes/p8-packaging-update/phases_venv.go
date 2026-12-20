package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const pluginName = "sim-echo"

// runVenv 是阶段二：随附 uv 与内置 Python 为 sim-echo 建 .venv，并由 daemon 启动到 active。
func (p *probe) runVenv(ctx context.Context) {
	p.checkLockRelocatable()
	p.rawUV(ctx)

	// 把插件、wheels 与内置 Python 设成只读（POSIX）：安装目录通常不可写，环境准备不得往里写任何东西。
	dirs := []string{p.inst.plugins(), p.inst.wheels(), p.inst.python()}
	before := map[string]map[string]int64{}
	for _, d := range dirs {
		s, err := treeSnapshot(d)
		if err != nil {
			p.rep.add("venv.readonly", "安装目录里的插件 / wheels / python 在环境准备前后没有变化", fail, "取快照失败："+err.Error())
			return
		}
		before[d] = s
	}
	roApplied := false
	for _, d := range dirs {
		ok, err := setTreeWritable(d, false)
		if err != nil {
			p.rep.add("venv.readonly", "安装目录里的插件 / wheels / python 在环境准备前后没有变化", fail, "设为只读失败："+err.Error())
			return
		}
		roApplied = ok
		p.rwDirs = append(p.rwDirs, d)
	}

	p.daemonVenv(ctx, "offline", true, true, true)
	p.daemonVenv(ctx, "normal", false, true, true)
	p.daemonVenv(ctx, "normal-nowheels", false, false, false)

	var diffs, pycs []snapDiff
	var errs []string
	for _, d := range dirs {
		after, err := treeSnapshot(d)
		if err != nil {
			errs = append(errs, "取快照失败："+err.Error())
			continue
		}
		for _, x := range diffSnapshots(before[d], after) {
			x.Path = filepath.Base(d) + "/" + x.Path
			if isBytecodeCache(x.Path) {
				pycs = append(pycs, x)
			} else {
				diffs = append(diffs, x)
			}
		}
	}
	how := "目录已设为只读，"
	if !roApplied {
		how = "（Windows 不设只读，只比对前后快照）"
	}
	if os.Geteuid() == 0 && roApplied {
		how = "目录已设为只读，但当前是 root，只读限制对 root 不生效，所以只比对前后快照；"
	}
	if len(diffs) > 0 || len(errs) > 0 {
		p.rep.add("venv.readonly", "环境准备与插件运行不改动安装目录里的插件 / wheels / python（字节码缓存除外）", fail, how+strings.Join(append(errs, joinDiffs(diffs)), "；"))
	} else {
		p.rep.add("venv.readonly", "环境准备与插件运行不改动安装目录里的插件 / wheels / python（字节码缓存除外）", pass, how+"三次 daemon 启动（离线、常规、常规无 wheels）之后快照一致")
	}
	p.checkBytecode(pycs, how)
}

// checkBytecode 判定 Python 运行期没有往安装目录写字节码缓存（必需项）。supervisor 与网关 host 拉起插件时统一设置 PYTHONDONTWRITEBYTECODE=1
// （internal/pluginipc.InterpreterEnv），所以哪怕安装目录可写，也不应出现新增或变化的 __pycache__：写了就是 FAIL
// （macOS 已签名 .app 包内这会改动包内容、破坏代码签名封印；root 属主的 deb 目录里则静默写不进去）。
func (p *probe) checkBytecode(pycs []snapDiff, how string) {
	const id, title = "venv.bytecode", "Python 运行期没有往安装目录写字节码缓存（__pycache__）"
	if len(pycs) > 0 {
		p.rep.add(id, title, fail, fmt.Sprintf("写入了 %d 处字节码缓存（%s）：插件进程应带 PYTHONDONTWRITEBYTECODE=1（pluginipc.InterpreterEnv），否则安装目录可写时会改动包内容、破坏 macOS 已签名 .app 的签名封印", len(pycs), joinDiffs(pycs)))
		return
	}
	p.rep.add(id, title, pass, how+"没有新增或变化的 __pycache__")
}

// checkLockRelocatable 核对发布包里的 uv.lock 是脱离开发路径的：来源只有相对路径的本地 wheels 目录，没有 PyPI 或绝对路径。
func (p *probe) checkLockRelocatable() {
	b, err := os.ReadFile(filepath.Join(p.inst.plugins(), pluginName, "uv.lock"))
	if err != nil {
		p.rep.add("venv.lock", "发布包的 uv.lock 脱离开发路径（来源只有相对路径 ../../wheels）", fail, err.Error())
		return
	}
	s := string(b)
	var bad []string
	if !strings.Contains(s, `registry = "../../wheels"`) {
		bad = append(bad, `没有 registry = "../../wheels"`)
	}
	for _, bannedSub := range []string{"pypi.org", "files.pythonhosted.org", "file://", `editable = `, `directory = `, `path = "/`} {
		if strings.Contains(s, bannedSub) {
			bad = append(bad, "含 "+bannedSub)
		}
	}
	p.rep.verdict("venv.lock", "发布包的 uv.lock 脱离开发路径（来源只有相对路径 ../../wheels）", strings.Join(bad, "；"))
}

// uvTree 在 work/uvexp/<name> 下造一个与发布包同形的最小树：plugins/sim-echo（三个文件）与 wheels/。
func (p *probe) uvTree(name string, mode string) (pluginDir, wheelsDir string, err error) {
	root := p.path("uvexp", name)
	pluginDir = filepath.Join(root, "plugins", pluginName)
	wheelsDir = filepath.Join(root, "wheels")
	if err = os.MkdirAll(pluginDir, 0o755); err != nil {
		return
	}
	if err = os.MkdirAll(wheelsDir, 0o755); err != nil {
		return
	}
	for _, f := range []string{"duohelm.toml", "pyproject.toml", "uv.lock"} {
		if err = copyFile(filepath.Join(p.inst.plugins(), pluginName, f), filepath.Join(pluginDir, f)); err != nil {
			return
		}
	}
	if mode == "empty" {
		return
	}
	wl, _ := filepath.Glob(filepath.Join(p.inst.wheels(), "*.whl"))
	smallest := ""
	var smallestSize int64 = 1 << 62
	for _, w := range wl {
		if st, e := os.Stat(w); e == nil && st.Size() < smallestSize {
			smallest, smallestSize = w, st.Size()
		}
	}
	for _, w := range wl {
		dst := filepath.Join(wheelsDir, filepath.Base(w))
		if mode == "tamper" && w == smallest {
			err = copyTampered(w, dst)
		} else {
			err = copyFile(w, dst)
		}
		if err != nil {
			return
		}
	}
	return
}

// uvEnv 是直接调用随附 uv 时的环境：与 internal/pyenv 同口径（不读宿主配置、不用系统 Python、不联网下载 Python），缓存与环境都在沙箱里。
func (p *probe) uvEnv(name string) []string {
	root := p.path("uvexp", name)
	return p.sb.env(append(noNetwork,
		"UV_NO_CONFIG=1",
		"UV_CACHE_DIR="+filepath.Join(root, "cache"),
		"UV_PROJECT_ENVIRONMENT="+filepath.Join(root, "env"),
		"UV_PYTHON_INSTALL_DIR="+p.inst.python(),
		"UV_PYTHON_PREFERENCE=only-managed",
		"UV_PYTHON_DOWNLOADS=never",
	)...)
}

// rawUV 直接用随附 uv 实测 `uv sync --frozen` 与 `--offline --no-index --find-links` 的真实行为（Issue 要求的实测结论）。
func (p *probe) rawUV(ctx context.Context) {
	type variant struct {
		id, name string
		flags    []string // "{W}" 替换成该树的 wheels 目录
		tree     string   // normal / tamper / empty
		must     string   // ok：必须成功；fail：必须失败；空：只记录
	}
	vs := []variant{
		{"offline-find-links", "--frozen --offline --no-index --find-links <wheels>（离线 wheel 目录）", []string{"--offline", "--no-index", "--find-links", "{W}"}, "normal", "ok"},
		{"frozen-only", "--frozen（常规模式，不加任何离线参数）", nil, "normal", ""},
		{"offline-only", "--frozen --offline（不加 --no-index 与 --find-links）", []string{"--offline"}, "normal", ""},
		{"no-index-only", "--frozen --no-index（不加 --find-links）", []string{"--no-index"}, "normal", ""},
		{"tampered-wheel", "离线 wheel 目录里一个 wheel 被改 1 字节：锁文件哈希必须拒绝", []string{"--offline", "--no-index", "--find-links", "{W}"}, "tamper", "fail"},
		{"empty-wheels", "离线 wheel 目录为空：必须失败，证明成功不是来自缓存或 PyPI", []string{"--offline", "--no-index", "--find-links", "{W}"}, "empty", "fail"},
	}
	for _, v := range vs {
		id := "venv.uv." + v.id
		title := "uv sync " + v.name
		pluginDir, wheelsDir, err := p.uvTree(v.id, v.tree)
		if err != nil {
			p.rep.add(id, title, fail, "准备沙箱树失败："+err.Error())
			continue
		}
		args := []string{"sync", "--frozen", "--no-dev", "--directory", pluginDir}
		for _, f := range v.flags {
			args = append(args, strings.ReplaceAll(f, "{W}", wheelsDir))
		}
		r := runCmd(ctx, 5*time.Minute, p.uvEnv(v.id), "", nil, p.inst.UV, args...)
		detail := fmt.Sprintf("退出码 %d，%.1fs", r.Code, r.Dur.Seconds())
		if r.Err != nil {
			p.rep.add(id, title, fail, "没能运行 uv："+r.Err.Error())
			continue
		}
		if !r.ok() {
			detail += "；" + firstLine(strings.TrimSpace(r.Stderr))
		}
		switch v.must {
		case "ok":
			if !r.ok() {
				p.rep.add(id, title, fail, detail)
				continue
			}
			// 成功后：解释器来自内置 Python，依赖真的装进了环境（不是空壳成功）。
			py := filepath.Join(p.path("uvexp", v.id, "env"), pyRel())
			chk := runCmd(ctx, time.Minute, p.sb.env(), "", nil, py, "-c", "import sys, grpc, google.protobuf, duohelm_sdk, duohelm; print(sys.base_prefix)")
			switch {
			case !chk.ok():
				p.rep.add(id, title, fail, detail+"；环境里导入 grpc / protobuf / duohelm_sdk / duohelm 失败："+chk.text())
			case !pathWithin(p.inst.python(), chk.Stdout):
				p.rep.add(id, title, fail, detail+"；解释器不是内置 Python，base_prefix="+strings.TrimSpace(chk.Stdout))
			default:
				p.rep.add(id, title, pass, detail+"；依赖全部来自本地 wheels，解释器为内置 Python")
			}
		case "fail":
			if r.ok() {
				p.rep.add(id, title, fail, "期望失败但 uv 成功了："+detail)
			} else {
				p.rep.add(id, title, pass, detail)
			}
		default:
			p.rep.add(id, title, info, "实测："+map[bool]string{true: "成功", false: "失败"}[r.ok()]+"（"+detail+"）")
		}
	}
}

func pyRel() string {
	if runtime.GOOS == "windows" {
		return filepath.Join("Scripts", "python.exe")
	}
	return filepath.Join("bin", "python")
}

// firstLine 返回 s 里第一条含 error 的行（没有则最后一个非空行），截短到 200 字节。
func firstLine(s string) string {
	lines := strings.Split(s, "\n")
	for _, l := range lines {
		if t := strings.TrimSpace(l); strings.Contains(strings.ToLower(t), "error") {
			return tail(t, 200)
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		if t := strings.TrimSpace(lines[i]); t != "" {
			return tail(t, 200)
		}
	}
	return ""
}

// daemonVenv 用 duohelm daemon --auto-setup-venv 在全新数据目录里建环境并启动 sim-echo，核对 plugin list 为 active、
// 环境落在数据目录、有序停机与进程无残留。required 为 false 时失败只记 WARN（观察项）。
func (p *probe) daemonVenv(ctx context.Context, name string, offline, wheels, required bool) {
	id := "venv." + name
	titles := map[string]string{
		"offline":         "daemon --auto-setup-venv --offline-venv --wheel-dir：离线建环境并启动 sim-echo 至 active",
		"normal":          "daemon --auto-setup-venv --wheel-dir（常规模式，不加 --offline-venv）：建环境并启动 sim-echo 至 active",
		"normal-nowheels": "daemon --auto-setup-venv（常规模式，不加 --wheel-dir）：观察 sim-echo 能否到 active",
	}
	title := titles[name]
	bad := fail
	if !required {
		bad = warn
	}
	data, run := p.path("venv-"+name, "data"), p.path("venv-"+name, "run")
	for _, d := range []string{data, run} {
		if err := makePrivateDir(ctx, d); err != nil {
			p.rep.add(id, title, fail, "创建私有目录失败："+err.Error())
			return
		}
	}
	spec := daemonSpec{Inst: p.inst, DataDir: data, Run: run, LogPath: p.path("venv-" + name + ".log"), Env: p.sb.env(noNetwork...), Offline: offline, WheelDir: wheels}
	d, err := startDaemon(spec)
	if err != nil {
		p.rep.add(id, title, fail, err.Error())
		return
	}
	p.track(d)
	cli := cliRunner(ctx, p.inst.Duohelm, data, spec.Env, 60*time.Second)
	dur, err := waitPluginActive(ctx, d, cli, pluginName, 8*time.Minute)
	if err != nil {
		d.kill()
		p.rep.add(id, title, bad, err.Error())
		return
	}
	venvs := filepath.Join(data, "venvs")
	envDirs, _ := filepath.Glob(filepath.Join(venvs, "*"))
	problems := []string{}
	if len(envDirs) != 1 {
		problems = append(problems, fmt.Sprintf("数据目录 venvs/ 下应恰有 1 个环境目录，实际 %d 个", len(envDirs)))
	} else if st, err := os.Stat(filepath.Join(envDirs[0], pyRel())); err != nil || !st.Mode().IsRegular() {
		problems = append(problems, "环境目录里没有解释器 "+pyRel())
	}
	procs, perr := findProcs(ctx, venvs)
	switch {
	case perr != nil:
		problems = append(problems, "无法读取进程表："+perr.Error())
	case len(procs) == 0:
		problems = append(problems, "plugin list 说 active，但进程表里找不到使用该环境的插件进程（测量无效）")
	}
	p.rep.addMetric("建环境并到 active（"+name+"）", fmt.Sprintf("%.1f s", dur.Seconds()), "从启动 daemon 到 plugin list 显示 active")
	if len(problems) > 0 {
		p.stopDaemon(ctx, d, cli, data, name)
		p.rep.add(id, title, bad, strings.Join(problems, "；"))
		return
	}
	detail := fmt.Sprintf("plugin list 显示 active，用时 %.1fs；环境在 %s", dur.Seconds(), strings.TrimPrefix(envDirs[0], p.cfg.WorkDir+string(os.PathSeparator)))
	stopProblem := p.stopDaemon(ctx, d, cli, data, name)
	if stopProblem != "" {
		p.rep.add(id, title, bad, detail+"；"+stopProblem)
		return
	}
	p.rep.add(id, title, pass, detail+"；有序停机且插件进程无残留")
}

// stopDaemon 经 duohelm shutdown 有序停机并核对：退出码 0、daemon 进程以 0 退出、api.json 消失、环境目录相关进程全部消失。返回问题描述，空表示正常。
func (p *probe) stopDaemon(ctx context.Context, d *daemon, cli func(args ...string) cmdResult, data, name string) string {
	var probs []string
	r := cli("shutdown", "--wait", "60s", "--reason", "probe-p8 "+name)
	if !r.ok() {
		probs = append(probs, "duohelm shutdown 失败："+r.text())
	}
	if !d.wait(45 * time.Second) {
		d.kill()
		probs = append(probs, "shutdown 后 daemon 45s 内没有退出，已强杀")
	} else if c := d.exitCode(); c != 0 {
		probs = append(probs, fmt.Sprintf("daemon 退出码 %d（有序停机应为 0）", c))
	}
	if _, err := os.Stat(filepath.Join(data, "api.json")); err == nil {
		probs = append(probs, "daemon 退出后 api.json 仍然存在")
	}
	venvs := filepath.Join(data, "venvs")
	deadline := time.Now().Add(15 * time.Second)
	for {
		procs, err := findProcs(ctx, venvs)
		if err != nil {
			probs = append(probs, "无法读取进程表："+err.Error())
			break
		}
		if len(procs) == 0 {
			break
		}
		if time.Now().After(deadline) {
			probs = append(probs, "停机 15s 后仍有插件进程残留："+tail(strings.Join(procs, " | "), 300))
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	return strings.Join(probs, "；")
}
