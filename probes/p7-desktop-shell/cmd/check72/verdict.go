package main

import (
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/memsample"
)

type status string

const (
	pass status = "PASS"
	fail status = "FAIL"
	info status = "INFO"
)

type result struct {
	id, name string
	st       status
	detail   string
}

// 7.2 的量化门槛。
const (
	p95LimitMs      = 500.0
	recoveryLimitMs = 35000.0
	minEventShare   = 0.8 // 实际收到的事件数至少是“运行时长 / 间隔”的 80%：排除“只收到几条、统计好看”
)

// observed 是一次运行的全部观测，verdict 只依赖它（纯函数，便于单元测试）。
type observed struct {
	mode               string
	duration, interval time.Duration
	crashAfter         time.Duration
	reports            int            // 收到的页面上报条数
	stats              map[string]any // 最后一份页面统计（没有则为 nil）
	tokenVisible       bool           // 任何一次上报里页面读到了 Token
	crossorigin        map[string]any // 跨源检查的结果（没有则为 nil）
	drops, effective   int            // 注入的断流次数、实际中断了流的次数
	spawns             int            // 外壳拉起内核的次数（daemon-spawn 事件）
	mem                memsample.Verdict
	memMetric          string
	memMedianMB        float64
	recordOnly         bool
	shellExitedEarly   string
	loopbackSecFetch   string
	pageOrigin         string // 页面自己报告的 location.origin（各平台 Wails 资源处理器的源是实测值，不是推断）
	userAgent          string // 页面的 navigator.userAgent（记录各平台 WebView 的实际版本）
}

func num(m map[string]any, k string) (float64, bool) {
	f, ok := m[k].(float64)
	return f, ok
}

func ival(m map[string]any, k string) int { f, _ := num(m, k); return int(f) }

// isLoopbackAddr 判断是不是 127.0.0.1:<1..65535>（内核只绑定这个地址）。
func isLoopbackAddr(addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "127.0.0.1" {
		return false
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535 && strconv.Itoa(n) == port
}

// verdict 把观测变成结果表。recordOnly 时 FAIL 一律降为 INFO（只用于“记录 Wails 自定义协议在某平台缓冲流式响应”这类已知发现）。
func verdict(o observed) []result {
	var rs []result
	add := func(id, name string, ok bool, format string, a ...any) {
		st := pass
		if !ok {
			st = fail
		}
		rs = append(rs, result{id, name, st, fmt.Sprintf(format, a...)})
	}
	rs = append(rs, result{"7.2-mode", "页面承载方式", info, modeDetail(o)})
	if o.shellExitedEarly != "" {
		add("7.2-run", "外壳在检查期间保持运行", false, "%s", o.shellExitedEarly)
	}
	if o.stats == nil {
		add("7.2-1", "收到页面上报", false, "运行期间没有收到任何页面上报（页面没有加载、脚本没有执行或上报被拒）")
		return finish(rs, o)
	}
	// 累计事件数读页面的未截断总计数 events（liveEvents 是延迟样本数，超过上限会被截半，不能当总数）。
	live, replayed, total := ival(o.stats, "liveEvents"), ival(o.stats, "replayed"), ival(o.stats, "events")
	want := float64(o.duration) / float64(o.interval)
	add("7.2-1a", "服务端流持续送达页面", float64(total) >= want*minEventShare,
		"页面累计收到 %d 条事件（含补发 %d），期望至少 %.0f 条（运行 %s ÷ 间隔 %s × %.0f%%）；末状态 %v", total, replayed, want*minEventShare, o.duration, o.interval, minEventShare*100, o.stats["state"])
	if p95, ok := num(o.stats, "latencyP95Ms"); ok {
		add("7.2-1b", "到达延迟 P95 ≤ 500 ms（实时事件）", p95 <= p95LimitMs, "P95 %.1f ms，P50 %.1f ms，最大 %.1f ms（%d 条实时事件）", p95, o.stats["latencyP50Ms"], o.stats["latencyMaxMs"], live)
	} else {
		add("7.2-1b", "到达延迟 P95 ≤ 500 ms（实时事件）", false, "页面没有任何实时事件的延迟样本")
	}
	add("7.2-1c", "每条事件在下一条发出之前到达页面（不攒到流结束）", ival(o.stats, "orderViolations") == 0, "违反 %d 次", ival(o.stats, "orderViolations"))
	add("7.2-2", "页面 JS 读不到 Token", o.reports > 0 && !o.tokenVisible, "共 %d 次上报，每次都检查了 DOM、Cookie、两种存储、资源记录、响应头与响应体；读到 Token=%v", o.reports, o.tokenVisible)
	if o.crossorigin == nil {
		add("7.2-3", "页面直接跨源 fetch 内核被拒", false, "没有收到跨源检查的结果")
	} else {
		// 页面上报的 blocked 不能单独采信：必须附带被测的真实内核回环地址（空地址拼出的 URL 在发请求前就会抛 TypeError，等于什么都没测）。
		addr, _ := o.crossorigin["kernelAddr"].(string)
		addrOK := isLoopbackAddr(addr)
		detail := fmt.Sprintf("被测地址 %q；%v", addr, o.crossorigin["results"])
		if !addrOK {
			detail = fmt.Sprintf("页面上报的被测地址 %q 不是合法的 127.0.0.1:<端口>，跨源检查没有真正进行（%v）", addr, o.crossorigin["error"])
		}
		add("7.2-3", "页面直接跨源 fetch 内核被拒", addrOK && o.crossorigin["blocked"] == true, "%s", detail)
	}
	gaps, missing := ival(o.stats, "gaps"), ival(o.stats, "missing")
	add("7.2-4a", "同一实例内的中断：自动重连并续推，最终 seq 无缺口", gaps == 0 && (o.effective == 0 || ival(o.stats, "sameOutages") >= 1),
		"注入断流 %d 次（实际中断了流 %d 次）；页面记录同实例中断 %d 次；序号缺口 %d 次（缺失 %d 条）；累计重连 %d 次", o.drops, o.effective, ival(o.stats, "sameOutages"), gaps, missing, ival(o.stats, "reconnects"))
	newInst, newOut := ival(o.stats, "newInstances"), ival(o.stats, "newOutages")
	if o.crashAfter > 0 && o.crashAfter < o.duration-time.Minute {
		maxOut, _ := num(o.stats, "maxNewOutageMs")
		ok := o.spawns >= 2 && newInst >= 1 && newInst <= o.spawns-1 && newInst >= o.spawns-2 && newOut >= 1 && maxOut <= recoveryLimitMs
		add("7.2-4b", "实例崩溃（--crash-after）：外壳重新拉起、代理换目标、页面自动恢复，记为新实例", ok,
			"外壳拉起内核 %d 次；页面记录新实例 %d 次、其恢复时间最大 %.1f 秒（上限 %.0f 秒）；新实例的 seq 重新开始不计缺口", o.spawns, newInst, maxOut/1000, recoveryLimitMs/1000)
	} else {
		rs = append(rs, result{"7.2-4b", "实例崩溃恢复", info, "本次运行没有安排崩溃（--crash-after 未设置或不早于运行结束前 1 分钟）"})
	}
	if o.mem.Samples == 0 {
		add("7.2-5", "外壳总内存", false, "没有采到任何内存样本")
	} else {
		ok := o.mem.PeakOK && (!o.mem.TrendApplicable || o.mem.TrendOK)
		rs = append(rs, result{"7.2-5", "外壳总内存（进程树合计）：峰值 ≤ 200 MB；末小时均值 ≤ 第二个半小时的 120%", statusOf(ok), o.mem.Summary() + "；指标 " + o.memMetric + fmt.Sprintf("；中位数 %.1f MB", o.memMedianMB)})
		if !o.mem.TrendApplicable {
			rs = append(rs, result{"7.2-5-trend", "内存趋势（泄漏）判定", info, "本次运行时长不足，趋势判定未做（不是通过）：" + o.mem.Note})
		}
	}
	return finish(rs, o)
}

func statusOf(ok bool) status {
	if ok {
		return pass
	}
	return fail
}

func finish(rs []result, o observed) []result {
	if !o.recordOnly {
		return rs
	}
	for i := range rs {
		if rs[i].st == fail {
			rs[i].st = info
			rs[i].detail = "（--record-only：记录而不判定）" + rs[i].detail
		}
	}
	return rs
}

func failed(rs []result) int {
	n := 0
	for _, r := range rs {
		if r.st == fail {
			n++
		}
	}
	return n
}

func table(title string, rs []result) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "### %s\n\n| 编号 | 检查 | 结果 | 说明 |\n|---|---|---|---|\n", title)
	cell := strings.NewReplacer("|", "\\|", "\r\n", " ", "\n", " ")
	for _, r := range rs {
		fmt.Fprintf(&sb, "| %s | %s | %s | %s |\n", r.id, r.name, r.st, cell.Replace(r.detail))
	}
	return sb.String()
}

// modeDetail 拼 7.2-mode 一行的说明：只写有内容的部分（wails 模式没有回环入口的 Sec-Fetch 记录）。
func modeDetail(o observed) string {
	parts := []string{fmt.Sprintf("proxy-mode=%s", o.mode), fmt.Sprintf("页面源 %q", o.pageOrigin)}
	if o.loopbackSecFetch != "" {
		parts = append(parts, o.loopbackSecFetch)
	}
	return strings.Join(append(parts, fmt.Sprintf("UA %q", o.userAgent)), "；")
}
