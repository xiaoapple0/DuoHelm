package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// probe 是一次运行的共享状态。
type probe struct {
	cfg config
	rep *report

	sb      *sandbox
	inst    install // 旧版本，已解压安装
	newInst install // 新版本，仅解压用来比对与扫描，从不运行
	daemons []*daemon
	rwDirs  []string // 被设成只读的目录，清理前恢复可写
}

func (p *probe) cleanup() {
	for _, d := range p.daemons {
		d.kill()
	}
	for _, d := range p.rwDirs {
		_, _ = setTreeWritable(d, true)
	}
}

// track 登记一个 daemon，探针结束时无条件强杀未退出者（兜底，正常路径都有序停机）。
func (p *probe) track(d *daemon) *daemon { p.daemons = append(p.daemons, d); return d }

func (p *probe) path(elem ...string) string {
	return filepath.Join(append([]string{p.cfg.WorkDir}, elem...)...)
}

// runInstall 是阶段一：干净环境检查、安装旧版本与新版本产物、布局、版本、随附 uv，以及“不含 probes/”。返回后续阶段是否可以继续。
func (p *probe) runInstall(ctx context.Context) bool {
	rep, cfg := p.rep, p.cfg
	sb, err := newSandbox(p.path("sandbox"))
	if err != nil {
		rep.add("env.sandbox", "创建隔离沙箱", fail, err.Error())
		return false
	}
	p.sb = sb

	// 1. 干净环境：宿主 PATH 与沙箱 PATH 上都不应有系统 Python。
	host := pythonOnPath(filepath.SplitList(os.Getenv("PATH")))
	boxed := pythonOnPath(systemPath())
	switch {
	case len(host)+len(boxed) == 0:
		rep.add("env.nopython", "干净环境：PATH 上没有系统 python3 / python", pass, "宿主 PATH 与沙箱 PATH（"+strings.Join(systemPath(), string(os.PathListSeparator))+"）均未找到")
	case cfg.Strict:
		rep.add("env.nopython", "干净环境：PATH 上没有系统 python3 / python", fail, "-strict 要求干净环境，但找到："+strings.Join(append(host, boxed...), "、"))
	default:
		rep.add("env.nopython", "干净环境：PATH 上没有系统 python3 / python", info,
			fmt.Sprintf("宿主上有 Python（%d 处，如 %s）；被测进程在只含系统目录的沙箱 PATH 里运行，沙箱 PATH 上找到 %d 处。非 -strict 运行不判定", len(host), first(host), len(boxed)))
	}

	// 2. 安装旧版本、解压新版本。
	oldTop, err := extractArchive(cfg.OldPkg, p.path("install"))
	if err != nil {
		rep.add("install.extract", "安装旧版本产物（解压）", fail, err.Error())
		return false
	}
	p.inst = newInstall(p.path("install", oldTop))
	newTop, err := extractArchive(cfg.NewPkg, p.path("newpkg"))
	if err != nil {
		rep.add("install.extract", "安装旧版本产物（解压）", fail, "新版本产物解压失败："+err.Error())
		return false
	}
	p.newInst = newInstall(p.path("newpkg", newTop))
	rep.add("install.extract", "安装旧版本产物（解压）", pass, fmt.Sprintf("旧 %s → %s；新 %s（仅用于比对与扫描，不运行）", filepath.Base(cfg.OldPkg), oldTop, newTop))
	for _, pk := range []struct{ name, path string }{{"旧", cfg.OldPkg}, {"新", cfg.NewPkg}} {
		if st, err := os.Stat(pk.path); err == nil {
			rep.addMetric(pk.name+"版本产物大小", fmt.Sprintf("%.1f MiB", float64(st.Size())/(1<<20)), filepath.Base(pk.path))
		}
	}

	p.checkLayout()
	p.checkVersions(ctx)
	p.checkNoProbes()
	return rep.status("install.layout") != fail && rep.status("install.version") != fail
}

func first(s []string) string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// checkLayout 核对统一产物布局（packaging/README.md“统一产物布局”）。
func (p *probe) checkLayout() {
	in := p.inst
	var bad []string
	need := []string{exeName("duohelm"), exeName("uv"), ".duohelm-install-channel",
		filepath.Join("plugins", "sim-echo", "duohelm.toml"), filepath.Join("plugins", "sim-echo", "pyproject.toml"), filepath.Join("plugins", "sim-echo", "uv.lock")}
	for _, n := range need {
		if st, err := os.Lstat(filepath.Join(in.Dir, n)); err != nil || !st.Mode().IsRegular() {
			bad = append(bad, n+" 缺失或不是普通文件")
		}
	}
	if wl, _ := filepath.Glob(filepath.Join(in.wheels(), "*.whl")); len(wl) == 0 {
		bad = append(bad, "wheels/ 里没有 .whl")
	}
	if ents, err := os.ReadDir(in.python()); err != nil || len(ents) == 0 {
		bad = append(bad, "python/ 缺失或为空")
	}
	if b, err := os.ReadFile(filepath.Join(in.Dir, ".duohelm-install-channel")); err != nil || strings.TrimSpace(string(b)) != "archive" {
		bad = append(bad, fmt.Sprintf("渠道标记应为 archive，实际 %q", strings.TrimSpace(string(b))))
	}
	// 发布包里没有开发态源码目录（门禁 PKG_DEPS 方案 b）。
	for _, n := range []string{"sdk", "gen", "proto", "kernel", "probes"} {
		if _, err := os.Lstat(filepath.Join(in.Dir, n)); err == nil {
			bad = append(bad, n+"/ 不应出现在发布包里")
		}
	}
	if len(bad) > 0 {
		p.rep.add("install.layout", "产物布局：duohelm、uv、plugins、wheels、python、archive 渠道标记", fail, strings.Join(bad, "；"))
		return
	}
	p.rep.add("install.layout", "产物布局：duohelm、uv、plugins、wheels、python、archive 渠道标记", pass, "")
}

// checkVersions 核对 duohelm --version、随附 uv 版本，并确认随附 uv 在没有 python 的沙箱里能直接运行。
func (p *probe) checkVersions(ctx context.Context) {
	env := p.sb.env()
	r := runCmd(ctx, 30*time.Second, env, "", nil, p.inst.Duohelm, "--version")
	switch {
	case !r.ok():
		p.rep.add("install.version", "duohelm --version 等于旧版本号", fail, "运行失败："+r.text())
	case !strings.Contains(r.Stdout, p.cfg.OldVer):
		p.rep.add("install.version", "duohelm --version 等于旧版本号", fail, fmt.Sprintf("输出 %q 不含 %s", strings.TrimSpace(r.Stdout), p.cfg.OldVer))
	default:
		p.rep.add("install.version", "duohelm --version 等于旧版本号", pass, strings.TrimSpace(r.Stdout))
	}
	u := runCmd(ctx, 30*time.Second, env, "", nil, p.inst.UV, "--version")
	switch {
	case !u.ok():
		p.rep.add("install.uv", "随附 uv 可直接运行且版本正确", fail, "运行失败："+u.text())
	case p.cfg.UVVersion == "":
		p.rep.add("install.uv", "随附 uv 可直接运行且版本正确", info, strings.TrimSpace(u.Stdout)+"（未给 -uv-version，不判定版本）")
	case !strings.HasPrefix(strings.TrimSpace(u.Stdout), "uv "+p.cfg.UVVersion):
		p.rep.add("install.uv", "随附 uv 可直接运行且版本正确", fail, fmt.Sprintf("输出 %q，期望以 %q 开头", strings.TrimSpace(u.Stdout), "uv "+p.cfg.UVVersion))
	default:
		p.rep.add("install.uv", "随附 uv 可直接运行且版本正确", pass, strings.TrimSpace(u.Stdout))
	}
}

// checkNoProbes 是阶段“产物绝对不含 probes/”：扫描两份压缩包的条目名与解压后的目录树，并先用合成样本证明扫描器真的会报警。
func (p *probe) checkNoProbes() {
	rep := p.rep
	rep.verdict("nopro.selfcheck", "扫描器自检：含 probes/ 的压缩包与目录树必须被报警，干净样本必须通过", p.scannerSelfCheck())

	for _, pk := range []struct{ id, name, path string }{{"nopro.archive-old", "旧版本压缩包", p.cfg.OldPkg}, {"nopro.archive-new", "新版本压缩包", p.cfg.NewPkg}} {
		names, err := archiveNames(pk.path)
		if err != nil {
			rep.add(pk.id, pk.name+"的条目名不含 probes/", fail, "读取失败："+err.Error())
			continue
		}
		v, n := scanNames(names)
		switch {
		case n == 0:
			rep.add(pk.id, pk.name+"的条目名不含 probes/", fail, "一个条目都没扫到（什么都没测到不算通过）")
		case len(v) > 0:
			rep.add(pk.id, pk.name+"的条目名不含 probes/", fail, strings.Join(v, "；"))
		default:
			rep.add(pk.id, pk.name+"的条目名不含 probes/", pass, fmt.Sprintf("扫描 %d 个条目", n))
		}
	}
	for _, t := range []struct{ id, name, dir string }{{"nopro.tree-old", "安装后的旧版本目录树", p.inst.Dir}, {"nopro.tree-new", "解压后的新版本目录树", p.newInst.Dir}} {
		v, n, err := scanTree(t.dir)
		switch {
		case err != nil:
			rep.add(t.id, t.name+"不含 probes/", fail, "扫描失败："+err.Error())
		case n == 0:
			rep.add(t.id, t.name+"不含 probes/", fail, "一个条目都没扫到（什么都没测到不算通过）")
		case len(v) > 0:
			rep.add(t.id, t.name+"不含 probes/", fail, strings.Join(v, "；"))
		default:
			rep.add(t.id, t.name+"不含 probes/", pass, fmt.Sprintf("扫描 %d 个条目", n))
		}
	}
}

// scannerSelfCheck 返回失败原因（空表示自检通过）：在临时目录里造含 probes/ 的 zip、tar.gz 与目录树，以及干净样本。
func (p *probe) scannerSelfCheck() string {
	dir := p.path("selfcheck")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err.Error()
	}
	mk := func(entries []string, kind string) (string, error) {
		path := filepath.Join(dir, fmt.Sprintf("%d.%s", len(entries)+int(time.Now().UnixNano()%1000), kind))
		f, err := os.Create(path)
		if err != nil {
			return "", err
		}
		defer func() { _ = f.Close() }()
		if kind == "zip" {
			zw := zip.NewWriter(f)
			for _, e := range entries {
				w, err := zw.Create(e)
				if err != nil {
					return "", err
				}
				_, _ = w.Write([]byte("x"))
			}
			return path, zw.Close()
		}
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		for _, e := range entries {
			if err := tw.WriteHeader(&tar.Header{Name: e, Mode: 0o644, Size: 1, Typeflag: tar.TypeReg}); err != nil {
				return "", err
			}
			_, _ = tw.Write([]byte("x"))
		}
		if err := tw.Close(); err != nil {
			return "", err
		}
		return path, gz.Close()
	}
	dirty := [][]string{{"pkg/probes/p8/x"}, {"pkg/PROBES/x"}, {"pkg/Probes./x"}, {`pkg\probes\x`}, {"pkg/check72.exe"}, {"pkg/duohelm-sign"}, {"pkg/p7-desktop-shell/main.go"}}
	for _, kind := range []string{"zip", "tar.gz"} {
		for _, e := range dirty {
			path, err := mk(e, kind)
			if err != nil {
				return err.Error()
			}
			names, err := archiveNames(path)
			if err != nil {
				return fmt.Sprintf("读取合成压缩包 %v 失败：%v", e, err)
			}
			if v, _ := scanNames(names); len(v) == 0 {
				return fmt.Sprintf("扫描器漏报：%s 压缩包里的 %v 没有被报警", kind, e)
			}
		}
		path, err := mk([]string{"pkg/duohelm", "pkg/plugins/sim-echo/duohelm.toml", "pkg/wheels/a.whl"}, kind)
		if err != nil {
			return err.Error()
		}
		names, err := archiveNames(path)
		if err != nil {
			return err.Error()
		}
		if v, n := scanNames(names); len(v) > 0 || n != 3 {
			return fmt.Sprintf("扫描器误报或漏数：%s 干净样本得到 %v，扫描 %d 条", kind, v, n)
		}
	}
	tree := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(tree, "a", "probes", "p8"), 0o755); err != nil {
		return err.Error()
	}
	if err := os.WriteFile(filepath.Join(tree, "a", "probes", "p8", "x"), []byte("x"), 0o644); err != nil {
		return err.Error()
	}
	if v, n, err := scanTree(tree); err != nil || len(v) == 0 || n == 0 {
		return fmt.Sprintf("扫描器漏报目录树里的 probes/：%v（扫描 %d 条，err=%v）", v, n, err)
	}
	clean := filepath.Join(dir, "clean")
	if err := os.MkdirAll(filepath.Join(clean, "plugins"), 0o755); err != nil {
		return err.Error()
	}
	if v, n, err := scanTree(clean); err != nil || len(v) != 0 || n == 0 {
		return fmt.Sprintf("扫描器误报干净目录树：%v（扫描 %d 条，err=%v）", v, n, err)
	}
	return ""
}

// treeSnapshot 返回目录树的“相对路径 → 大小”快照（目录记 -1），不跟随符号链接，用来证明某些目录没有被改动。
func treeSnapshot(root string) (map[string]int64, error) {
	snap := map[string]int64{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		if d.IsDir() {
			snap[filepath.ToSlash(rel)] = -1
			return nil
		}
		st, err := d.Info()
		if err != nil {
			return err
		}
		snap[filepath.ToSlash(rel)] = st.Size()
		return nil
	})
	return snap, err
}

// snapDiff 是两份快照的一处差异。
type snapDiff struct {
	Kind string // 新增 / 删除 / 变化
	Path string
	Note string
}

func (d snapDiff) String() string { return d.Kind + " " + d.Path + d.Note }

// diffSnapshots 返回两份快照的差异（新增、删除、大小变化），按路径排序；空表示一致。
func diffSnapshots(before, after map[string]int64) []snapDiff {
	var out []snapDiff
	for k, v := range after {
		if bv, ok := before[k]; !ok {
			out = append(out, snapDiff{"新增", k, ""})
		} else if bv != v {
			out = append(out, snapDiff{"变化", k, fmt.Sprintf("（%d → %d 字节）", bv, v)})
		}
	}
	for k := range before {
		if _, ok := after[k]; !ok {
			out = append(out, snapDiff{"删除", k, ""})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// isBytecodeCache 报告路径是否是 Python 字节码缓存（__pycache__ 目录或其中的文件）。
func isBytecodeCache(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == "__pycache__" {
			return true
		}
	}
	return false
}

// joinDiffs 把差异描述成一句话，最多列 6 条。
func joinDiffs(ds []snapDiff) string {
	var parts []string
	for i, d := range ds {
		if i == 6 {
			parts = append(parts, fmt.Sprintf("…共 %d 处", len(ds)))
			break
		}
		parts = append(parts, d.String())
	}
	return strings.Join(parts, "；")
}
