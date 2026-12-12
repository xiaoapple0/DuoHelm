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
