package main

import (
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/memsample"
)

func mem(bytes uint64) *memResult {
	return &memResult{sample: memsample.Sample{Bytes: bytes, Procs: 3, Metric: "pss"}, samples: 5}
}

func secs(xs ...float64) []time.Duration {
	var out []time.Duration
	for _, x := range xs {
		out = append(out, time.Duration(x*float64(time.Second)))
	}
	return out
}

func byID(rs []result, id string) result {
	for _, r := range rs {
		if r.id == id {
			return r
		}
	}
	return result{id: id, st: "缺失"}
}

func good() measurement {
	return measurement{
		runs: 5, errs: map[string]string{},
		pkgs: []pkgSize{{"a.exe", 10 << 20}},
		idle: mem(150 << 20), trayDestroy: mem(60 << 20), trayHide: mem(120 << 20),
		coldWarm: secs(1.1, 1.2, 1.3, 1.4, 1.5), coldSpawn: secs(3, 3, 3, 3, 3),
	}
}

func TestJudgeAllWithinThresholds(t *testing.T) {
	rs := judge(good())
	for _, id := range []string{"7.4-1", "7.4-2", "7.4-3", "7.4-4"} {
		if r := byID(rs, id); r.st != pass {
			t.Errorf("%s 应为 PASS: %+v", id, r)
		}
	}
	if r := byID(rs, "7.4-4s"); r.st != info { // 需拉起内核的冷启动只记录，不与阈值比较
		t.Errorf("7.4-4s 应为 INFO: %+v", r)
	}
	if r := byID(rs, "7.4-3h"); r.st != info || !strings.Contains(r.detail, "60.0 MB") {
		t.Errorf("7.4-3h 应记录隐藏与销毁的差异: %+v", r)
	}
	if n := failures(rs, true); n != 0 {
		t.Errorf("全部达标时不应有失败项: %d", n)
	}
}

// 阈值边界：刚好等于上限通过，多 1 字节 / 1 纳秒就超限。
func TestJudgeThresholdBoundaries(t *testing.T) {
	m := good()
	m.pkgs = []pkgSize{{"x", packageLimit}, {"y", packageLimit + 1}}
	m.idle, m.trayDestroy = mem(idleLimit), mem(trayLimit+1)
	m.coldWarm = []time.Duration{coldStartLimit, coldStartLimit, coldStartLimit, coldStartLimit + 1, coldStartLimit + 1}
	rs := judge(m)
	var pk []status
	for _, r := range rs {
		if r.id == "7.4-1" {
			pk = append(pk, r.st)
		}
	}
	if len(pk) != 2 || pk[0] != pass || pk[1] != over {
		t.Errorf("安装包边界不对: %v", pk)
	}
	if r := byID(rs, "7.4-2"); r.st != pass {
		t.Errorf("等于上限应通过: %+v", r)
	}
	if r := byID(rs, "7.4-3"); r.st != over {
		t.Errorf("超过上限 1 字节应为 OVER: %+v", r)
	}
	if r := byID(rs, "7.4-4"); r.st != pass { // 中位数恰为上限
		t.Errorf("冷启动中位数等于上限应通过: %+v", r)
	}
	m.coldWarm = []time.Duration{1, coldStartLimit + 1, coldStartLimit + 1, coldStartLimit + 1, 1}
	if r := byID(judge(m), "7.4-4"); r.st != over {
		t.Errorf("中位数超限应为 OVER（不能用平均数或最小值）: %+v", r)
	}
}

// 只测到“隐藏”、没测到“销毁”时，7.4-3h 不能被静默漏掉；隐藏场景读到 0 字节时不能除零出 NaN / Inf。
func TestJudgeTrayHideComparisonEdgeCases(t *testing.T) {
	m := good()
	m.trayDestroy = nil
	m.errs = map[string]string{"tray-destroy": "关窗没生效"}
	if r := byID(judge(m), "7.4-3h"); r.st != erred || !strings.Contains(r.detail, "关窗没生效") {
		t.Errorf("销毁没测成时 7.4-3h 应为 ERROR 并带原因: %+v", r)
	}
	z := good()
	z.trayHide = mem(0)
	if r := byID(judge(z), "7.4-3h"); strings.Contains(r.detail, "NaN") || strings.Contains(r.detail, "Inf") {
		t.Errorf("隐藏为 0 字节时不能出现 NaN / Inf: %+v", r)
	}
}

// 没测成绝不能当成通过：缺数据、样本不足一律 ERROR，并让退出码非 0；超阈值只在 enforce 时非 0。
func TestJudgeMissingDataIsErrorNotPass(t *testing.T) {
	m := good()
	m.idle, m.trayDestroy, m.trayHide = nil, nil, nil
	m.coldWarm = secs(1, 1, 1) // 5 次只测成 3 次
	m.errs = map[string]string{"idle": "窗口没出来", "cold-warm": "超时"}
	rs := judge(m)
	for _, id := range []string{"7.4-2", "7.4-3", "7.4-3h", "7.4-4"} {
		if r := byID(rs, id); r.st != erred {
			t.Errorf("%s 没测成应为 ERROR: %+v", id, r)
		}
	}
	if r := byID(rs, "7.4-2"); !strings.Contains(r.detail, "窗口没出来") {
		t.Errorf("ERROR 应带上原因: %+v", r)
	}
	if failures(rs, false) == 0 {
		t.Error("没测成必须让退出码非 0")
	}
	o := good()
	o.idle = mem(300 << 20)
	if failures(judge(o), false) != 0 || failures(judge(o), true) != 1 {
		t.Error("超阈值只应在 --enforce 时让退出码非 0")
	}
	if r := byID(judge(measurement{runs: 5, errs: map[string]string{}}), "7.4-1"); r.st != info {
		t.Errorf("没提供安装包时应 INFO 而非通过: %+v", r)
	}
}

func TestMedian(t *testing.T) {
	if m := median(secs(5, 1, 3)); m != 3*time.Second {
		t.Errorf("奇数个取中间值: %v", m)
	}
	if m := median(secs(4, 1, 3, 2)); m != 2500*time.Millisecond {
		t.Errorf("偶数个取中间两个的平均: %v", m)
	}
	if median(nil) != 0 {
		t.Error("空集合应为 0")
	}
}

// 外壳拉起的 mock-daemon 在进程表里是外壳的子进程，但不能计入外壳的内存合计。
func TestWithoutDaemonExcludesKernelFromTotal(t *testing.T) {
	s := memsample.Sample{Bytes: 90, Procs: 4, Metric: "pss", Detail: []memsample.ProcMem{
		{PID: 1, Name: "shell", Bytes: 10}, {PID: 2, Name: "mock-daemon", Bytes: 5},
		{PID: 3, Name: "WebKitWebProcess", Bytes: 50}, {PID: 4, Name: "/x/mock-daemon.exe", Bytes: 25},
	}}
	got := withoutDaemon(s)
	if got.Bytes != 60 || got.Procs != 2 || len(got.Detail) != 2 || got.Metric != "pss" {
		t.Fatalf("应只剩 shell 与 WebKitWebProcess（合计 60）: %+v", got)
	}
}
