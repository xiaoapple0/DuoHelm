// Package memsample 汇总“外壳进程及其全部 WebView 子进程”的内存，并按 Issue 7.2-5 的口径判定：
// 长流期间每 5 分钟采样一次；峰值 ≤ 200 MB；去掉前 30 分钟预热后，最后一小时的平均值不超过第二个半小时平均值的 120%。
//
// 口径（三平台各自的指标不同，见 README 的“测量口径”）：Windows 用 Private Working Set（任务管理器“内存”列同口径）；
// Linux 用 PSS（/proc/<pid>/smaps_rollup，不可用时退回 RSS 并在 Metric 里注明）；macOS 本探针用 ps 的 RSS 近似
// （Issue 7.4 指定的 Physical Footprint 留给 P7c 的正式测量脚本），且 WKWebView 的辅助进程是 XPC 服务、不是外壳的子进程，
// 只能按进程名归入（只适合干净的机器 / runner）。
package memsample

import (
	"fmt"
	"runtime"
	"sort"
	"time"
)

// PeakLimit 是 7.2-5 的内存峰值上限：200 MB，按 200×1024×1024 字节计。
const PeakLimit = 200 << 20

// Sample 是一次采样。
type Sample struct {
	At     time.Time
	Bytes  uint64
	Procs  int    // 计入的进程数
	Metric string // 本次实际使用的指标（回退时与默认不同）
}

type procInfo struct {
	pid, ppid int
	name      string
	rss       uint64 // 仅 macOS 的 ps 路径填充
}

// memoryOf 优先用枚举进程时已经取得的内存（macOS 的 ps 一次给出所有进程的 RSS），没有再按进程逐个读取。
func memoryOf(p procInfo) (uint64, string, error) {
	if p.rss > 0 {
		return p.rss, defaultMetric, nil
	}
	return memBytes(p)
}

// Tree 返回以 root 为根的进程树（含 root 自己）的内存合计。
func Tree(root int) (Sample, error) {
	procs, err := listProcs()
	if err != nil {
		return Sample{}, err
	}
	pids := descendants(procs, root)
	if len(pids) == 0 {
		return Sample{}, fmt.Errorf("进程 %d 不存在", root)
	}
	pids = append(pids, extraProcs(procs, pids)...)
	byPID := map[int]procInfo{}
	for _, p := range procs {
		byPID[p.pid] = p
	}
	s := Sample{At: time.Now(), Metric: defaultMetric}
	for _, pid := range pids {
		b, metric, err := memoryOf(byPID[pid])
		if err != nil {
			continue // 进程在枚举与读取之间退出：不计入，下一次采样自然更新
		}
		if metric != defaultMetric {
			s.Metric = metric
		}
		s.Bytes += b
		s.Procs++
	}
	if s.Procs == 0 {
		return Sample{}, fmt.Errorf("进程树 %v 全部无法读取内存", pids)
	}
	return s, nil
}

// descendants 返回 root 及其全部后代；root 不在列表里返回空。以 pid 去重，避免 ppid 复用造成的环。
func descendants(procs []procInfo, root int) []int {
	kids := map[int][]int{}
	exists := false
	for _, p := range procs {
		if p.pid == root {
			exists = true
		}
		if p.pid != p.ppid {
			kids[p.ppid] = append(kids[p.ppid], p.pid)
		}
	}
	if !exists {
		return nil
	}
	seen := map[int]bool{root: true}
	out := []int{root}
	for i := 0; i < len(out); i++ {
		for _, k := range kids[out[i]] {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

// Verdict 是对一组采样的判定。
type Verdict struct {
	Samples         int
	Peak            uint64
	PeakOK          bool
	TrendApplicable bool // 运行时长不足、或窗口内样本太少时不判定（不能把“没测”当成“通过”）
	SecondHalfAvg   float64
	LastHourAvg     float64
	TrendOK         bool
	Note            string
}

// Evaluate 按 Issue 口径判定。start 是长流开始时刻，total 是计划的总时长。
// 趋势判定要求总时长 ≥ 2 小时（最后一小时与第二个半小时不重叠）且两个窗口各至少 3 个样本。
func Evaluate(samples []Sample, start time.Time, total time.Duration) Verdict {
	v := Verdict{Samples: len(samples)}
	for _, s := range samples {
		if s.Bytes > v.Peak {
			v.Peak = s.Bytes
		}
	}
	v.PeakOK = len(samples) > 0 && v.Peak <= PeakLimit
	if total < 2*time.Hour {
		v.Note = fmt.Sprintf("总时长 %s 不足 2 小时，不判定“末小时 ≤ 第二个半小时均值的 120%%”", total)
		return v
	}
	avg := func(from, to time.Duration) (float64, int) {
		var sum float64
		n := 0
		for _, s := range samples {
			if d := s.At.Sub(start); d >= from && d < to {
				sum += float64(s.Bytes)
				n++
			}
		}
		if n == 0 {
			return 0, 0
		}
		return sum / float64(n), n
	}
	second, n2 := avg(30*time.Minute, time.Hour)
	last, nl := avg(total-time.Hour, total+time.Minute)
	if n2 < 3 || nl < 3 {
		v.Note = fmt.Sprintf("窗口内样本不足（第二个半小时 %d 个、最后一小时 %d 个，各需至少 3 个）", n2, nl)
		return v
	}
	v.TrendApplicable, v.SecondHalfAvg, v.LastHourAvg = true, second, last
	v.TrendOK = last <= second*1.2
	return v
}

// Summary 返回一行可读的汇总。
func (v Verdict) Summary() string {
	s := fmt.Sprintf("%d 个样本，峰值 %.1f MB（上限 %d MB）", v.Samples, float64(v.Peak)/(1<<20), PeakLimit>>20)
	if v.TrendApplicable {
		s += fmt.Sprintf("；第二个半小时均值 %.1f MB，最后一小时均值 %.1f MB（比值 %.2f，上限 1.20）", v.SecondHalfAvg/(1<<20), v.LastHourAvg/(1<<20), v.LastHourAvg/v.SecondHalfAvg)
	} else if v.Note != "" {
		s += "；" + v.Note
	}
	return s
}

// Median 返回样本字节数的中位数（报告用）。
func Median(samples []Sample) uint64 {
	if len(samples) == 0 {
		return 0
	}
	xs := make([]uint64, len(samples))
	for i, s := range samples {
		xs[i] = s.Bytes
	}
	sort.Slice(xs, func(i, j int) bool { return xs[i] < xs[j] })
	return xs[len(xs)/2]
}

// OS 返回运行平台，写进报告。
func OS() string { return runtime.GOOS }
