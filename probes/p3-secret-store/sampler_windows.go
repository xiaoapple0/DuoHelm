//go:build windows

package main

import (
	"context"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 上的三个候选都是 syscall 直连凭据管理器，没有子进程。这里用 Toolhelp 快照采样子进程的所有后代，
// 看到任何后代进程都记录下来（说明它不是纯 syscall）；命令行读取需要读对方的 PEB，不在本探针范围，故只记录进程名。
type sampler struct {
	cancel context.CancelFunc
	wg     sync.WaitGroup
	mu     sync.Mutex
	seen   map[string]bool
	rounds int
}

func startSampler(rootPID int, _ []string) *sampler {
	ctx, cancel := context.WithCancel(context.Background())
	s := &sampler{cancel: cancel, seen: map[string]bool{}}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for ctx.Err() == nil {
			names := descendants(uint32(rootPID))
			s.mu.Lock()
			s.rounds++
			for _, n := range names {
				s.seen[n] = true
			}
			s.mu.Unlock()
			time.Sleep(2 * time.Millisecond)
		}
	}()
	return s
}

func descendants(root uint32) []string {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(snap) //nolint:errcheck
	parent := map[uint32]uint32{}
	name := map[uint32]string{}
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return nil
	}
	for {
		parent[pe.ProcessID] = pe.ParentProcessID
		name[pe.ProcessID] = windows.UTF16ToString(pe.ExeFile[:])
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	var out []string
	for pid := range parent {
		for p, depth := parent[pid], 0; p != 0 && depth < 16; p, depth = parent[p], depth+1 {
			if p == root {
				out = append(out, name[pid])
				break
			}
		}
	}
	return out
}

func (s *sampler) stop() (hits []string, seen []string, rounds int) {
	s.cancel()
	s.wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.seen {
		seen = append(seen, k)
	}
	return nil, seen, s.rounds
}
