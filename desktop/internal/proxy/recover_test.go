package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/desktop/internal/daemonctl"
	"github.com/xiaoapple0/duohelm/internal/netguard"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// echoRaw 让假内核对任意非 Connect 路径返回 200 与自己的 Token 末尾标记，便于区分请求落在了哪个内核。
func echoRaw(k *fakeKernel) {
	k.raw = func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, "kernel-%d", k.pid)
	}
}

// barrierTransport 让前 n 个失败的往返在返回错误之前互相等待：保证 n 个并发请求看到的是同一代目标，再一起进入恢复。
type barrierTransport struct {
	base http.RoundTripper
	wg   sync.WaitGroup
	left atomic.Int32
}

func newBarrier(n int) *barrierTransport {
	b := &barrierTransport{base: netguard.NewTransport()}
	b.wg.Add(n)
	b.left.Store(int32(n))
	return b
}

func (b *barrierTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := b.base.RoundTrip(req)
	if err != nil && b.left.Add(-1) >= 0 {
		b.wg.Done()
		done := make(chan struct{})
		go func() { b.wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second): // 只在测试失败时走到
		}
	}
	return resp, err
}

func (b *barrierTransport) CloseIdleConnections() {
	if c, ok := b.base.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// countingTransport 统计往返次数。
type countingTransport struct {
	base http.RoundTripper
	n    atomic.Int32
}

func newCounting() *countingTransport { return &countingTransport{base: netguard.NewTransport()} }

func (c *countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return c.base.RoundTrip(req)
}

// 崩溃单飞恢复：本外壳拉起的内核崩溃后，N 个并发请求只触发一次 Ensure，全部热切换到新内核并各自重试成功；旧 Token 不会发给新内核。
func TestCrashRecoveryIsSingleFlight(t *testing.T) {
	const n = 8
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(a)
	echoRaw(b)
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return b.result(daemonctl.Started), nil }}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure, transport: newBarrier(n)})
	a.close()

	var wg sync.WaitGroup
	results := make([]result, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.post("/api/work", `{"i":`+fmt.Sprint(i)+`}`)
		}()
	}
	wg.Wait()

	for i, res := range results {
		if res.status != http.StatusOK || res.body != "kernel-1002" {
			t.Errorf("请求 %d: %d %q，期望重试后落在新内核", i, res.status, res.body)
		}
	}
	if c := ens.calls.Load(); c != 1 {
		t.Errorf("Ensure 调用 %d 次，期望单飞只有 1 次", c)
	}
	for _, r := range b.requests() {
		if r.header.Get("Authorization") != "Bearer "+b.token {
			t.Error("新内核收到了不是它的 Token")
		}
	}
	if st := h.p.Status(); st.Generation != 2 || !st.Owned || st.Recovering {
		t.Errorf("Status = %+v，期望代际 2、Owned、不在恢复中", st)
	}
}

// 并发失败的请求合流：恢复还在进行时失败的请求加入同一次恢复等待，而不是各自再拉起一次（ensure 被闸门挡住，直到全部请求都在等待）。
func TestConcurrentFailuresJoinOneRecovery(t *testing.T) {
	const n = 6
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(b)
	gate := make(chan struct{})
	var waiting atomic.Int32
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) {
		<-gate
		return b.result(daemonctl.Started), nil
	}}
	h := newHarness(t, Options{
		Initial: a.result(daemonctl.Started), Ensure: ens.Ensure, transport: newBarrier(n),
		onWait: func() {
			if waiting.Add(1) == n {
				close(gate)
			}
		},
	})
	a.close()

	var wg sync.WaitGroup
	results := make([]result, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = h.post("/api/work", `{}`)
		}()
	}
	wg.Wait()
	for i, res := range results {
		if res.status != http.StatusOK || res.body != "kernel-1002" {
			t.Errorf("请求 %d: %d %q", i, res.status, res.body)
		}
	}
	if c := ens.calls.Load(); c != 1 {
		t.Errorf("Ensure 调用 %d 次，期望所有并发失败合流为 1 次", c)
	}
}

// 恢复的最小间隔：失败的恢复之后 500 ms 内不再拉起（返回 502），恰好到 500 ms 才允许下一次（时钟可注入）。
func TestRecoveryMinInterval(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(b)
	ens := &ensureStub{fn: func(call int) (daemonctl.Result, error) {
		if call == 1 {
			return daemonctl.Result{}, errors.New("拉不起来")
		}
		return b.result(daemonctl.Started), nil
	}}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
	a.close()

	for i := range 2 { // 间隔内：第一次真正尝试并失败，第二次直接被节流
		res := h.post("/api/work", `{}`)
		if res.status != http.StatusBadGateway {
			t.Fatalf("第 %d 次: 状态 %d，期望 502", i+1, res.status)
		}
		assertConnectError(t, res)
		if c := ens.calls.Load(); c != 1 {
			t.Fatalf("第 %d 次之后 Ensure 调用 %d 次，期望 1", i+1, c)
		}
	}
	h.clock.Advance(DefaultMinRecoverInterval - time.Millisecond)
	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway || ens.calls.Load() != 1 {
		t.Fatalf("499 ms 时仍应被节流: 状态 %d，Ensure %d 次", res.status, ens.calls.Load())
	}
	h.clock.Advance(time.Millisecond)
	if res := h.post("/api/work", `{}`); res.status != http.StatusOK || res.body != "kernel-1002" || ens.calls.Load() != 2 {
		t.Fatalf("500 ms 时应允许恢复: 状态 %d %q，Ensure %d 次", res.status, res.body, ens.calls.Load())
	}
}

// 成功恢复之后立刻再次崩溃同样受最小间隔约束（防崩溃循环里反复拉起）。
func TestRecoveryMinIntervalAfterSuccess(t *testing.T) {
	a, b, c := startKernel(t, 1), startKernel(t, 2), startKernel(t, 3)
	echoRaw(c)
	ens := &ensureStub{fn: func(call int) (daemonctl.Result, error) {
		if call == 1 {
			return b.result(daemonctl.Started), nil
		}
		return c.result(daemonctl.Started), nil
	}}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
	a.close()
	b.close() // 新内核一拉起就又死了：第一次恢复的结果是个死目标

	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway {
		t.Fatalf("状态 %d，期望 502（重试落在已死的新目标上）", res.status)
	}
	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway || ens.calls.Load() != 1 {
		t.Fatalf("间隔内: 状态 %d，Ensure %d 次，期望 502 且仍是 1 次", res.status, ens.calls.Load())
	}
	h.clock.Advance(DefaultMinRecoverInterval)
	if res := h.post("/api/work", `{}`); res.status != http.StatusOK || res.body != "kernel-1003" {
		t.Fatalf("间隔之后: 状态 %d %q", res.status, res.body)
	}
}

// 只在“本外壳拉起且没有用户停机意图”时自动恢复：复用的内核崩溃后返回 502 且不调用 Ensure；用户点击“启动”（Proxy.Ensure）后才恢复。
func TestNoAutoRecoverForReusedKernel(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(b)
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return b.result(daemonctl.Started), nil }}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Reused), Ensure: ens.Ensure})
	a.close()

	for range 3 {
		res := h.post("/api/work", `{}`)
		if res.status != http.StatusBadGateway {
			t.Fatalf("状态 %d，期望 502", res.status)
		}
		assertConnectError(t, res)
	}
	if c := ens.calls.Load(); c != 0 {
		t.Fatalf("复用的内核退出后不应自动拉起，Ensure 被调用 %d 次", c)
	}
	if err := h.p.Ensure(t.Context()); err != nil { // 用户点击“启动”
		t.Fatal(err)
	}
	if res := h.post("/api/work", `{}`); res.status != http.StatusOK || res.body != "kernel-1002" {
		t.Fatalf("手动启动后: 状态 %d %q", res.status, res.body)
	}
	if st := h.p.Status(); !st.Owned {
		t.Error("手动 Ensure 拉起了内核（Started），之后它就是本外壳拉起的")
	}
}

func TestNoAutoRecoverAfterUserStop(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(b)
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return b.result(daemonctl.Started), nil }}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
	h.p.MarkUserStop()
	a.close()

	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway {
		t.Fatalf("状态 %d，期望 502", res.status)
	}
	if c := ens.calls.Load(); c != 0 || !h.p.Status().UserStopped {
		t.Fatalf("用户主动停机后不应自动拉起: Ensure %d 次，Status=%+v", c, h.p.Status())
	}
	if err := h.p.Ensure(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := h.p.Status(); st.UserStopped {
		t.Errorf("显式 Ensure 成功后停机意图应清除: %+v", st)
	}
}

// 恢复得到的是别人拉起的内核（Reused 且不是原来那个）：目标热切换，但之后它崩溃不再自动恢复。
func TestRecoveredReusedKernelIsNotOwned(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(b)
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return b.result(daemonctl.Reused), nil }}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
	a.close()

	if res := h.post("/api/work", `{}`); res.status != http.StatusOK || res.body != "kernel-1002" {
		t.Fatalf("状态 %d %q", res.status, res.body)
	}
	if st := h.p.Status(); st.Owned {
		t.Error("复用别人拉起的内核后不应再算本外壳拉起的")
	}
	b.close()
	h.clock.Advance(time.Hour)
	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway || ens.calls.Load() != 1 {
		t.Fatalf("状态 %d，Ensure %d 次，期望 502 且不再自动拉起", res.status, ens.calls.Load())
	}
}

// 流式请求失败返回 502（不重放），但恢复仍会发生，页面重连的下一个请求落在新内核上；旧内核没有收到重放。
func TestStreamingRequestGets502ThenReconnects(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(b)
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return b.result(daemonctl.Started), nil }}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
	a.close()

	stream := http.Header{"Content-Type": {"application/connect+json"}}
	res := h.do(http.MethodPost, "/api/work", "\x00\x00\x00\x00\x02{}", stream)
	if res.status != http.StatusBadGateway {
		t.Fatalf("状态 %d，期望 502", res.status)
	}
	assertConnectError(t, res)
	if c := ens.calls.Load(); c != 1 {
		t.Errorf("流式请求失败也应触发恢复，Ensure %d 次", c)
	}
	if n := b.count(); n != 0 {
		t.Errorf("流式请求不应被重放到新内核，新内核收到 %d 个请求", n)
	}
	if res := h.do(http.MethodPost, "/api/work", "\x00\x00\x00\x00\x02{}", stream); res.status != http.StatusOK || res.body != "kernel-1002" {
		t.Fatalf("重连: 状态 %d %q", res.status, res.body)
	}
}

// 非流式请求重试一次且只一次：恢复得到的目标仍然不可用时返回 502，不再恢复也不再重试。
func TestRetriesAtMostOnce(t *testing.T) {
	a, dead := startKernel(t, 1), startKernel(t, 2)
	dead.close()
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return dead.result(daemonctl.Started), nil }}
	count := newCounting()
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure, transport: count})
	a.close()

	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway {
		t.Fatalf("状态 %d，期望 502", res.status)
	}
	if c, n := ens.calls.Load(), count.n.Load(); c != 1 || n != 2 {
		t.Errorf("Ensure %d 次、往返 %d 次，期望 1 次与 2 次（原请求 + 一次重试）", c, n)
	}
}

// 连接被中断（内核收到请求后断开）：POST 无法确认内核是否已处理，不重放（502），但恢复发生；同一内核仍活着时归属不变。GET 可以安全重放。
func TestInterruptedConnection(t *testing.T) {
	var interrupt atomic.Bool
	k := startKernel(t, 1)
	k.raw = func(w http.ResponseWriter, r *http.Request) {
		if interrupt.CompareAndSwap(true, false) {
			c, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = c.Close() // 不发任何响应
			}
			return
		}
		_, _ = w.Write([]byte("ok"))
	}
	// 探测到的是同一个内核（还活着）：Ensure 只会报告 Reused，归属不变。
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return k.result(daemonctl.Reused), nil }}
	h := newHarness(t, Options{Initial: k.result(daemonctl.Started), Ensure: ens.Ensure})

	interrupt.Store(true)
	if res := h.post("/api/work", `{}`); res.status != http.StatusBadGateway {
		t.Fatalf("POST 被中断: 状态 %d，期望 502", res.status)
	}
	if n := k.count(); n != 1 {
		t.Errorf("POST 不应被重放，内核收到 %d 个请求", n)
	}
	if c := ens.calls.Load(); c != 1 {
		t.Errorf("连接中断应触发恢复，Ensure %d 次", c)
	}
	if st := h.p.Status(); !st.Owned {
		t.Error("同一个内核（只是连接断了一下）的归属不应丢失")
	}

	h.clock.Advance(time.Hour)
	interrupt.Store(true)
	if res := h.do(http.MethodGet, "/api/work", "", nil); res.status != http.StatusOK || res.body != "ok" {
		t.Fatalf("GET 被中断后应安全重放: 状态 %d %q", res.status, res.body)
	}
}

// 内核返回 401 / 403（被别人重启、Token 或端口换了）：当次响应原样返回、不重试、不拉起内核，只重读 api.json 更新目标，下一次请求用新目标。
func TestAuthRejectedHotSwapsTargetWithoutRetry(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			a, b := startKernel(t, 1), startKernel(t, 2)
			echoRaw(b)
			a.authStatus.Store(int32(status))
			ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return daemonctl.Result{}, errors.New("不该被调用") }}
			h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
			if err := apistate.Write(h.dataDir, b.state()); err != nil { // 别人重启后的内核
				t.Fatal(err)
			}

			res := h.post("/api/work", `{}`)
			if res.status != status || !strings.Contains(res.body, "kernel says no") {
				t.Fatalf("内核的拒绝应原样返回: %d %q", res.status, res.body)
			}
			if a.count() != 1 || b.count() != 0 {
				t.Errorf("当次请求不应重试: 旧内核 %d 个、新内核 %d 个请求", a.count(), b.count())
			}
			if c := ens.calls.Load(); c != 0 {
				t.Errorf("401/403 只重读状态文件，不应拉起内核，Ensure %d 次", c)
			}
			st := h.p.Status()
			if st.Generation != 2 || st.Owned {
				t.Errorf("Status = %+v，期望代际 2 且（不是同一个内核）Owned=false", st)
			}

			if res := h.post("/api/work", `{}`); res.status != http.StatusOK || res.body != "kernel-1002" {
				t.Fatalf("下一次请求应使用新目标: %d %q", res.status, res.body)
			}
			if got := b.requests()[0].header.Get("Authorization"); got != "Bearer "+b.token {
				t.Error("新目标收到的 Token 不对")
			}
		})
	}
}

// 重读 api.json 失败（不存在 / 无效）或内容没有变化：保持当前目标，不抖动。
func TestAuthRejectedKeepsTargetWhenStateUnreadableOrUnchanged(t *testing.T) {
	a := startKernel(t, 1)
	a.authStatus.Store(http.StatusUnauthorized)
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started)})

	check := func(label string) {
		t.Helper()
		if res := h.post("/api/work", `{}`); res.status != http.StatusUnauthorized {
			t.Fatalf("%s: 状态 %d", label, res.status)
		}
		if st := h.p.Status(); st.Generation != 1 || !st.Owned {
			t.Fatalf("%s: Status = %+v，目标不应改变", label, st)
		}
	}
	check("状态文件不存在")
	if err := apistate.Write(h.dataDir, a.state()); err != nil { // 与当前目标完全一致
		t.Fatal(err)
	}
	check("状态文件与当前目标一致")
	if err := os.WriteFile(apistate.Path(h.dataDir), []byte("不是 JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("状态文件无效")
	if a.count() != 3 {
		t.Errorf("每次请求都应只到达内核一次，实际共 %d 次", a.count())
	}
}

// 不合规的目标（非回环地址）永远不会收到 Token：恢复回调返回它会被拒绝，原目标保持不变。
func TestNonLoopbackTargetIsRejected(t *testing.T) {
	a := startKernel(t, 1)
	evil := a.state()
	evil.Addr = "10.255.255.1:9" // 非回环：就算拨号被拒绝之外也不该走到那一步
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) {
		return daemonctl.Result{Outcome: daemonctl.Started, State: evil}, nil
	}}
	count := newCounting()
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure, transport: count})
	a.close()

	res := h.post("/api/work", `{}`)
	if res.status != http.StatusBadGateway {
		t.Fatalf("状态 %d，期望 502", res.status)
	}
	if n := count.n.Load(); n != 1 {
		t.Errorf("往返 %d 次：不合规的目标不应被拨号", n)
	}
	if st := h.p.Status(); st.Generation != 1 {
		t.Errorf("不合规的恢复结果不应更换目标: %+v", st)
	}
}

// 零泄露：错误响应与日志里没有 Token、数据目录路径、状态文件名，也没有 Ensure 返回的底层错误文本。
func TestErrorsAndLogsNeverLeakSecrets(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	var dataDir string
	ens := &ensureStub{fn: func(call int) (daemonctl.Result, error) {
		// 底层错误里带着数据目录路径与 Token（真实的 daemonctl 不会带 Token，这里是最坏情形）。
		return daemonctl.Result{}, fmt.Errorf("拉起失败: %s token=%s", filepath.Join(dataDir, "api.json"), a.token)
	}}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})
	dataDir = h.dataDir
	a.close()

	var outputs []string
	collect := func(res result) { outputs = append(outputs, res.body, fmt.Sprint(res.header)) }
	collect(h.post("/api/work", `{}`))                         // 恢复失败
	collect(h.do(http.MethodGet, "/api/../secret", "", nil))   // 非法路径
	collect(h.do(http.MethodGet, "/elsewhere", "", nil))       // 非 /api/
	collect(h.post("/api/work", strings.Repeat("x", 1<<20+1))) // 超限
	h.p.MarkUserStop()
	collect(h.post("/api/work", `{}`)) // 不自动恢复
	for _, o := range outputs {
		for _, secret := range []string{a.token, b.token, h.dataDir, "api.json", "拉起失败"} {
			if strings.Contains(o, secret) {
				t.Errorf("错误响应泄露了 %q: %s", secret, o)
			}
		}
	}

	// 日志：恢复错误里的 Token 被替换为占位符；另用不带 Token 的恢复错误（daemonctl 的契约）与无恢复方法的代理再核对一遍。
	h2 := newHarness(t, Options{Initial: b.result(daemonctl.Started), Ensure: (&ensureStub{fn: func(int) (daemonctl.Result, error) {
		return daemonctl.Result{}, errors.New("拉起失败")
	}}).Ensure})
	b.close()
	h2.post("/api/work", `{}`)
	h3 := newHarness(t, Options{Initial: a.result(daemonctl.Started)})
	h3.post("/api/work", `{}`)
	for _, logs := range []string{h.logs.String(), h2.logs.String(), h3.logs.String()} {
		for _, tok := range []string{a.token, b.token} {
			if strings.Contains(logs, tok) {
				t.Errorf("日志泄露了 Token: %s", logs)
			}
		}
	}
	if h2.logs.String() == "" {
		t.Error("恢复失败应该留下日志")
	}
}

// 并发下的混合负载（配合 -race）：请求、Status、MarkUserStop 与崩溃恢复同时进行，不死锁、不丢请求。
func TestConcurrentRequestsAndStatus(t *testing.T) {
	a, b := startKernel(t, 1), startKernel(t, 2)
	echoRaw(a)
	echoRaw(b)
	ens := &ensureStub{fn: func(int) (daemonctl.Result, error) { return b.result(daemonctl.Started), nil }}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ens.Ensure})

	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = h.p.Status()
			}
		}
	}()
	var failed atomic.Int32
	var reqs sync.WaitGroup
	for i := range 6 {
		reqs.Add(1)
		go func() {
			defer reqs.Done()
			for range 10 {
				if i == 0 {
					a.close() // 中途崩溃（重复关闭无副作用）
				}
				res := h.post("/api/work", `{}`)
				if res.status != http.StatusOK && res.status != http.StatusBadGateway {
					failed.Add(1)
				}
			}
		}()
	}
	reqs.Wait()
	close(stop)
	wg.Wait()
	if failed.Load() != 0 {
		t.Errorf("%d 个请求得到了 200/502 之外的状态", failed.Load())
	}
	if c := ens.calls.Load(); c < 1 {
		t.Errorf("崩溃后应至少恢复一次，Ensure %d 次", c)
	}
	h.clock.Advance(time.Hour)
	if res := h.post("/api/work", `{}`); res.status != http.StatusOK {
		t.Errorf("最终应已恢复: %d", res.status)
	}
}

// Close 取消正在进行的恢复并等待后台协程退出；之后的 Ensure 返回错误。
func TestCloseStopsInFlightRecovery(t *testing.T) {
	a := startKernel(t, 1)
	started := make(chan struct{})
	ensure := func(ctx context.Context) (daemonctl.Result, error) {
		close(started)
		<-ctx.Done() // 模拟卡住的拉起
		return daemonctl.Result{}, ctx.Err()
	}
	h := newHarness(t, Options{Initial: a.result(daemonctl.Started), Ensure: ensure})
	a.close()

	done := make(chan result, 1)
	go func() { done <- h.post("/api/work", `{}`) }()
	<-started
	h.p.Close() // 取消恢复并等待后台协程退出
	select {
	case res := <-done:
		if res.status != http.StatusBadGateway {
			t.Errorf("状态 %d，期望 502", res.status)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Close 之后等待恢复的请求没有返回")
	}
	if err := h.p.Ensure(t.Context()); err == nil {
		t.Error("Close 之后 Ensure 应返回错误")
	}
}
