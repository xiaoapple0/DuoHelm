package shellcore

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

func getInfo(t *testing.T, a *ProbeAPI) map[string]any {
	t.Helper()
	srv := httptest.NewServer(a)
	t.Cleanup(srv.Close)
	resp, err := (&http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: nil}}).Get(srv.URL + ProbeInfoPath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("响应不是 JSON: %s", b)
	}
	return m
}

// 窗口与内核的拉起并发进行：页面先于内核就绪来取 /probe/info 时，外壳必须先确保内核就绪再回答，
// 不能返回空的 kernelAddr（跨源检查拿空地址会拼出非法 URL，所有 fetch 都因 URL 非法而“被拒”，假通过）。
func TestProbeInfoEnsuresKernelBeforeAnswering(t *testing.T) {
	d := startMini(t)
	var calls atomic.Int32
	ensure := func(context.Context) (Result, error) {
		calls.Add(1)
		return Result{State: d.s.State, Spawned: true}, nil
	}
	p := NewProxy(apistate.State{}, ensure, NewEventLog(t.TempDir()))
	info := getInfo(t, &ProbeAPI{Mode: "loopback", Proxy: p, ReportEvery: time.Second})
	if info["kernelAddr"] != d.s.State.Addr {
		t.Fatalf("kernelAddr=%v，应为 %s", info["kernelAddr"], d.s.State.Addr)
	}
	// 目标已就绪后再取，不应再去拉起。
	_ = getInfo(t, &ProbeAPI{Mode: "loopback", Proxy: p})
	if n := calls.Load(); n != 1 {
		t.Fatalf("Ensure 应只调用 1 次，实际 %d", n)
	}
}

// 拉起失败时如实返回空地址（由页面一侧判“没有测成”），不能编一个地址。
func TestProbeInfoReturnsEmptyAddrWhenEnsureFails(t *testing.T) {
	ensure := func(context.Context) (Result, error) { return Result{}, errors.New("拉不起来") }
	p := NewProxy(apistate.State{}, ensure, NewEventLog(t.TempDir()))
	if info := getInfo(t, &ProbeAPI{Mode: "loopback", Proxy: p}); info["kernelAddr"] != "" {
		t.Fatalf("拉起失败时 kernelAddr 应为空: %v", info["kernelAddr"])
	}
}
