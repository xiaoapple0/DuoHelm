//go:build darwin

package memsample

import (
	"context"
	"errors"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const defaultMetric = "physical-footprint"

// listProcs 用 ps 取全部进程的 pid、ppid、RSS（KB，仅作 footprint 不可用时的回退）与命令名。macOS 上没有 /proc。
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

// memBytes 用 footprint 取 Physical Footprint（Activity Monitor“内存”列同口径）；取不到（权限、进程已退出、格式变了）时
// 返回错误（由 Tree 退回枚举时 ps 给出的 RSS 并在指标里注明），不把失败当成 0。
func memBytes(p procInfo) (uint64, string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "footprint", "-p", strconv.Itoa(p.pid)).Output(); err == nil || len(out) > 0 {
		if b, ok := parseFootprint(string(out)); ok {
			return b, defaultMetric, nil
		}
	}
	return 0, "", errors.New("footprint 取不到内存")
}
