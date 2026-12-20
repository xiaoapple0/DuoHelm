package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
)

// untrustedSource 证明不在内置更新源白名单里的来源被拒绝：指向本机回环 HTTP 镜像的 --manifest-url 必须被拒绝，且一个请求都没有发出。
// （经网络的镜像只允许内置更新源白名单里的 HTTPS 地址；本机回环镜像不在其中，所以探针里能更新的只有 --offline-dir。）
func (p *probe) untrustedSource(ctx context.Context, st *updState) {
	id := "update.reject.http-mirror"
	title := "指向本机回环 HTTP 镜像的 --manifest-url 被拒绝，镜像站没有收到任何请求"
	dir, err := p.newMirror(st, "http-mirror", nil)
	if err != nil {
		p.rep.add(id, title, fail, "准备镜像目录失败："+err.Error())
		return
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		p.rep.add(id, title, fail, "监听回环失败："+err.Error())
		return
	}
	var hits atomic.Int64
	srv := &http.Server{ReadHeaderTimeout: 10 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.FileServer(http.Dir(dir)).ServeHTTP(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	url := "http://" + ln.Addr().String() + "/manifest.json"
	r := st.cli("update", "apply", "--manifest-url", url, "--pubkey-file", st.pubFile, "--yes")
	probs := p.rejectProblems(ctx, st, r, nil)
	if n := hits.Load(); n != 0 {
		probs = append(probs, fmt.Sprintf("镜像站收到了 %d 个请求：不在内置白名单里的更新源不应被拨出", n))
	}
	if len(probs) > 0 {
		p.rep.add(id, title, fail, strings.Join(probs, "；"))
		return
	}
	p.rep.add(id, title, pass, fmt.Sprintf("退出码 %d：%s", r.Code, firstLine(strings.TrimSpace(r.Stderr))))
}

// noopSameVersion：清单版本等于当前版本不是错误也不更新（已是最新），不停 daemon、不改文件。
func (p *probe) noopSameVersion(ctx context.Context, st *updState) {
	id := "update.noop.same-version"
	title := "清单版本等于当前版本：已是最新，不更新、不停 daemon"
	dir, err := p.newMirror(st, "same-version", func(o *mirrorOptions) { o.Spec.Version = p.cfg.OldVer })
	if err != nil {
		p.rep.add(id, title, fail, "准备镜像目录失败："+err.Error())
		return
	}
	r := st.cli("--json", "update", "apply", "--offline-dir", dir, "--pubkey-file", st.pubFile, "--yes")
	var probs []string
	var res struct {
		Updated       bool `json:"updated"`
		DaemonStopped bool `json:"daemon_stopped"`
	}
	switch {
	case !r.ok():
		probs = append(probs, "命令失败："+r.text())
	case json.Unmarshal([]byte(r.Stdout), &res) != nil:
		probs = append(probs, "输出不是 JSON："+tail(r.Stdout, 200))
	case res.Updated || res.DaemonStopped:
		probs = append(probs, fmt.Sprintf("期望 updated=false、daemon_stopped=false，实际 %+v", res))
	}
	if m := p.intact(ctx, st); m != "" {
		probs = append(probs, "旧版本不完好："+m)
	}
	p.rep.verdict(id, title, strings.Join(probs, "；"))
}

// applyValid 是阶段三的核心：合法签名的新版本在 daemon 运行中应用，并核对停机、审计、替换与审计链。
func (p *probe) applyValid(ctx context.Context, st *updState) {
	rep, cfg := p.rep, p.cfg
	dir, err := p.newMirror(st, "valid", nil)
	if err != nil {
		rep.add("update.apply", "合法签名的新版本在 daemon 运行中应用成功", fail, "准备镜像目录失败："+err.Error())
		return
	}

	// check：只读，报告有可用更新与制品摘要。
	chk := st.cli("--json", "update", "check", "--offline-dir", dir, "--pubkey-file", st.pubFile)
	var cr struct {
		UpdateAvailable bool   `json:"update_available"`
		LatestVersion   string `json:"latest_version"`
		Channel         string `json:"channel"`
		Artifact        struct {
			SHA256 string `json:"sha256"`
		} `json:"artifact"`
	}
	switch {
	case !chk.ok():
		rep.add("update.check", "update check 发现新版本、渠道为 archive 且制品摘要与清单一致", fail, chk.text())
	case json.Unmarshal([]byte(chk.Stdout), &cr) != nil:
		rep.add("update.check", "update check 发现新版本、渠道为 archive 且制品摘要与清单一致", fail, "输出不是 JSON："+tail(chk.Stdout, 200))
	case !cr.UpdateAvailable || cr.LatestVersion != cfg.NewVer || cr.Channel != "archive" || cr.Artifact.SHA256 != st.art.SHA256:
		rep.add("update.check", "update check 发现新版本、渠道为 archive 且制品摘要与清单一致", fail, fmt.Sprintf("实际 %+v", cr))
	default:
		rep.add("update.check", "update check 发现新版本、渠道为 archive 且制品摘要与清单一致", pass, fmt.Sprintf("%s → %s", cfg.OldVer, cr.LatestVersion))
	}
	if m := p.intact(ctx, st); m != "" {
		rep.add("update.check.readonly", "update check 是只读的", fail, m)
	} else {
		rep.add("update.check.readonly", "update check 是只读的", pass, "")
	}

	t0 := time.Now()
	r := st.cli("--json", "update", "apply", "--offline-dir", dir, "--pubkey-file", st.pubFile, "--yes")
	applyDur := time.Since(t0)
	var ar struct {
		FromVersion    string `json:"from_version"`
		ToVersion      string `json:"to_version"`
		Updated        bool   `json:"updated"`
		Channel        string `json:"channel"`
		DaemonStopped  bool   `json:"daemon_stopped"`
		ArtifactSHA256 string `json:"artifact_sha256"`
	}
	var probs []string
	switch {
	case !r.ok():
		probs = append(probs, "update apply 失败："+r.text())
	case json.Unmarshal([]byte(r.Stdout), &ar) != nil:
		probs = append(probs, "输出不是 JSON："+tail(r.Stdout, 200))
	default:
		if !ar.Updated || !ar.DaemonStopped || ar.FromVersion != cfg.OldVer || ar.ToVersion != cfg.NewVer || ar.Channel != "archive" || ar.ArtifactSHA256 != st.art.SHA256 {
			probs = append(probs, fmt.Sprintf("结果不符：%+v", ar))
		}
	}
	rep.verdict("update.apply", "合法签名的新版本在 daemon 运行中应用成功（updated、daemon_stopped、渠道 archive、制品摘要一致）", strings.Join(probs, "；"))
	rep.addMetric("update apply 耗时（含有序停机）", fmt.Sprintf("%.1f s", applyDur.Seconds()), "从调用到返回")
	if len(probs) > 0 {
		st.d.kill()
		return
	}

	// 旧 daemon 经 Shutdown 有序退出。
	probs = nil
	if !st.d.wait(30 * time.Second) {
		probs = append(probs, "update apply 返回后旧 daemon 30s 内仍没有退出")
		st.d.kill()
	} else if c := st.d.exitCode(); c != 0 {
		probs = append(probs, fmt.Sprintf("旧 daemon 退出码 %d（有序停机应为 0）", c))
	}
	if _, err := os.Stat(filepath.Join(st.data, "api.json")); err == nil {
		probs = append(probs, "api.json 仍然存在")
	}
	if b, err := os.ReadFile(st.spec.LogPath); err != nil || !strings.Contains(string(b), "收到停机请求") {
		probs = append(probs, "旧 daemon 日志里没有“收到停机请求”（停机不是经 Shutdown RPC 受理的）")
	}
	if procs, err := findProcs(ctx, filepath.Join(st.data, "venvs")); err != nil {
		probs = append(probs, "无法读取进程表："+err.Error())
	} else if len(procs) > 0 {
		probs = append(probs, "插件进程残留："+tail(strings.Join(procs, " | "), 300))
	}
	rep.verdict("update.shutdown", "旧 daemon 经 Shutdown RPC 有序退出（退出码 0、api.json 消失、插件进程无残留）", strings.Join(probs, "；"))

	// 二进制被替换，新版本生效；只替换主二进制。
	probs = nil
	newSHA, _, nerr := fileDigest(p.newInst.Duohelm)
	if nerr != nil {
		probs = append(probs, "读取新版本产物里的 duohelm 失败："+nerr.Error())
	}
	if sum, _, err := fileDigest(p.inst.Duohelm); err != nil || nerr != nil || sum != newSHA {
		probs = append(probs, fmt.Sprintf("安装目录里的 duohelm 与新版本产物里的不是同一份字节（%v）", err))
	}
	if sum, _, _ := fileDigest(p.inst.Duohelm); sum == st.baseSHA {
		probs = append(probs, "duohelm 二进制没有变化")
	}
	if v := runCmd(ctx, 30*time.Second, st.env, "", nil, p.inst.Duohelm, "--version"); !v.ok() || !strings.Contains(v.Stdout, cfg.NewVer) {
		probs = append(probs, "duohelm --version 不是新版本："+v.text())
	}
	rep.verdict("update.replaced", "二进制被替换：与新版本产物逐字节一致，--version 为新版本", strings.Join(probs, "；"))

	after, err := treeSnapshot(p.inst.Dir)
	if err != nil {
		rep.add("update.scope", "更新只替换主二进制（plugins、wheels、python 与 uv 不变）", fail, err.Error())
	} else {
		var changed []snapDiff
		for _, d := range diffSnapshots(st.baseTree, after) {
			switch {
			case isBytecodeCache(d.Path): // 运行期字节码缓存不算更新造成的改动
			case d.Path == exeName("duohelm"), d.Path == exeName("duohelm")+".bak", d.Path == exeName("duohelm")+".new": // 被替换的主二进制及其暂存
			default:
				changed = append(changed, d)
			}
		}
		if len(changed) > 0 {
			rep.add("update.scope", "更新只替换主二进制（plugins、wheels、python 与 uv 不变）", warn, joinDiffs(changed))
		} else {
			rep.add("update.scope", "更新只替换主二进制（plugins、wheels、python 与 uv 不变）", pass, "")
		}
	}
	if names, err := p.topNames(); err == nil {
		if d := diffNames(st.baseTop, names); d != "" {
			rep.add("update.leftover", "更新后安装目录顶层没有遗留的暂存条目", info, "顶层条目变化："+d+"（Windows 上正在运行的旧 exe 无法立即删除，.bak 会留到下次更新清理）")
		} else {
			rep.add("update.leftover", "更新后安装目录顶层没有遗留的暂存条目", pass, "")
		}
	}

	p.restartAndAudit(ctx, st, dir)
}

// restartAndAudit 用新二进制重启 daemon（沿用同一数据目录），核对审计：kernel.shutdown（带目标版本与制品摘要）→ kernel.stop → kernel.updated → kernel.start，链完整。
func (p *probe) restartAndAudit(ctx context.Context, st *updState, _ string) {
	rep, cfg := p.rep, p.cfg
	spec := st.spec
	spec.LogPath = p.path("update", "daemon-new.log")
	d, err := startDaemon(spec)
	if err != nil {
		rep.add("update.restart", "新版本 daemon 用同一数据目录启动，sim-echo 回到 active", fail, err.Error())
		return
	}
	p.track(d)
	st.d = d
	if _, err := waitPluginActive(ctx, d, st.cli, pluginName, 8*time.Minute); err != nil {
		d.kill()
		rep.add("update.restart", "新版本 daemon 用同一数据目录启动，sim-echo 回到 active", fail, err.Error())
		return
	}
	rep.add("update.restart", "新版本 daemon 用同一数据目录启动，sim-echo 回到 active", pass, fmt.Sprintf("pid %d", d.pid()))

	recs, err := p.auditRecords(st)
	if err != nil {
		rep.add("update.audit", "审计：kernel.shutdown（带目标版本与摘要）→ kernel.stop → kernel.updated → kernel.start", fail, err.Error())
		return
	}
	var probs []string
	sd, ok := findAfter(recs, 0, func(r auditRec) bool {
		v, _ := r.str("update_to_version")
		return r.Action == "kernel.shutdown" && v == cfg.NewVer
	})
	var detail []string
	if !ok {
		probs = append(probs, "没有带 update_to_version="+cfg.NewVer+" 的 kernel.shutdown 记录")
	} else {
		detail = append(detail, fmt.Sprintf("seq %d kernel.shutdown", sd.Seq))
		if s, _ := sd.str("artifact_sha256"); s != st.art.SHA256 {
			probs = append(probs, fmt.Sprintf("kernel.shutdown 的 artifact_sha256 %q 与清单 %q 不一致", s, st.art.SHA256))
		}
		if s, _ := sd.str("reason"); s == "" {
			probs = append(probs, "kernel.shutdown 没有 reason")
		}
		if n := countAction(recs, "kernel.shutdown"); n != 1 {
			probs = append(probs, fmt.Sprintf("kernel.shutdown 共 %d 条，期望恰好 1 条（被拒绝的更新不得触发停机）", n))
		}
		stop, ok := findAfter(recs, sd.Seq, func(r auditRec) bool { return r.Action == "kernel.stop" })
		if !ok {
			probs = append(probs, "kernel.shutdown 之后没有 kernel.stop")
		} else {
			detail = append(detail, fmt.Sprintf("seq %d kernel.stop", stop.Seq))
			upd, ok := findAfter(recs, stop.Seq, func(r auditRec) bool { return r.Action == "kernel.updated" })
			if !ok {
				probs = append(probs, "kernel.stop 之后没有 kernel.updated")
			} else {
				detail = append(detail, fmt.Sprintf("seq %d kernel.updated", upd.Seq))
				from, _ := upd.str("from_version")
				to, _ := upd.str("to_version")
				if from != cfg.OldVer || to != cfg.NewVer {
					probs = append(probs, fmt.Sprintf("kernel.updated 版本为 %q → %q，期望 %s → %s", from, to, cfg.OldVer, cfg.NewVer))
				}
				start, ok := findAfter(recs, upd.Seq, func(r auditRec) bool { return r.Action == "kernel.start" })
				if !ok {
					probs = append(probs, "kernel.updated 之后没有 kernel.start")
				} else {
					detail = append(detail, fmt.Sprintf("seq %d kernel.start", start.Seq))
					if v, _ := start.str("version"); v != cfg.NewVer {
						probs = append(probs, fmt.Sprintf("新 daemon 的 kernel.start 版本为 %q，期望 %s", v, cfg.NewVer))
					}
				}
			}
		}
	}
	rep.verdict("update.audit", "审计：kernel.shutdown（带目标版本与摘要）→ kernel.stop → kernel.updated → kernel.start", strings.Join(probs, "；"))
	if len(probs) == 0 {
		rep.add("update.audit.order", "审计事件顺序", info, strings.Join(detail, " → "))
	}

	// 链完整：连续的 seq，且 duohelm audit verify 通过。
	probs = nil
	for i := 1; i < len(recs); i++ {
		if recs[i].Seq != recs[i-1].Seq+1 {
			probs = append(probs, fmt.Sprintf("seq 不连续：%d 之后是 %d", recs[i-1].Seq, recs[i].Seq))
			break
		}
	}
	v := st.cli("--json", "audit", "verify")
	var vr struct {
		Valid       bool `json:"valid"`
		RecordCount i64  `json:"record_count"`
		TailSeq     i64  `json:"tail_seq"`
	}
	switch {
	case !v.ok():
		probs = append(probs, "audit verify 失败："+v.text())
	case json.Unmarshal([]byte(v.Stdout), &vr) != nil:
		probs = append(probs, "audit verify 输出不是 JSON："+tail(v.Stdout, 200))
	case !vr.Valid || vr.RecordCount == 0:
		probs = append(probs, fmt.Sprintf("审计链校验不通过：%+v", vr))
	case len(recs) > 0 && int64(vr.TailSeq) != recs[len(recs)-1].Seq:
		probs = append(probs, fmt.Sprintf("verify 的链尾 seq %d 与 tail 的最后一条 %d 不一致", vr.TailSeq, recs[len(recs)-1].Seq))
	}
	rep.verdict("update.chain", "更新前后审计链完整：seq 连续且 duohelm audit verify 通过", strings.Join(probs, "；"))
	rep.addMetric("审计链记录数", fmt.Sprint(int64(vr.RecordCount)), "更新阶段结束时")

	// 收尾：新 daemon 有序停机。
	if m := p.stopDaemon(ctx, d, st.cli, st.data, "update-final"); m != "" {
		rep.add("update.final-stop", "新版本 daemon 有序停机且插件进程无残留", fail, m)
	} else {
		rep.add("update.final-stop", "新版本 daemon 有序停机且插件进程无残留", pass, "")
	}
}
