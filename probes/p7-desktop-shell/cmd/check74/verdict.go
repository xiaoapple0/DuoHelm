package main

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/memsample"
)

// 7.4 的阈值：与 README“7.4 阈值与测量口径”一致，实测前就写定（MB 按 MiB 即 2^20 字节计）。
const (
	packageLimit   = 30 << 20        // 外壳安装包（不含 Python 运行时与插件）
	idleLimit      = 200 << 20       // 窗口打开、事件流保持中的空闲内存
	trayLimit      = 100 << 20       // 关窗销毁 WebView、驻留托盘
	coldStartLimit = 2 * time.Second // 内核已运行时，进程启动到首屏 GetStatus 显示
	mb             = float64(1 << 20)
)

type status string

const (
	pass  status = "PASS"
	over  status = "OVER"  // 实测值超过阈值：是发现，不是工具故障
	info  status = "INFO"  // 只记录，不与阈值比较
	erred status = "ERROR" // 没有测成（不能当成通过）
)

type result struct {
	id, name string
	st       status
	detail   string
}

// pkgSize 是一个安装包文件的大小。
type pkgSize struct {
	name  string
	bytes int64
}

// memResult 是一种场景下的内存实测：采样的中位数那一份连同按进程的拆分。
type memResult struct {
	sample  memsample.Sample
	samples int
}

// measurement 是全部实测数据；judge 只依赖它（纯函数，便于单元测试）。nil / 空表示该项没有测成。
type measurement struct {
	pkgs                        []pkgSize
	idle, trayDestroy, trayHide *memResult
	daemon                      *memResult
	coldWarmFirst               time.Duration   // 内核已运行、外壳首次启动（含 WebView 用户数据初始化），只记录
	coldWarm, coldSpawn         []time.Duration // 不含首次的 N 次
	runs                        int
	errs                        map[string]string // 场景 → 没测成的原因
}

func median(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	xs := append([]time.Duration(nil), ds...)
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	if n := len(xs); n%2 == 0 {
		return (xs[n/2-1] + xs[n/2]) / 2
	}
	return xs[len(xs)/2]
}

func fmtDurations(ds []time.Duration) string {
	var s []string
	for _, d := range ds {
		s = append(s, fmt.Sprintf("%.2f", d.Seconds()))
	}
	return strings.Join(s, " / ") + " s"
}

// memVerdict 比较“合计 ≤ 上限”。
func memVerdict(id, name string, m *memResult, limit uint64, errMsg string) result {
	if m == nil {
		return result{id, name, erred, "没有测成：" + errMsg}
	}
	s := m.sample
	st := pass
	if s.Bytes > limit {
		st = over
	}
	return result{id, name, st, fmt.Sprintf("%.1f MB（上限 %d MB；%s，%d 个进程，取 %d 次采样的中位数）", float64(s.Bytes)/mb, limit>>20, s.Metric, s.Procs, m.samples)}
}

func coldVerdict(id, name string, ds []time.Duration, runs int, limit time.Duration, errMsg string) result {
	if len(ds) < runs || runs == 0 {
		return result{id, name, erred, fmt.Sprintf("只测成 %d/%d 次：%s（%s）", len(ds), runs, errMsg, fmtDurations(ds))}
	}
	st, lim := info, "只记录"
	if limit > 0 {
		st, lim = pass, fmt.Sprintf("上限 %.1f s", limit.Seconds())
		if median(ds) > limit {
			st = over
		}
	}
	return result{id, name, st, fmt.Sprintf("中位数 %.2f s（%s；%d 次：%s）", median(ds).Seconds(), lim, len(ds), fmtDurations(ds))}
}

// judge 把实测值与阈值逐项比较。
func judge(m measurement) []result {
	var rs []result
	if len(m.pkgs) == 0 {
		rs = append(rs, result{"7.4-1", "安装包大小", info, "没有提供 --package，未比较"})
	}
	for _, p := range m.pkgs {
		st := pass
		if p.bytes > packageLimit {
			st = over
		}
		rs = append(rs, result{"7.4-1", "安装包大小 " + p.name, st, fmt.Sprintf("%.1f MB（上限 %d MB）", float64(p.bytes)/mb, packageLimit>>20)})
	}
	rs = append(rs,
		memVerdict("7.4-2", "窗口打开、事件流保持中的空闲内存", m.idle, idleLimit, m.errs["idle"]),
		memVerdict("7.4-3", "关窗销毁 WebView、驻留托盘的内存", m.trayDestroy, trayLimit, m.errs["tray-destroy"]),
	)
	if m.trayHide == nil {
		rs = append(rs, result{"7.4-3h", "对照：关窗只隐藏窗口的内存", erred, "没有测成：" + m.errs["tray-hide"]})
	} else if m.trayDestroy == nil {
		// 只测到隐藏、没测到销毁：无法对照，不能静默漏掉这一行。
		rs = append(rs, result{"7.4-3h", "对照：关窗只隐藏窗口的内存", erred, "销毁场景没有测成，无法对照：" + m.errs["tray-destroy"]})
	} else {
		h, d := float64(m.trayHide.sample.Bytes)/mb, float64(m.trayDestroy.sample.Bytes)/mb
		pct := "无法计算比例"
		if h > 0 { // 隐藏场景读到 0 字节时不能除零
			pct = fmt.Sprintf("%.0f%%", 100*(h-d)/h)
		}
		rs = append(rs, result{"7.4-3h", "对照：关窗只隐藏窗口的内存", info, fmt.Sprintf("隐藏 %.1f MB（%d 个进程）、销毁 %.1f MB（%d 个进程），销毁比隐藏少 %.1f MB（%s）",
			h, m.trayHide.sample.Procs, d, m.trayDestroy.sample.Procs, h-d, pct)})
	}
	rs = append(rs, coldVerdict("7.4-4", "冷启动到首屏 GetStatus（内核已运行）", m.coldWarm, m.runs, coldStartLimit, m.errs["cold-warm"]))
	rs = append(rs, coldVerdict("7.4-4s", "冷启动到首屏 GetStatus（需外壳拉起内核）", m.coldSpawn, m.runs, 0, m.errs["cold-spawn"]))
	if m.coldWarmFirst > 0 {
		rs = append(rs, result{"7.4-4f", "冷启动首次（含 WebView 用户数据初始化）", info, fmt.Sprintf("%.2f s", m.coldWarmFirst.Seconds())})
	}
	if m.daemon != nil {
		rs = append(rs, result{"7.4-5", "mock-daemon 空闲内存（只记录）", info, fmt.Sprintf("%.1f MB（%s）", float64(m.daemon.sample.Bytes)/mb, m.daemon.sample.Metric)})
	}
	return rs
}

// failures 统计需要让退出码非 0 的项：没测成一律算；超阈值只在 enforce 时算。
func failures(rs []result, enforce bool) int {
	n := 0
	for _, r := range rs {
		if r.st == erred || (enforce && r.st == over) {
			n++
		}
	}
	return n
}

func table(title string, rs []result) string {
	var b strings.Builder
	fmt.Fprintf(&b, "### %s\n\n| 编号 | 项目 | 结果 | 说明 |\n|---|---|---|---|\n", title)
	for _, r := range rs {
		fmt.Fprintf(&b, "| %s | %s | %s | %s |\n", r.id, r.name, r.st, strings.ReplaceAll(r.detail, "|", "/"))
	}
	return b.String()
}

// detailTable 列出一种场景下按进程的内存拆分（大的在前）。
func detailTable(title string, m *memResult) string {
	if m == nil {
		return ""
	}
	ps := append([]memsample.ProcMem(nil), m.sample.Detail...)
	sort.Slice(ps, func(i, j int) bool { return ps[i].Bytes > ps[j].Bytes })
	var b strings.Builder
	fmt.Fprintf(&b, "\n<details><summary>%s：按进程拆分（%s，合计 %.1f MB）</summary>\n\n| pid | 进程 | MB |\n|---|---|---|\n", title, m.sample.Metric, float64(m.sample.Bytes)/mb)
	for _, p := range ps {
		fmt.Fprintf(&b, "| %d | %s | %.1f |\n", p.PID, p.Name, float64(p.Bytes)/mb)
	}
	b.WriteString("\n</details>\n")
	return b.String()
}
