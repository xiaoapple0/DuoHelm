package main

import (
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"
)

const sampleSnapshot = `  1     0 /sbin/init
 100     1 duohelm-gateway --data-dir /x serve
 101   100 /plugins/sim-echo/.venv/bin/python -m duohelm_sim_echo
 102   101 /usr/bin/python3 helper
 200     1 sshd
garbage line
`

func TestParseSnapshot(t *testing.T) {
	ps, err := parseSnapshot(sampleSnapshot)
	if err != nil || len(ps) != 5 {
		t.Fatalf("ps=%v err=%v", ps, err)
	}
	if ps[2].PID != 101 || ps[2].PPID != 100 || ps[2].Cmd != "/plugins/sim-echo/.venv/bin/python -m duohelm_sim_echo" {
		t.Errorf("解析错误: %+v", ps[2])
	}
}

func TestParseSnapshotWindowsStyleAndEmptyCmd(t *testing.T) {
	ps, err := parseSnapshot("4 0 \r\n812 4 \"C:\\Program Files\\x.exe\" -a\r\n")
	if err != nil || len(ps) != 2 || ps[0].Cmd != "" || ps[1].Cmd != `"C:\Program Files\x.exe" -a` {
		t.Fatalf("ps=%+v err=%v", ps, err)
	}
}

func TestParseSnapshotUnparseableIsError(t *testing.T) {
	if _, err := parseSnapshot("not a snapshot\n\n"); err == nil {
		t.Fatal("全部不可解析必须报错，不能当作“没有进程”")
	}
}

func TestDescendants(t *testing.T) {
	ps, _ := parseSnapshot(sampleSnapshot)
	got := descendants(ps, 100)
	if len(got) != 2 || got[0].PID != 101 || got[1].PID != 102 {
		t.Fatalf("descendants = %+v", got)
	}
	if len(descendants(ps, 999)) != 0 {
		t.Fatal("不存在的根没有后代")
	}
}

func TestSurvivorsRequiresSamePIDAndCommand(t *testing.T) {
	ps, _ := parseSnapshot(sampleSnapshot)
	tracked := descendants(ps, 100)
	// 101 仍在且命令行一致 → 残留；102 的 pid 被无关进程复用（命令行不同）→ 不算残留。
	now := []procInfo{
		{PID: 101, PPID: 1, Cmd: "/plugins/sim-echo/.venv/bin/python -m duohelm_sim_echo"},
		{PID: 102, PPID: 1, Cmd: "something else"},
	}
	got := survivors(tracked, now)
	if len(got) != 1 || got[0].PID != 101 {
		t.Fatalf("survivors = %+v", got)
	}
	if len(survivors(tracked, nil)) != 0 {
		t.Fatal("全部退出时不应有残留")
	}
	if !strings.Contains(describe(got), "101") {
		t.Error("describe 应包含 pid")
	}
}

func TestIsolatedEnvRedirectsAndScrubs(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://x")
	t.Setenv("DUOHELM_SECRET", "x")
	t.Setenv("GIT_DIR", "x")
	t.Setenv("HOME", "/real/home")
	root := t.TempDir()
	// 在空的临时工作目录里调用：isolatedEnv 只能在 root 之下建目录，不得往当前工作目录写任何东西
	// （曾把 PYTHONDONTWRITEBYTECODE 的取值 "1" 当目录创建，在工作目录留下 ./1/）。
	cwd := t.TempDir()
	t.Chdir(cwd)
	env := isolatedEnv(root)
	if entries, err := os.ReadDir(cwd); err != nil || len(entries) != 0 {
		t.Errorf("isolatedEnv 污染了当前工作目录: entries=%v err=%v", entries, err)
	}
	if !slices.Contains(env, "PYTHONDONTWRITEBYTECODE=1") {
		t.Errorf("环境应含 PYTHONDONTWRITEBYTECODE=1: %v", env)
	}
	joined := "\n" + strings.Join(env, "\n") + "\n"
	for _, bad := range []string{"\nHTTP_PROXY=", "\nDUOHELM_SECRET=", "\nGIT_DIR=", "/real/home"} {
		if strings.Contains(joined, bad) {
			t.Errorf("环境里不应含 %q", bad)
		}
	}
	if !strings.Contains(joined, "\nHOME="+root) || !strings.Contains(joined, "\nTMPDIR="+root) {
		t.Errorf("HOME / TMPDIR 应被重定向到 %s:\n%s", root, joined)
	}
}

func TestProcStopForcesStubbornProcess(t *testing.T) {
	if os.Getenv("P6_HELPER_SLEEP") == "1" {
		time.Sleep(time.Minute)
		return
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := t.TempDir() + "/sleep.log"
	p, err := startProc("sleeper", log, append(os.Environ(), "P6_HELPER_SLEEP=1"), exe, "-test.run=TestProcStopForcesStubbornProcess")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := p.stop(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if !p.exited() || time.Since(start) > 30*time.Second {
		t.Fatalf("stop 后进程应已退出")
	}
}

func TestRunCLIReportsExitCode(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	_, _, code, err := runCLI(os.Environ(), 20*time.Second, exe, "-test.run=^$", "-no-such-flag")
	if err != nil || code == 0 {
		t.Fatalf("code=%d err=%v", code, err)
	}
	if _, _, _, err := runCLI(os.Environ(), time.Second, "definitely-not-a-binary-p6"); err == nil {
		t.Fatal("启动失败应返回 error")
	}
	_ = exec.ErrNotFound
}
