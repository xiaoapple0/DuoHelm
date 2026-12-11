package shellcore

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/mockdaemon"
)

// 测试二进制自我重入，扮演几种角色，这样测试不需要启动 go 子进程去编译 mock-daemon：
//   - daemon：就是 mock-daemon（Run 的参数原样取自命令行）；
//   - exit1：启动即退出，模拟拉起失败；
//   - shell：假外壳，只做 EnsureDaemon 然后挂着，供脱离测试（POSIX 的 SIGHUP、Windows 的 Job）使用。
const roleEnv = "P7_TEST_ROLE"

func TestMain(m *testing.M) {
	switch os.Getenv(roleEnv) {
	case "daemon":
		args := os.Args[1:]
		if err := mockdaemon.Run(append(args, "--max-lifetime=2m"), os.Stderr); err != nil { // 兜底：测试异常中断也不留残留
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	case "sleep": // 拉起后既不退出也不写状态文件：记下自己的 pid 供测试清理，最多活 30 秒兜底
		dir := os.Args[len(os.Args)-1] // 最后一个参数就是 --state-dir 的值
		_ = os.WriteFile(filepath.Join(dir, "sleeper.pid"), []byte(strconv.Itoa(os.Getpid())), 0o600)
		time.Sleep(30 * time.Second)
		os.Exit(0)
	case "exit1":
		os.Exit(1)
	case "shell":
		runFakeShell()
		return
	}
	os.Exit(m.Run())
}

func runFakeShell() {
	dir := os.Getenv("P7_TEST_STATE_DIR")
	_, err := EnsureDaemon(context.Background(), Config{
		StateDir: dir, DaemonBin: os.Args[0], Env: []string{roleEnv + "=daemon"}, Log: NewEventLog(dir),
	})
	if err != nil {
		os.Exit(3)
	}
	time.Sleep(2 * time.Minute) // 等测试把它杀掉（SIGHUP / 关闭 Job）；超时自退兜底
	os.Exit(0)
}

// testConfig 返回以测试二进制为 daemon 的配置，并在测试结束前停掉所有拉起的内核。
func testConfig(t *testing.T) Config {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { stopDaemon(t, dir) })
	return Config{StateDir: dir, DaemonBin: os.Args[0], Env: []string{roleEnv + "=daemon"}, Log: NewEventLog(dir), Ready: 20 * time.Second}
}

// stopDaemon 强杀状态文件指向的内核并等到它拒绝连接（Windows 上进程持有日志文件，不退出就删不掉临时目录）。
func stopDaemon(t *testing.T, dir string) {
	t.Helper()
	st, err := apistate.Read(dir)
	if err != nil {
		return
	}
	if p, err := os.FindProcess(st.PID); err == nil {
		_ = p.Kill()
		_ = p.Release()
	}
	waitRefused(t, st)
}

func waitRefused(t *testing.T, st apistate.State) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := Probe(context.Background(), st); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("内核 pid=%d 在 15 秒内仍可连接，未能清理", st.PID)
}

// events 读回事件日志里所有记录。
func events(t *testing.T, dir string) []map[string]any {
	t.Helper()
	return readEvents(t, dir)
}
