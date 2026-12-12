package memsample

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if os.Getenv("MEMSAMPLE_TEST_ROLE") == "sleep" { // 自我重入扮演子进程：不启动 go 子进程
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestDescendants(t *testing.T) {
	procs := []procInfo{{pid: 1, ppid: 0}, {pid: 10, ppid: 1}, {pid: 11, ppid: 10}, {pid: 12, ppid: 10}, {pid: 20, ppid: 2}, {pid: 30, ppid: 30}, {pid: 31, ppid: 32}, {pid: 32, ppid: 31}}
	got := descendants(procs, 10)
	if len(got) != 3 || got[0] != 10 {
		t.Fatalf("10 的进程树应是 {10,11,12}: %v", got)
	}
	if d := descendants(procs, 31); len(d) != 2 { // ppid 成环不能死循环
		t.Fatalf("成环的进程表应只返回 {31,32}: %v", d)
	}
	if d := descendants(procs, 999); d != nil {
		t.Fatalf("根不存在应返回空: %v", d)
	}
}

func TestTreeIncludesChildProcess(t *testing.T) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "MEMSAMPLE_TEST_ROLE=sleep")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	var withChild Sample
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := Tree(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		if s.Procs >= 2 {
			withChild = s
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("进程树里应包含子进程: %+v", s)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if withChild.Bytes == 0 || withChild.Metric == "" {
		t.Fatalf("%+v", withChild)
	}
	if _, err := Tree(1 << 30); err == nil {
		t.Fatal("不存在的进程应报错")
	}
}

func mk(start time.Time, min int, mb uint64) Sample {
	return Sample{At: start.Add(time.Duration(min) * time.Minute), Bytes: mb << 20}
}

func TestEvaluatePeakAndTrend(t *testing.T) {
	start := time.Now()
	var flat, leak []Sample
	for m := 0; m <= 330; m += 5 {
		flat = append(flat, mk(start, m, 150))
		leak = append(leak, mk(start, m, uint64(100+m/3))) // 持续线性增长
	}
	v := Evaluate(flat, start, 330*time.Minute)
	if !v.PeakOK || !v.TrendApplicable || !v.TrendOK {
		t.Fatalf("平稳的 150 MB 应通过: %+v", v)
	}
	v = Evaluate(leak, start, 330*time.Minute)
	if !v.TrendApplicable || v.TrendOK {
		t.Fatalf("线性增长应判为疑似泄漏: %+v", v)
	}
	if v.PeakOK {
		t.Fatalf("峰值 %d MB 应超过 200 MB 上限", v.Peak>>20)
	}
	spike := append([]Sample{}, flat...)
	spike[10].Bytes = 201 << 20
	if Evaluate(spike, start, 330*time.Minute).PeakOK {
		t.Fatal("单个样本超过 200 MB 也应判峰值不通过")
	}
}

func TestEvaluateNotApplicableIsNotPass(t *testing.T) {
	start := time.Now()
	short := []Sample{mk(start, 0, 100), mk(start, 5, 100), mk(start, 10, 100)}
	v := Evaluate(short, start, 20*time.Minute)
	if v.TrendApplicable || v.Note == "" {
		t.Fatalf("20 分钟的运行不能判趋势，必须说明原因: %+v", v)
	}
	if v := Evaluate(nil, start, 3*time.Hour); v.PeakOK {
		t.Fatal("没有任何样本不能判峰值通过")
	}
	sparse := []Sample{mk(start, 0, 100), mk(start, 45, 100), mk(start, 150, 100)}
	if v := Evaluate(sparse, start, 3*time.Hour); v.TrendApplicable {
		t.Fatalf("窗口内样本不足不能判趋势: %+v", v)
	}
}

func TestParseFootprint(t *testing.T) {
	cases := []struct {
		name, out string
		want      uint64
		ok        bool
	}{
		{"MB", "======\nSafari [1234]: 64-bit    Footprint: 76 MB (16384 bytes per page)\n======\n", 76 << 20, true},
		{"KB", "x [1]: 64-bit    Footprint: 8200 KB (16384 bytes per page)", 8200 << 10, true},
		{"带小数", "x [1]: 64-bit    Footprint: 1.5 GB (16384 bytes per page)", uint64(1.5 * (1 << 30)), true},
		{"取第一处", "a Footprint: 10 MB (x)\nb Footprint: 20 MB (x)", 10 << 20, true},
		{"工具报错", "footprint: error: no such process", 0, false},
		{"没有单位", "Footprint: 76 (16384 bytes per page)", 0, false},
		{"空输出", "", 0, false},
	}
	for _, c := range cases {
		got, ok := parseFootprint(c.out)
		if ok != c.ok || got != c.want {
			t.Errorf("%s：parseFootprint = (%d, %v)，应为 (%d, %v)", c.name, got, ok, c.want, c.ok)
		}
	}
}

// 采样必须按进程拆分记录，且各进程之和等于合计。
func TestTreeReportsPerProcessDetail(t *testing.T) {
	s, err := Tree(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	var sum uint64
	for _, p := range s.Detail {
		sum += p.Bytes
	}
	if len(s.Detail) != s.Procs || sum != s.Bytes || s.Detail[0].PID != os.Getpid() {
		t.Fatalf("Detail 与合计不一致：procs=%d detail=%d sum=%d bytes=%d", s.Procs, len(s.Detail), sum, s.Bytes)
	}
}

func TestWithRSSFallback(t *testing.T) {
	fail := func(procInfo) (uint64, string, error) { return 0, "", os.ErrNotExist }
	ok := func(procInfo) (uint64, string, error) { return 7, "pss", nil }
	if b, m, err := withRSSFallback(procInfo{rss: 99}, fail); err != nil || b != 99 || m != rssFallbackMetric {
		t.Errorf("首选指标失败时应退回 RSS 并注明: %d %q %v", b, m, err)
	}
	if b, m, err := withRSSFallback(procInfo{rss: 99}, ok); err != nil || b != 7 || m != "pss" {
		t.Errorf("首选指标成功时不能用 RSS: %d %q %v", b, m, err)
	}
	if _, _, err := withRSSFallback(procInfo{}, fail); err == nil {
		t.Error("首选指标与 RSS 都没有时必须报错，不能当成 0 字节")
	}
}

// 度量不带 WebView 的进程（mock-daemon）时不能并入按进程名归入的 WebView 进程：macOS 上外壳仍在运行时，
// 并入会把外壳的 WebKit XPC 进程算进内核（7.4-5 曾因此记成 47.5 MB）。extra 为 nil 时只算真实的进程树。
func TestPickPIDsOnlyAddsExtraWhenAsked(t *testing.T) {
	procs := []procInfo{{pid: 10, ppid: 1}, {pid: 11, ppid: 10}, {pid: 90, ppid: 1, name: "com.apple.WebKit.WebContent"}}
	webview := func(_ []procInfo, already []int) []int {
		for _, p := range already {
			if p == 90 {
				return nil
			}
		}
		return []int{90}
	}
	if got := pickPIDs(procs, 10, nil); len(got) != 2 || got[0] != 10 || got[1] != 11 {
		t.Fatalf("不并入时应只有进程树 [10 11]，得到 %v", got)
	}
	if got := pickPIDs(procs, 10, webview); len(got) != 3 || got[2] != 90 {
		t.Fatalf("并入时应带上 90，得到 %v", got)
	}
	if got := pickPIDs(procs, 77, webview); got != nil {
		t.Fatalf("root 不存在时应返回空（不能只返回补充进程），得到 %v", got)
	}
}
