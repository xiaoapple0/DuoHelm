//go:build windows

package main

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

// Windows 的采样器必须能看到后代进程：起一个睡眠者，采样应记录它的进程名。
func TestSamplerSeesDescendant(t *testing.T) {
	smp := startSampler(os.Getpid(), nil)
	cmd := exec.Command(selfExe(t), "-test.run=^$")
	cmd.Env = append(os.Environ(), envRole+"=sleeper")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		smp.mu.Lock()
		n := len(smp.seen)
		smp.mu.Unlock()
		if n > 0 {
			break
		}
	}
	_, seen, rounds := smp.stop()
	if len(seen) == 0 || rounds == 0 {
		t.Fatalf("采样器没有看到后代进程：seen=%v rounds=%d", seen, rounds)
	}
}

func TestSamplerQuietWithoutDescendants(t *testing.T) {
	smp := startSampler(os.Getpid(), nil)
	time.Sleep(200 * time.Millisecond)
	_, seen, rounds := smp.stop()
	if len(seen) != 0 || rounds == 0 {
		t.Errorf("没有后代进程时不应有记录：seen=%v rounds=%d", seen, rounds)
	}
}
