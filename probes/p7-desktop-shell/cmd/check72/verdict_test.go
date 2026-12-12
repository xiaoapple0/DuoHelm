package main

import (
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/memsample"
)

// good 是一次完全合规的 20 分钟运行的观测。
func good() observed {
	return observed{
		mode: "loopback", duration: 20 * time.Minute, interval: time.Second, crashAfter: 7 * time.Minute,
		reports: 200, tokenVisible: false, crossorigin: map[string]any{"blocked": true, "results": "…"},
		drops: 5, effective: 5, spawns: 3,
		stats: map[string]any{
			"state": "streaming", "liveEvents": 1100.0, "replayed": 10.0, "latencyP95Ms": 4.0, "latencyP50Ms": 1.0, "latencyMaxMs": 20.0, "orderViolations": 0.0,
			"gaps": 0.0, "missing": 0.0, "sameOutages": 5.0, "newInstances": 2.0, "newOutages": 2.0, "maxNewOutageMs": 6000.0, "reconnects": 8.0,
		},
		mem: memsample.Verdict{Samples: 5, Peak: 120 << 20, PeakOK: true}, memMetric: "pss",
	}
}

func byID(rs []result, id string) result {
	for _, r := range rs {
		if r.id == id {
			return r
		}
	}
	return result{id: id, st: "缺失"}
}

func TestVerdictAllPass(t *testing.T) {
	rs := verdict(good())
	if failed(rs) != 0 {
		t.Fatalf("合规的运行不应有 FAIL: %+v", rs)
	}
	if byID(rs, "7.2-5-trend").st != info {
		t.Fatalf("20 分钟的运行必须明说趋势判定没做: %+v", byID(rs, "7.2-5-trend"))
	}
}

// 每个门槛被单独破坏时，必须有对应编号的 FAIL（防止判定函数对某一项放水）。
func TestVerdictEachGateCanFail(t *testing.T) {
	cases := map[string]func(*observed){
		"7.2-1a": func(o *observed) { o.stats["liveEvents"] = 3.0; o.stats["replayed"] = 0.0 },
		"7.2-1b": func(o *observed) { o.stats["latencyP95Ms"] = 501.0 },
		"7.2-1c": func(o *observed) { o.stats["orderViolations"] = 1.0 },
		"7.2-2":  func(o *observed) { o.tokenVisible = true },
		"7.2-3":  func(o *observed) { o.crossorigin = map[string]any{"blocked": false} },
		"7.2-4a": func(o *observed) { o.stats["gaps"] = 1.0 },
		"7.2-4b": func(o *observed) { o.stats["maxNewOutageMs"] = 35001.0 },
		"7.2-5":  func(o *observed) { o.mem.PeakOK = false },
	}
	for id, mutate := range cases {
		o := good()
		mutate(&o)
		if byID(verdict(o), id).st != fail {
			t.Errorf("%s: 破坏门槛后应为 FAIL，得到 %+v", id, byID(verdict(o), id))
		}
	}
}

func TestVerdictNoReportOrNoCrashEvidenceFails(t *testing.T) {
	o := good()
	o.stats = nil
	if failed(verdict(o)) == 0 {
		t.Fatal("没有任何页面上报必须失败")
	}
	o = good()
	o.spawns = 1 // 外壳从没重新拉起过内核，页面却说有 2 个新实例：对不上
	if byID(verdict(o), "7.2-4b").st != fail {
		t.Fatal("页面记录的新实例与外壳拉起次数对不上必须失败")
	}
	o = good()
	o.stats["newInstances"] = 0.0 // 崩溃发生了（拉起 3 次），页面却一个新实例都没记到
	if byID(verdict(o), "7.2-4b").st != fail {
		t.Fatal("崩溃后页面没记到新实例必须失败")
	}
	o = good()
	o.mem = memsample.Verdict{}
	if byID(verdict(o), "7.2-5").st != fail {
		t.Fatal("没有内存样本必须失败")
	}
}

func TestRecordOnlyDowngradesFailuresButKeepsThem(t *testing.T) {
	o := good()
	o.recordOnly = true
	o.stats["liveEvents"], o.stats["replayed"] = 0.0, 0.0
	delete(o.stats, "latencyP95Ms")
	rs := verdict(o)
	if failed(rs) != 0 {
		t.Fatalf("record-only 不应有 FAIL: %+v", rs)
	}
	if r := byID(rs, "7.2-1a"); r.st != info || r.detail == "" {
		t.Fatalf("被降级的项必须保留原始说明: %+v", r)
	}
}

// 页面源与 UA 是各平台 Wails 资源处理器源地址、WebView 版本的实测记录，必须出现在 7.2-mode 一行里。
func TestVerdictRecordsPageOriginAndUserAgent(t *testing.T) {
	o := good()
	o.pageOrigin, o.userAgent = "http://wails.localhost", "Mozilla/5.0 Edg/158"
	d := byID(verdict(o), "7.2-mode").detail
	for _, want := range []string{"http://wails.localhost", "Mozilla/5.0 Edg/158"} {
		if !strings.Contains(d, want) {
			t.Fatalf("7.2-mode 应记录 %q: %s", want, d)
		}
	}
}

func TestVerdictModeDetailHasNoEmptySegments(t *testing.T) {
	o := good()
	o.mode, o.pageOrigin, o.userAgent, o.loopbackSecFetch = "wails", "wails://localhost", "UA-x", ""
	if d := byID(verdict(o), "7.2-mode").detail; strings.Contains(d, "；；") || strings.HasSuffix(strings.TrimSpace(d), "；") {
		t.Fatalf("没有回环入口记录时不应留下空段落: %q", d)
	}
}
