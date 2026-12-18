package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// realStatusJSON 是真实 duohelm-gateway status --json 的输出形态（protojson：uint64 / int64 为字符串，枚举为名称）。
const realStatusJSON = `{
  "gateway_id": "4b45ac22b1a26e7ed3ff2fdb582f5356",
  "listen_addr": "127.0.0.1:63587",
  "server_cert_fingerprint": "4b45ac22b1a26e7ed3ff2fdb582f5356690eed107193da7164549498c19726d8",
  "server_cert_not_after_ns": "2112911390000000000",
  "paired": true,
  "paired_kernel_fingerprint": "ab",
  "pairing_code_pending": false,
  "state": {"isolated": true, "execution_disabled": false, "halted": true},
  "rejections": {"isolated": "11", "halted": "0", "execution_disabled": "1", "not_allowed": "0", "rate_limited": "2"},
  "last_heartbeat_at_ns": null,
  "plugins": [{"name": "sim-echo", "plugin_id": "cn.duohelm.sim.echo", "plugin_version": "0.1.0", "state": "HOSTED_PLUGIN_STATE_ACTIVE"}]
}`

func TestGwStatusParsesRealShape(t *testing.T) {
	var st gwStatus
	if err := json.Unmarshal([]byte(realStatusJSON), &st); err != nil {
		t.Fatal(err)
	}
	if !st.Paired || !st.State.Isolated || !st.State.Halted || st.State.ExecutionDisabled ||
		st.Rejections.Isolated != 11 || st.Rejections.RateLimited != 2 || st.Rejections.ExecutionDisabled != 1 ||
		st.ListenAddr != "127.0.0.1:63587" || !st.pluginActive() {
		t.Fatalf("解析不对: %+v", st)
	}
}

func TestU64RejectsGarbage(t *testing.T) {
	var st gwStatus
	if err := json.Unmarshal([]byte(`{"rejections":{"isolated":"abc"}}`), &st); err == nil {
		t.Fatal("非数字的计数必须报错，不能当 0")
	}
}

func TestPluginActiveRequiresRealSimEcho(t *testing.T) {
	mk := func(id, state string) gwStatus {
		var st gwStatus
		st.Plugins = append(st.Plugins, struct {
			Name     string `json:"name"`
			PluginID string `json:"plugin_id"`
			State    string `json:"state"`
		}{"p", id, state})
		return st
	}
	if !mk("cn.duohelm.sim.echo", "HOSTED_PLUGIN_STATE_ACTIVE").pluginActive() {
		t.Error("真实 sim-echo ACTIVE 应就绪")
	}
	if mk("cn.duohelm.sim.echo.inproc", "HOSTED_PLUGIN_STATE_ACTIVE").pluginActive() {
		t.Error("进程内模拟后端不能顶替真实 sim-echo")
	}
	if mk("cn.duohelm.sim.echo", "HOSTED_PLUGIN_STATE_STARTING").pluginActive() {
		t.Error("STARTING 不算就绪")
	}
	if (gwStatus{}).pluginActive() {
		t.Error("没有插件不算就绪")
	}
}

func TestRedact(t *testing.T) {
	if got := redact("code ABCD-1234 failed", "ABCD-1234"); strings.Contains(got, "ABCD") {
		t.Errorf("配对码没有被抹掉: %q", got)
	}
	if redact("x", "") != "x" {
		t.Error("空 secret 应原样返回")
	}
}

func TestFlipHexChangesAndKeepsValid(t *testing.T) {
	for _, in := range []string{"0abc", "fabc"} {
		out := flipHex(in)
		if out == in || len(out) != len(in) || out[1:] != in[1:] {
			t.Errorf("flipHex(%q) = %q", in, out)
		}
	}
	if flipHex("") != "" {
		t.Error("空串原样返回")
	}
}

func TestMedian(t *testing.T) {
	if median(nil) != 0 {
		t.Error("空切片中位数为 0")
	}
	if got := median([]time.Duration{9, 1, 5}); got != 5 {
		t.Errorf("median = %v", got)
	}
}

func TestWaitForTimesOutAndReportsLast(t *testing.T) {
	_, ok, last := waitFor(300*time.Millisecond, func() (bool, string, error) { return false, "还没好", nil })
	if ok || last != "还没好" {
		t.Fatalf("ok=%v last=%q", ok, last)
	}
	n := 0
	_, ok, _ = waitFor(5*time.Second, func() (bool, string, error) { n++; return n >= 3, "", nil })
	if !ok || n != 3 {
		t.Fatalf("ok=%v n=%d", ok, n)
	}
}

func TestWaitForErrorIsNeverSuccess(t *testing.T) {
	// 条件返回 error 时即使 ok=true 也不算达成（读取失败是 unknown，不是 true）。
	_, ok, last := waitFor(300*time.Millisecond, func() (bool, string, error) { return true, "x", errTest })
	if ok || !strings.Contains(last, "错误") {
		t.Fatalf("ok=%v last=%q", ok, last)
	}
}

var errTest = &testErr{}

type testErr struct{}

func (*testErr) Error() string { return "boom" }

func TestPrepareWorkDirRejectsNonEmpty(t *testing.T) {
	dir := t.TempDir()
	if err := prepareWorkDir(dir); err != nil {
		t.Fatalf("空目录应可用: %v", err)
	}
	writeFile(t, dir+"/x", "x")
	if err := prepareWorkDir(dir); err == nil {
		t.Fatal("非空目录必须被拒绝")
	}
}
