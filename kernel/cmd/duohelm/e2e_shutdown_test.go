package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 本文件是有序停机（Issue #87 P8.0）的真实二进制端到端测试：用与桌面外壳相同的脱离方式（Windows 的 DETACHED_PROCESS）
// 拉起 daemon 与真实的 sim-echo 插件，经 `duohelm shutdown` 停机，断言 daemon 干净退出、审计先 kernel.shutdown 后 kernel.stop、
// 状态文件消失、插件进程树无残留。全程离线、只用沙箱里的临时目录。

// processTree 返回 root 的全部后代进程 pid（不含 root）。
// Windows 用 PowerShell 读 Win32_Process，其他平台用 ps；取不到进程表时让测试失败（不能把“什么都没测到”当作无残留）。
func processTree(t *testing.T, root int) []int {
	t.Helper()
	var out []byte
	var err error
	if runtime.GOOS == "windows" {
		out, err = exec.Command("powershell", "-NoProfile", "-NonInteractive", "-Command",
			`Get-CimInstance Win32_Process | ForEach-Object { "$($_.ProcessId) $($_.ParentProcessId)" }`).Output()
	} else {
		out, err = exec.Command("ps", "-axo", "pid=,ppid=").Output()
	}
	if err != nil {
		t.Fatalf("读取进程表失败: %v", err)
	}
	children := map[int][]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		if e1 != nil || e2 != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
	}
	var tree []int
	queue := []int{root}
	for len(queue) > 0 {
		p := queue[0]
		queue = queue[1:]
		for _, c := range children[p] {
			if c != root {
				tree = append(tree, c)
				queue = append(queue, c)
			}
		}
	}
	return tree
}

func TestShutdownCLIEndToEnd(t *testing.T) {
	pluginsDir, err := filepath.Abs("../../../plugins")
	if err != nil {
		t.Fatal(err)
	}
	py := filepath.Join(pluginsDir, "sim-echo", ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		py = filepath.Join(pluginsDir, "sim-echo", ".venv", "Scripts", "python.exe")
	}
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 task py:sync-plugins", err)
	}
	bin, _ := e2eBinaries(t) // 必须在 testsandbox.New 之前：构建需要宿主的 Go 环境
	sb := testsandbox.New(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	dataDir := filepath.Join(sb.Root, "data")

	cli := func(args ...string) (stdout, stderr string, code int) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, append([]string{"--data-dir", dataDir}, args...)...)
		var so, se bytes.Buffer
		cmd.Stdout, cmd.Stderr = &so, &se
		err := cmd.Run()
		var ee *exec.ExitError
		switch {
		case err == nil:
			return so.String(), se.String(), 0
		case errors.As(err, &ee):
			return so.String(), se.String(), ee.ExitCode()
		}
		t.Fatalf("运行 duohelm %v: %v", args, err)
		return
	}

	// 没有 daemon 时：退出码 3（无法连接内核），不写任何东西。
	if _, stderr, code := cli("shutdown"); code != 3 {
		t.Fatalf("内核未运行时 shutdown 退出码 = %d，期望 3（%s）", code, stderr)
	}

	logPath := filepath.Join(sb.Root, "daemon.log")
	logf, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logf.Close() }()
	cmd := exec.Command(bin, "daemon", "--plugins-dir", pluginsDir, "--data-dir", dataDir, "--runtime-dir", sb.Tmp)
	cmd.Stdout, cmd.Stderr = logf, logf
	detachDaemon(cmd)
	daemon, err := sb.Start(cmd)
	if err != nil {
		t.Fatalf("启动 daemon: %v", err)
	}
	daemonLog := func() string { b, _ := os.ReadFile(logPath); return string(b) }

	// 等 sim-echo 进入 active（真实的插件进程已握手）。
	deadline := time.Now().Add(120 * time.Second)
	for active := false; !active; {
		select {
		case <-daemon.Done():
			t.Fatalf("daemon 过早退出: %v\n%s", daemon.Wait(), daemonLog())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("120 秒内 sim-echo 没有进入 active\n%s", daemonLog())
		}
		if out, _, code := cli("--json", "plugin", "list"); code == 0 {
			var doc struct {
				Plugins []struct{ Name, State string } `json:"plugins"`
			}
			if json.Unmarshal([]byte(out), &doc) == nil {
				for _, p := range doc.Plugins {
					active = active || (p.Name == "sim-echo" && p.State == "PLUGIN_STATE_ACTIVE")
				}
			}
		}
		if !active {
			time.Sleep(200 * time.Millisecond)
		}
	}
	pluginPIDs := processTree(t, daemon.Cmd.Process.Pid)
	if len(pluginPIDs) == 0 {
		t.Fatalf("daemon 有 active 的插件却没有任何后代进程：测量失效\n%s", daemonLog())
	}
	t.Cleanup(func() { // 测试失败时的兜底，避免遗留进程
		for _, pid := range pluginPIDs {
			if pidAlive(pid) {
				if runtime.GOOS == "windows" {
					_ = exec.Command("taskkill", "/F", "/T", "/PID", strconv.Itoa(pid)).Run()
				} else if p, err := os.FindProcess(pid); err == nil {
					_ = p.Kill()
				}
			}
		}
	})

	// 参数不合法被内核拒绝（不停机）。
	if _, stderr, code := cli("shutdown", "--reason", "a\nb"); code != 1 {
		t.Fatalf("含控制字符的 reason 退出码 = %d，期望 1（%s）", code, stderr)
	}
	if _, err := apistate.Read(dataDir); err != nil {
		t.Fatalf("被拒绝的 shutdown 不得让 daemon 停机: %v", err)
	}

	stdout, stderr, code := cli("--json", "shutdown", "--reason", "端到端停机", "--wait", "90s")
	if code != 0 {
		t.Fatalf("duohelm shutdown 退出码 %d: %s\n%s", code, stderr, daemonLog())
	}
	var res struct {
		Accepted, AlreadyInProgress, Stopped bool
	}
	var raw map[string]bool
	if err := json.Unmarshal([]byte(stdout), &raw); err != nil {
		t.Fatalf("--json 输出不是 JSON: %v\n%s", err, stdout)
	}
	res.Accepted, res.AlreadyInProgress, res.Stopped = raw["accepted"], raw["already_in_progress"], raw["stopped"]
	if !res.Accepted || res.AlreadyInProgress || !res.Stopped {
		t.Errorf("shutdown 输出 = %s，期望 accepted 且 stopped", stdout)
	}

	// 退出后：状态文件消失、daemon 进程干净退出（退出码 0）、插件进程树无残留。
	if _, err := apistate.Read(dataDir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Errorf("停机后 api.json 应已消失: %v", err)
	}
	select {
	case <-daemon.Done():
		if err := daemon.Wait(); err != nil {
			t.Errorf("daemon 应以退出码 0 退出: %v\n%s", err, daemonLog())
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("shutdown 返回后 30 秒 daemon 进程仍未退出\n%s", daemonLog())
	}
	for _, pid := range pluginPIDs {
		for end := time.Now().Add(10 * time.Second); pidAlive(pid) && time.Now().Before(end); {
			time.Sleep(20 * time.Millisecond)
		}
		if pidAlive(pid) {
			t.Errorf("停机后插件相关进程 %d 仍然存活", pid)
		}
	}

	// 审计：kernel.shutdown（actor user，带 reason 与 client = cli）先于 kernel.stop，且各一条；被拒绝的请求没有留下审计。
	rows := readAudit(t, dataDir)
	var shutdownSeq, stopSeq int64
	var nShutdown int
	for _, r := range rows {
		switch r.Action {
		case "kernel.shutdown":
			nShutdown++
			shutdownSeq = r.Seq
			if r.Actor != "user" || r.Payload["reason"] != "端到端停机" || r.Payload["client"] != "cli" {
				t.Errorf("kernel.shutdown 审计 = %+v", r)
			}
		case "kernel.stop":
			stopSeq = r.Seq
			if r.Payload["reason"] != "shutdown" {
				t.Errorf("kernel.stop 审计 = %+v", r)
			}
		}
	}
	if nShutdown != 1 || stopSeq == 0 || shutdownSeq >= stopSeq {
		t.Errorf("审计应恰有一条 kernel.shutdown 且先于 kernel.stop：shutdown 条数 %d，seq %d / %d", nShutdown, shutdownSeq, stopSeq)
	}
}

// 进程内：Shutdown RPC 与取消 ctx（SIGTERM）走同一条停机路径，daemon 正常返回 nil，kernel.stop 的 reason 一致；
// 再次调用（daemon 已停）得到“无法连接”，而不是挂起。
func TestDaemonShutdownRPCSameAsSignal(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "stub", manifestFor("cn.duohelm.test.stub"))
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: root, DataDir: dataDir})
	c := cliClient(t, h)
	ctx := context.Background()
	resp, err := c.Shutdown(ctx, connect.NewRequest(&kernelv1.ShutdownRequest{Reason: "rpc 停机", UpdateToVersion: "9.9.9", ArtifactSha256: strings.Repeat("ab", 32)}))
	if err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if resp.Msg.GetAlreadyInProgress() {
		t.Error("首次 Shutdown 不应是 already_in_progress")
	}
	select {
	case err := <-h.done:
		h.done <- err
		if err != nil {
			t.Fatalf("Shutdown 触发的停机应与信号停机一样返回 nil: %v", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Shutdown 后 60 秒 daemon 仍未退出")
	}
	if _, err := apistate.Read(dataDir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Errorf("停机后 api.json 应已消失: %v", err)
	}
	var sd, stop *auditRow
	rows := readAudit(t, dataDir)
	for i := range rows {
		switch rows[i].Action {
		case "kernel.shutdown":
			sd = &rows[i]
		case "kernel.stop":
			stop = &rows[i]
		}
	}
	if sd == nil || stop == nil || sd.Seq >= stop.Seq {
		t.Fatalf("应有 kernel.shutdown 先于 kernel.stop：%+v / %+v", sd, stop)
	}
	if sd.Payload["update_to_version"] != "9.9.9" || sd.Payload["artifact_sha256"] != strings.Repeat("ab", 32) || sd.Payload["reason"] != "rpc 停机" {
		t.Errorf("kernel.shutdown 应带更新追溯字段: %+v", sd.Payload)
	}
	if stop.Payload["reason"] != "shutdown" {
		t.Errorf("kernel.stop 的 reason = %v，期望与信号停机相同的 shutdown", stop.Payload["reason"])
	}
	// daemon 已停：再次调用得到“无法连接”（Unavailable），而不是挂起。
	again, cancelAgain := context.WithTimeout(ctx, 10*time.Second)
	defer cancelAgain()
	if _, err := c.Shutdown(again, connect.NewRequest(&kernelv1.ShutdownRequest{})); connect.CodeOf(err) != connect.CodeUnavailable {
		t.Errorf("daemon 停机后再次 Shutdown 应得到 Unavailable，实际 %v", err)
	}
}
