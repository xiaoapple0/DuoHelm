package shellcore

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

func readEvents(t *testing.T, dir string) []map[string]any {
	t.Helper()
	evs, err := ReadEvents(dir)
	if err != nil {
		t.Fatal(err)
	}
	return evs
}

func count(evs []map[string]any, name string) int {
	n := 0
	for _, e := range evs {
		if e["event"] == name {
			n++
		}
	}
	return n
}

func TestEnsureSpawnsWhenNoStateFile(t *testing.T) {
	cfg := testConfig(t)
	res, err := EnsureDaemon(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Spawned || res.Reused || res.Stale || res.Method == "" {
		t.Fatalf("结果不对: %+v", res)
	}
	if res.State.PID == os.Getpid() {
		t.Fatal("拉起的内核必须是独立进程")
	}
	if _, err := Probe(context.Background(), res.State); err != nil {
		t.Fatalf("拉起的内核不可连接: %v", err)
	}
	if n := count(events(t, cfg.StateDir), "daemon-spawn"); n != 1 {
		t.Fatalf("daemon-spawn 事件 %d 次，想要 1", n)
	}
}

// 7.1 验证 5：重新打开外壳能连回已在运行的内核，不重复拉起。
func TestEnsureReusesRunningDaemon(t *testing.T) {
	cfg := testConfig(t)
	first, err := EnsureDaemon(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := EnsureDaemon(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Reused || second.Spawned || second.State != first.State {
		t.Fatalf("应复用同一个内核: first=%+v second=%+v", first, second)
	}
	evs := events(t, cfg.StateDir)
	if count(evs, "daemon-spawn") != 1 || count(evs, "daemon-reuse") != 1 {
		t.Fatalf("事件不对（想要 spawn×1 reuse×1）: %v", evs)
	}
}

// 7.1 验证 5：状态文件残留但进程已不存在时，外壳能识别并重新拉起，且不会把残留文件当成新内核。
func TestEnsureRespawnsOnStaleStateFile(t *testing.T) {
	cfg := testConfig(t)
	first, err := EnsureDaemon(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := os.FindProcess(first.State.PID)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Kill(); err != nil { // 强杀：来不及删状态文件
		t.Fatal(err)
	}
	waitRefused(t, first.State)
	if left, err := apistate.Read(cfg.StateDir); err != nil || left != first.State {
		t.Fatalf("强杀后状态文件应当残留: %+v %v", left, err)
	}
	second, err := EnsureDaemon(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Stale || !second.Spawned || second.State.Epoch == first.State.Epoch || second.State.PID == first.State.PID {
		t.Fatalf("应识别残留并拉起新实例: first=%+v second=%+v", first.State, second)
	}
	if _, err := Probe(context.Background(), second.State); err != nil {
		t.Fatal(err)
	}
	if n := count(events(t, cfg.StateDir), "stale-state"); n != 1 {
		t.Fatalf("stale-state 事件 %d 次，想要 1", n)
	}
}

// 读取 / 探测失败意味着“未知”而不是“没有内核”：对端可达但行为异常时不得拉起第二个内核。
func TestEnsureDoesNotSpawnWhenStateUnknown(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"HTTP 500":  func(w http.ResponseWriter, r *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) },
		"HTTP 401":  func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusUnauthorized) },
		"响应不是 JSON": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("hello")) },
		"epoch 不符": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"version":"probe","epoch":7}`))
		},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			cfg := testConfig(t)
			st := apistate.State{Addr: strings.TrimPrefix(srv.URL, "http://"), Token: strings.Repeat("cd", 32), PID: 99999, Epoch: 5}
			if err := apistate.Write(cfg.StateDir, st); err != nil {
				t.Fatal(err)
			}
			_, err := EnsureDaemon(context.Background(), cfg)
			if err == nil || errors.Is(err, ErrRefused) {
				t.Fatalf("应报“状态未知”错误，实际 %v", err)
			}
			evs := events(t, cfg.StateDir)
			if count(evs, "daemon-spawn") != 0 || count(evs, "daemon-unknown") != 1 {
				t.Fatalf("不得拉起第二个内核: %v", evs)
			}
		})
	}
}

// 损坏的状态文件不当作“没有内核”直接覆盖：先备份移走，再拉起。
func TestEnsureBacksUpCorruptStateFile(t *testing.T) {
	cfg := testConfig(t)
	if err := os.WriteFile(apistate.Path(cfg.StateDir), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := EnsureDaemon(context.Background(), cfg)
	if err != nil || !res.Spawned {
		t.Fatalf("应备份后拉起: %+v %v", res, err)
	}
	matches, _ := filepath.Glob(apistate.Path(cfg.StateDir) + ".corrupt-*")
	if len(matches) != 1 {
		t.Fatalf("应留下 1 份损坏文件的备份，实际 %v", matches)
	}
	if raw, _ := os.ReadFile(matches[0]); string(raw) != "{not json" {
		t.Fatalf("备份内容不对: %q", raw)
	}
}

func TestEnsureFailsFastWhenDaemonExitsEarly(t *testing.T) {
	cfg := testConfig(t)
	cfg.Env = []string{roleEnv + "=exit1"}
	start := time.Now()
	_, err := EnsureDaemon(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "退出") {
		t.Fatalf("应报“就绪前退出”，实际 %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("子进程已退出却等到了就绪超时")
	}
}

func TestEnsureTimesOutWhenNoStateFileAppears(t *testing.T) {
	cfg := testConfig(t)
	cfg.Env = []string{roleEnv + "=sleep"}
	cfg.Ready = 500 * time.Millisecond
	t.Cleanup(func() { // 先于 TempDir 清理执行：杀掉 sleeper 并等它释放日志文件
		// sleeper 可能在 EnsureDaemon 超时返回之后才写出 pid 文件（子进程启动有延迟），所以要轮询等它出现，
		// 否则它会带着日志文件句柄再活 30 秒，Windows 上 TempDir 删除失败。
		var raw []byte
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			var err error
			if raw, err = os.ReadFile(filepath.Join(cfg.StateDir, "sleeper.pid")); err == nil && len(raw) > 0 {
				break
			}
		}
		pid, _ := strconv.Atoi(string(raw))
		if pid <= 0 {
			t.Error("sleeper 没有写出 pid 文件，无法清理")
			return
		}
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
			_, _ = p.Wait()
		}
	})
	_, err := EnsureDaemon(context.Background(), cfg)
	if err == nil || !strings.Contains(err.Error(), "超时") {
		t.Fatalf("应报就绪超时，实际 %v", err)
	}
}
