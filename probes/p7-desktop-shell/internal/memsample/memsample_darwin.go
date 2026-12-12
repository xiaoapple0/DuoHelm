//go:build darwin

package memsample

import (
	"context"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const defaultMetric = "rss(ps)"

// listProcs 用 ps 取全部进程的 pid、ppid、RSS（KB）与命令名。macOS 上没有 /proc。
func listProcs() ([]procInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	raw, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,ppid=,rss=,comm=").Output()
	if err != nil {
		return nil, err
	}
	var out []procInfo
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		rss, e3 := strconv.ParseUint(f[2], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		out = append(out, procInfo{pid: pid, ppid: ppid, rss: rss << 10, name: strings.Join(f[3:], " ")})
	}
	return out, nil
}

// extraProcs：WKWebView 的 WebContent / Networking / GPU 进程是 launchd 管理的 XPC 服务（ppid 通常是 1），
// 不在外壳的进程树里；只能按进程名归入。这在干净的 runner 上等于“外壳的 WebView 进程”，在装了 Safari 等的开发机上会多算。
func extraProcs(procs []procInfo, already []int) []int {
	have := map[int]bool{}
	for _, p := range already {
		have[p] = true
	}
	var out []int
	for _, p := range procs {
		if !have[p.pid] && strings.Contains(p.name, "com.apple.WebKit.") {
			out = append(out, p.pid)
		}
	}
	return out
}

func memBytes(p procInfo) (uint64, string, error) { return p.rss, defaultMetric, nil }
