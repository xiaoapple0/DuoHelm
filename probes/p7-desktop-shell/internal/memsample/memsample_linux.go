//go:build linux

package memsample

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const defaultMetric = "pss"

func listProcs() ([]procInfo, error) {
	dirs, err := filepath.Glob("/proc/[0-9]*")
	if err != nil {
		return nil, err
	}
	var out []procInfo
	for _, d := range dirs {
		raw, err := os.ReadFile(filepath.Join(d, "stat"))
		if err != nil {
			continue // 进程已退出
		}
		// 格式：pid (comm) state ppid …；comm 可含空格与括号，所以从最后一个 ')' 之后解析。
		s := string(raw)
		i, j := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if i < 0 || j < i {
			continue
		}
		fields := strings.Fields(s[j+1:])
		pid, err1 := strconv.Atoi(strings.TrimSpace(s[:i]))
		if len(fields) < 2 || err1 != nil {
			continue
		}
		ppid, err2 := strconv.Atoi(fields[1])
		if err2 != nil {
			continue
		}
		out = append(out, procInfo{pid: pid, ppid: ppid, name: s[i+1 : j]})
	}
	return out, nil
}

// extraProcs：WebKitGTK 的 WebProcess / NetworkProcess 是外壳的子进程，不需要按名字补充。
func extraProcs([]procInfo, []int) []int { return nil }

// memBytes 读 smaps_rollup 的 Pss；不可用（权限、内核太旧）时退回 /proc/<pid>/status 的 VmRSS，并在指标里注明。
func memBytes(p procInfo) (uint64, string, error) {
	if kb, ok := readKB(filepath.Join("/proc", strconv.Itoa(p.pid), "smaps_rollup"), "Pss:"); ok {
		return kb << 10, defaultMetric, nil
	}
	kb, ok := readKB(filepath.Join("/proc", strconv.Itoa(p.pid), "status"), "VmRSS:")
	if !ok {
		return 0, "", os.ErrNotExist
	}
	return kb << 10, "rss(smaps_rollup 不可用，退回 RSS)", nil
}

func readKB(path, key string) (uint64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if rest, ok := strings.CutPrefix(sc.Text(), key); ok {
			fs := strings.Fields(rest)
			if len(fs) == 0 {
				return 0, false
			}
			kb, err := strconv.ParseUint(fs[0], 10, 64)
			return kb, err == nil
		}
	}
	return 0, false
}
