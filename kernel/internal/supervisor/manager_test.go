package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestManagerAddValidation(t *testing.T) {
	f := newFixture(t, "")
	s := f.newSupervisor(f.opts(modeOK))
	m := NewManager()
	if err := m.Add("", s); err == nil {
		t.Error("空 ID 应被拒绝")
	}
	if err := m.Add("a", nil); err == nil {
		t.Error("nil Supervisor 应被拒绝")
	}
	if err := m.Add("a", s); err != nil {
		t.Fatal(err)
	}
	if err := m.Add("a", s); err == nil {
		t.Error("重复 ID 应被拒绝")
	}
	if got, ok := m.Get("a"); !ok || got != s {
		t.Error("Get 没有返回登记的 Supervisor")
	}
	if _, ok := m.Get("zzz"); ok {
		t.Error("Get 不应返回未登记的插件")
	}
}

// StopAll 必须并发：N 个都需要等满 Shutdown 时限才被强杀的插件，总耗时 ≈ 1 个的时限，而不是 N 个之和。
func TestStopAllRunsConcurrently(t *testing.T) {
	const n = 4
	const shutdown = time.Second
	root := newFixture(t, "")
	m := NewManager()
	var fs []*fixture
	for i := 0; i < n; i++ {
		f := root.sub("p" + string(rune('a'+i)))
		o := f.opts(modeHangShutdown)
		o.ShutdownTimeout = shutdown
		s := f.newSupervisor(o)
		if err := m.Add(f.dir, s); err != nil {
			t.Fatal(err)
		}
		fs = append(fs, f)
	}
	if err := m.StartAll(); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	for id, st := range m.Statuses() {
		if _, err := mustSup(m, id).WaitState(ctxTimeout(t, 30*time.Second), StateActive); err != nil {
			t.Fatalf("插件 %s 没有 active：%+v", id, st)
		}
	}
	pids := make([]int, n)
	for i, f := range fs {
		pids[i] = f.pluginPID(1)
	}

	begin := time.Now()
	if err := m.StopAll(); err != nil {
		t.Fatalf("StopAll: %v", err)
	}
	elapsed := time.Since(begin)
	if elapsed < shutdown-100*time.Millisecond {
		t.Errorf("StopAll 只用了 %v：插件应先等满 Shutdown 时限 %v 再被强杀", elapsed, shutdown)
	}
	// 串行至少 n*shutdown = 4s；并发 ≈ 1s。给 3s 余量，既容忍慢 CI 又能分辨串行。
	if elapsed > 3*time.Second {
		t.Errorf("StopAll 耗时 %v，疑似串行停用（并发应接近 %v，串行至少 %v）", elapsed, shutdown, n*shutdown)
	}
	for i, pid := range pids {
		if pidAlive(pid) {
			t.Errorf("插件 %d 的进程 %d 在 StopAll 后仍存活", i, pid)
		}
	}
	for id, st := range m.Statuses() {
		if st.State != StateOff {
			t.Errorf("插件 %s 状态 = %s，期望 off", id, st.State)
		}
	}
}

// 故障隔离：一个插件持续崩溃直到自动暂停、另一个永久失败，第三个插件始终正常 active。
func TestFaultIsolationBetweenPlugins(t *testing.T) {
	root := newFixture(t, "")
	good, flaky, bad := root.sub("good"), root.sub("flaky"), root.sub("bad")
	m := NewManager()
	sg := good.newSupervisor(good.opts(modeOK))
	sf := flaky.newSupervisor(flaky.opts(modeCrashAtStart))
	sb := bad.newSupervisor(bad.opts(modeBadID))
	for id, s := range map[string]*Supervisor{"good": sg, "flaky": sf, "bad": sb} {
		if err := m.Add(id, s); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.StartAll(); err != nil {
		t.Fatalf("StartAll: %v", err)
	}
	root.waitState(sf, StatePaused)
	root.waitState(sb, StateFailed)
	st := root.waitState(sg, StateActive)
	if st.Launches != 1 || st.ConsecutiveFailures != 0 {
		t.Errorf("正常插件被邻居影响：%+v", st)
	}
	time.Sleep(200 * time.Millisecond)
	if st := sg.Status(); st.State != StateActive || st.Launches != 1 {
		t.Errorf("邻居故障期间正常插件应保持 active 且不重启：%+v", st)
	}
	if err := m.StopAll(); err != nil {
		t.Fatalf("StopAll: %v", err)
	}
}

func TestStartAllAggregatesFailuresWithoutStoppingOthers(t *testing.T) {
	root := newFixture(t, "broken [")
	good := root.sub("good")
	if err := os.WriteFile(filepath.Join(good.dir, "duohelm.toml"), []byte(fixtureManifest), 0o600); err != nil {
		t.Fatal(err)
	}
	m := NewManager()
	sBroken := root.newSupervisor(root.opts(modeOK))
	sGood := good.newSupervisor(good.opts(modeOK))
	_ = m.Add("broken", sBroken)
	_ = m.Add("good", sGood)
	err := m.StartAll()
	if err == nil || !errors.Is(err, ErrNotStarted) || !strings.Contains(err.Error(), `"broken"`) {
		t.Fatalf("StartAll 应汇总坏插件的失败，实际 %v", err)
	}
	good.waitState(sGood, StateActive)
	if err := m.StartAll(); err != nil { // 已在运行的不算失败；坏的仍失败
		if strings.Contains(err.Error(), `"good"`) {
			t.Errorf("已在运行的插件不应被报为失败：%v", err)
		}
	}
	if err := m.StopAll(); err != nil {
		t.Fatal(err)
	}
}
