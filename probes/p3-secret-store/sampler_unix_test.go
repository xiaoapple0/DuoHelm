//go:build !windows

package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 采样器必须真的能在进程表里看到“密钥值在命令行里”：起一个命令行带标记的睡眠者，采样应命中。
func TestSamplerFindsMarkerInArgv(t *testing.T) {
	smp := startSampler(os.Getpid(), leakNeedles(testMarker))
	cmd := exec.Command(selfExeForSampler(t), "-test.run=^$", "go-keyring-base64:"+"UDNMS2RlYWRiZWVm", testMarker)
	cmd.Env = append(os.Environ(), envRole+"=sleeper")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	deadline := time.Now().Add(5 * time.Second)
	var hits []string
	for time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
		smp.mu.Lock()
		hits = append([]string(nil), smp.hits...)
		smp.mu.Unlock()
		if len(hits) > 0 {
			break
		}
	}
	got, _, rounds := smp.stop()
	if len(got) == 0 || rounds == 0 {
		t.Fatalf("采样器没有发现命令行里的标记：hits=%v rounds=%d", got, rounds)
	}
	if !strings.Contains(got[0], testMarker) {
		t.Errorf("命中的命令行不含标记：%s", got[0])
	}
}

func TestSamplerQuietWhenNoLeak(t *testing.T) {
	smp := startSampler(os.Getpid(), leakNeedles("P3LKzzzzzzzz"))
	time.Sleep(300 * time.Millisecond)
	hits, _, rounds := smp.stop()
	if len(hits) != 0 || rounds == 0 {
		t.Errorf("没有泄漏时不应有命中：hits=%v rounds=%d", hits, rounds)
	}
}

func selfExeForSampler(t *testing.T) string {
	t.Helper()
	return selfExe(t)
}
