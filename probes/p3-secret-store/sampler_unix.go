//go:build !windows

package main

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// sampler 在子进程运行期间反复采样系统进程表，查找被测候选把密钥值带上命令行的证据。
// 采样是佐证而不是证明：短命的子进程可能恰好没被采到，所以结论还要结合锁定版本的源码证据（见 README）。
type sampler struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	hits   []string
	seen   map[string]bool // 观察到的、非本探针的子进程命令行（不含密钥值的部分才会被记录）
	rounds int
}

// startSampler 开始采样；needles 是泄漏判据（见 leakNeedles）。
func startSampler(_ int, needles []string) *sampler {
	ctx, cancel := context.WithCancel(context.Background())
	s := &sampler{cancel: cancel, seen: map[string]bool{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for ctx.Err() == nil {
			out, err := exec.CommandContext(ctx, "ps", "-axww", "-o", "pid=,args=").Output()
			if err != nil {
				time.Sleep(5 * time.Millisecond)
				continue
			}
			s.mu.Lock()
			s.rounds++
			for _, line := range bytes.Split(out, []byte("\n")) {
				l := string(line)
				if strings.Contains(l, " ps -axww ") || strings.TrimSpace(l) == "" {
					continue
				}
				leaked := false
				for _, n := range needles {
					if strings.Contains(l, n) {
						s.hits = append(s.hits, shorten(strings.TrimSpace(l), 160))
						leaked = true
						break
					}
				}
				if !leaked && (strings.Contains(l, "/usr/bin/security") || strings.Contains(l, " security ") || strings.Contains(l, "dbus-launch") || strings.Contains(l, "secret-tool")) {
					if f := strings.Fields(l); len(f) > 1 {
						s.seen[shorten(strings.Join(f[1:], " "), 120)] = true
					}
				}
			}
			s.mu.Unlock()
		}
	}()
	return s
}

// stop 结束采样并返回（命中的命令行、观察到的相关子进程命令行、采样轮数）。
func (s *sampler) stop() (hits []string, seen []string, rounds int) {
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.seen {
		seen = append(seen, k)
	}
	return s.hits, seen, s.rounds
}
