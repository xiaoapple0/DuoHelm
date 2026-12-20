package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// updState 是更新阶段的共享状态：被测 daemon、基线快照与镜像目录。
type updState struct {
	data, run string
	env       []string
	cli       func(args ...string) cmdResult
	d         *daemon
	spec      daemonSpec

	signer   *signer
	pubFile  string
	mirrors  string
	art      artifactSpec // 新版本制品
	baseSHA  string       // 旧 duohelm 二进制的 SHA-256
	baseTop  []string     // 安装目录顶层条目名
	baseTree map[string]int64
	n        int // 镜像目录序号
}

func (p *probe) topNames() ([]string, error) {
	ents, err := os.ReadDir(p.inst.Dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	return names, nil
}

// intact 核对“旧版本完好无损”：二进制字节不变、--version 仍是旧版本、安装目录顶层没有多出 .new / .bak / 暂存目录、daemon 仍在运行并能响应。
func (p *probe) intact(ctx context.Context, st *updState) string {
	var probs []string
	if sum, _, err := fileDigest(p.inst.Duohelm); err != nil || sum != st.baseSHA {
		probs = append(probs, fmt.Sprintf("duohelm 二进制变了（%v）", err))
	}
	if r := runCmd(ctx, 30*time.Second, st.env, "", nil, p.inst.Duohelm, "--version"); !r.ok() || !strings.Contains(r.Stdout, p.cfg.OldVer) {
		probs = append(probs, "duohelm --version 不再是旧版本："+r.text())
	}
	if names, err := p.topNames(); err != nil {
		probs = append(probs, err.Error())
	} else if d := diffNames(st.baseTop, names); d != "" {
		probs = append(probs, "安装目录顶层多了或少了条目："+d)
	}
	if st.d.exited() {
		probs = append(probs, "被测 daemon 已经退出（拒绝更新不该停掉它）")
	} else if r := st.cli("plugin", "list"); !r.ok() {
		probs = append(probs, "daemon 不再响应 plugin list："+r.text())
	}
	return strings.Join(probs, "；")
}

func diffNames(before, after []string) string {
	set := map[string]int{}
	for _, n := range before {
		set[n]--
	}
	for _, n := range after {
		set[n]++
	}
	var out []string
	for n, v := range set {
		switch {
		case v > 0:
			out = append(out, "多了 "+n)
		case v < 0:
			out = append(out, "少了 "+n)
		}
	}
	sort.Strings(out)
	return strings.Join(out, "、")
}

// newMirror 在 mirrors/ 下按序号建一个镜像目录并写入内容，返回目录路径。
func (p *probe) newMirror(st *updState, name string, mutate func(*mirrorOptions)) (string, error) {
	st.n++
	dir := filepath.Join(st.mirrors, fmt.Sprintf("%02d-%s", st.n, name))
	now := time.Now()
	o := mirrorOptions{
		Spec:   manifestSpec{Version: p.cfg.NewVer, MinFrom: "0.0.0", PublishedAt: now.Add(-time.Hour), ExpiresAt: now.Add(30 * 24 * time.Hour), Artifact: st.art},
		Signer: st.signer, ArtifactSrc: p.cfg.NewPkg,
	}
	if mutate != nil {
		mutate(&o)
	}
	return dir, writeMirror(dir, o)
}

type rejectCase struct {
	id, title, name string
	mutate          func(*mirrorOptions)
	want            []string // stderr 里应出现其中之一（拒绝的原因必须对）；空表示只要求被拒绝
}

// runUpdate 是阶段三：在 daemon 运行中验证更新器的拒绝与成功路径。
func (p *probe) runUpdate(ctx context.Context) {
	rep := p.rep
	st := &updState{
		data: p.path("update", "data"), run: p.path("update", "run"), env: p.sb.env(noNetwork...), mirrors: p.path("update", "mirrors"),
	}
	for _, d := range []string{st.data, st.run} {
		if err := makePrivateDir(ctx, d); err != nil {
			rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
			return
		}
	}
	if err := os.MkdirAll(st.mirrors, 0o700); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	var err error
	if st.signer, err = newSigner(keyID); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	st.pubFile = filepath.Join(st.mirrors, keyID+".pub")
	if err := os.WriteFile(st.pubFile, st.signer.pubFile(), 0o644); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	format, err := artifactFormat(p.cfg.NewPkg)
	if err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	sum, size, err := fileDigest(p.cfg.NewPkg)
	if err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	st.art = artifactSpec{File: filepath.Base(p.cfg.NewPkg), SHA256: sum, Size: size, Format: format}
	if st.baseSHA, _, err = fileDigest(p.inst.Duohelm); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	if st.baseTop, err = p.topNames(); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	if st.baseTree, err = treeSnapshot(p.inst.Dir); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}

	st.spec = daemonSpec{Inst: p.inst, DataDir: st.data, Run: st.run, LogPath: p.path("update", "daemon-old.log"), Env: st.env, Offline: true, WheelDir: true}
	if st.d, err = startDaemon(st.spec); err != nil {
		rep.add("update.setup", "准备更新阶段的 daemon", fail, err.Error())
		return
	}
	p.track(st.d)
	st.cli = cliRunner(ctx, p.inst.Duohelm, st.data, st.env, 5*time.Minute)
	if _, err := waitPluginActive(ctx, st.d, st.cli, pluginName, 8*time.Minute); err != nil {
		st.d.kill()
		rep.add("update.setup", "旧版本 daemon 在更新前处于运行状态（sim-echo active）", fail, err.Error())
		return
	}
	rep.add("update.setup", "旧版本 daemon 在更新前处于运行状态（sim-echo active）", pass, fmt.Sprintf("pid %d，版本 %s", st.d.pid(), p.cfg.OldVer))

	p.rejectScenarios(ctx, st)
	p.untrustedSource(ctx, st)
	p.noopSameVersion(ctx, st)
	if rep.status("update.reject.noshutdown") == "" {
		recs, err := p.auditRecords(st)
		switch {
		case err != nil:
			rep.add("update.reject.noshutdown", "全部被拒绝的更新都没有触发停机：审计链里没有 kernel.shutdown", fail, err.Error())
		case countAction(recs, "kernel.shutdown") != 0:
			rep.add("update.reject.noshutdown", "全部被拒绝的更新都没有触发停机：审计链里没有 kernel.shutdown", fail, fmt.Sprintf("出现了 %d 条 kernel.shutdown", countAction(recs, "kernel.shutdown")))
		default:
			rep.add("update.reject.noshutdown", "全部被拒绝的更新都没有触发停机：审计链里没有 kernel.shutdown", pass, fmt.Sprintf("审计链 %d 条记录（窗口内），无 kernel.shutdown", len(recs)))
		}
	}
	p.applyValid(ctx, st)
}

func (p *probe) auditRecords(st *updState) ([]auditRec, error) {
	r := st.cli("--json", "audit", "tail", "--limit", "500")
	if !r.ok() {
		return nil, fmt.Errorf("audit tail 失败：%s", r.text())
	}
	return parseAuditTail(r.Stdout)
}

func (p *probe) rejectScenarios(ctx context.Context, st *updState) {
	other, err := newSigner("rogue-key")
	if err != nil {
		p.rep.add("update.reject.setup", "准备攻击场景", fail, err.Error())
		return
	}
	cases := []rejectCase{
		{id: "tamper-body", title: "篡改包体（改 1 字节，清单与签名都不变）", name: "tamper-body",
			mutate: func(o *mirrorOptions) { o.TamperBody = true }, want: []string{"SHA-256", "sha256", "摘要", "校验"}},
		{id: "tamper-sig", title: "篡改清单签名（改 1 个 Base64 字符）", name: "tamper-sig",
			mutate: func(o *mirrorOptions) { o.TamperSig = true }, want: []string{"签名"}},
		{id: "tamper-manifest", title: "清单被改 1 字节（签名仍是原来的）", name: "tamper-manifest",
			mutate: func(o *mirrorOptions) { o.TamperManifest = true }, want: []string{"签名"}},
		{id: "unknown-key", title: "清单由不在信任集里的密钥签名（key_id 未知）", name: "unknown-key",
			mutate: func(o *mirrorOptions) { o.Signer = other }, want: []string{"key_id", "公钥", "信任"}},
		{id: "downgrade", title: "降级版本（清单 0.0.1，合法签名，包体本身完好）", name: "downgrade",
			mutate: func(o *mirrorOptions) { o.Spec.Version = "0.0.1" }, want: []string{"降级"}},
		{id: "below-min-from", title: "当前版本低于清单的 min_from_version", name: "below-min-from",
			mutate: func(o *mirrorOptions) { o.Spec.MinFrom = p.cfg.NewVer }, want: []string{"min_from", "至少", "要求"}},
		{id: "expired", title: "过期清单（防冻结：合法签名但 expires_at 已过）", name: "expired",
			mutate: func(o *mirrorOptions) {
				o.Spec.PublishedAt = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
				o.Spec.ExpiresAt = time.Date(2020, 6, 1, 0, 0, 0, 0, time.UTC)
			}, want: []string{"过期"}},
	}
	for _, c := range cases {
		id := "update.reject." + c.id
		dir, err := p.newMirror(st, c.name, c.mutate)
		if err != nil {
			p.rep.add(id, c.title+"：被 duohelm update apply 拒绝且旧版本完好", fail, "准备镜像目录失败："+err.Error())
			continue
		}
		r := st.cli("update", "apply", "--offline-dir", dir, "--pubkey-file", st.pubFile, "--yes")
		p.rejectResult(ctx, st, id, c.title, r, c.want)
	}
}

// rejectProblems 返回“没有被正确拒绝”的问题列表。
func (p *probe) rejectProblems(ctx context.Context, st *updState, r cmdResult, want []string) []string {
	var probs []string
	switch {
	case r.Err != nil:
		probs = append(probs, "命令没能正常结束："+r.Err.Error())
	case r.Code == 0:
		probs = append(probs, "update apply 退出码为 0：更新被接受了")
	default:
		if strings.TrimSpace(r.Stderr) == "" {
			probs = append(probs, "被拒绝但 stderr 没有任何原因")
		}
		if len(want) > 0 {
			hit := false
			for _, w := range want {
				if strings.Contains(r.Stderr, w) {
					hit = true
					break
				}
			}
			if !hit {
				probs = append(probs, fmt.Sprintf("被拒绝，但原因不是预期的（stderr 应含 %v 之一）：%s", want, tail(r.Stderr, 300)))
			}
		}
	}
	if m := p.intact(ctx, st); m != "" {
		probs = append(probs, "旧版本不完好："+m)
	}
	return probs
}

// rejectResult 登记一条“被拒绝且旧版本完好”的结果。
func (p *probe) rejectResult(ctx context.Context, st *updState, id, title string, r cmdResult, want []string) {
	title += "：被 duohelm update apply 拒绝且旧版本完好"
	if probs := p.rejectProblems(ctx, st, r, want); len(probs) > 0 {
		p.rep.add(id, title, fail, strings.Join(probs, "；"))
		return
	}
	p.rep.add(id, title, pass, fmt.Sprintf("退出码 %d：%s", r.Code, firstLine(strings.TrimSpace(r.Stderr))))
}
