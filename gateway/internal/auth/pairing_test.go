package auth

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/gateway/internal/state"
	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
)

func wantDenied(t *testing.T, err error, reason DenyReason) {
	t.Helper()
	var de *DeniedError
	if !errors.Is(err, ErrPairingDenied) || !errors.As(err, &de) {
		t.Fatalf("应返回 ErrPairingDenied，得到 %v", err)
	}
	if de.Reason != reason {
		t.Fatalf("拒绝原因 = %q，期望 %q", de.Reason, reason)
	}
}

func TestPairSucceedsOnceAndConsumesCode(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	cert := newClientCert(t)
	res, err := e.pairing.Pair(code, "kernel-1", peerOf(cert))
	if err != nil {
		t.Fatalf("Pair: %v", err)
	}
	if res.GatewayID != e.id.GatewayID || res.ServerFingerprint != e.id.Fingerprint || res.CACertPEM != string(e.id.CACertPEM) {
		t.Errorf("Result = %+v", res)
	}
	if got := e.store.Fingerprints(); !slices.Equal(got, []string{fpOf(cert)}) {
		t.Errorf("白名单应只含配对的内核证书指纹: %v", got)
	}
	if p := e.store.Peers()[0]; p.KernelID != "kernel-1" || p.PairedAtNs != e.clock.Now().UnixNano() {
		t.Errorf("条目 = %+v", p)
	}
	if e.pairing.Active() {
		t.Error("配对成功后会话必须销毁")
	}
	// 重用旧码：被拒，且白名单不变。
	other := newClientCert(t)
	_, err = e.pairing.Pair(code, "kernel-2", peerOf(other))
	wantDenied(t, err, ReasonNoSession)
	if len(e.store.Fingerprints()) != 1 {
		t.Error("重用旧码不得再添加白名单条目")
	}
}

func TestOldCodeRejectedAfterNewOneIssued(t *testing.T) {
	e := newEnv(t)
	old := e.issue(t)
	_ = e.issue(t) // 新码取代旧码
	_, err := e.pairing.Pair(old, "k", peerOf(newClientCert(t)))
	wantDenied(t, err, ReasonMismatch)
	if len(e.store.Fingerprints()) != 0 {
		t.Error("旧码不得完成配对")
	}
}

func TestWrongCodesLockSessionAtLimit(t *testing.T) {
	e := newEnv(t)
	good := e.issue(t)
	cert := peerOf(newClientCert(t))
	wrong, err := gwcrypto.GeneratePairingCode(e.id.Fingerprint) // 格式合法、指纹前缀正确、但秘密不对
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < DefaultMaxFailures; i++ {
		_, err := e.pairing.Pair(wrong.Reveal(), "k", cert)
		wantDenied(t, err, ReasonMismatch)
		if !e.pairing.Active() {
			t.Fatalf("第 %d 次错误后会话仍应有效", i)
		}
	}
	_, err = e.pairing.Pair(wrong.Reveal(), "k", cert)
	wantDenied(t, err, ReasonLocked)
	if e.pairing.Active() {
		t.Fatal("错误次数达上限后会话必须作废")
	}
	// 锁定之后，即使提交正确的码也被拒绝。
	_, err = e.pairing.Pair(good, "k", cert)
	wantDenied(t, err, ReasonNoSession)
	if len(e.store.Fingerprints()) != 0 {
		t.Error("锁定后不得配对成功")
	}
}

func TestFailureCountIsPerSessionAndCorrectCodeDoesNotCount(t *testing.T) {
	e := newEnv(t, func(c *PairingConfig) { c.MaxFailures = 3 })
	wrong, _ := gwcrypto.GeneratePairingCode(e.id.Fingerprint)
	cert := peerOf(newClientCert(t))
	e.issue(t)
	for range 2 {
		_, _ = e.pairing.Pair(wrong.Reveal(), "k", cert)
	}
	// 新会话的失败计数从 0 开始：再错 2 次仍有效。
	good := e.issue(t)
	for range 2 {
		_, err := e.pairing.Pair(wrong.Reveal(), "k", cert)
		wantDenied(t, err, ReasonMismatch)
	}
	if _, err := e.pairing.Pair(good, "k", cert); err != nil {
		t.Fatalf("新会话里正确的码应成功: %v", err)
	}
}

func TestExpiredCodeRejected(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	cert := peerOf(newClientCert(t))
	e.clock.Advance(DefaultPairingTTL - time.Nanosecond)
	if !e.pairing.Active() {
		t.Fatal("到期前一刻会话仍应有效")
	}
	e.clock.Advance(time.Nanosecond) // 恰好到期
	if e.pairing.Active() {
		t.Error("到期时刻会话必须失效")
	}
	_, err := e.pairing.Pair(code, "k", cert)
	wantDenied(t, err, ReasonNoSession) // Active 已顺手清掉会话

	code = e.issue(t)
	e.clock.Advance(DefaultPairingTTL + time.Second)
	_, err = e.pairing.Pair(code, "k", cert)
	wantDenied(t, err, ReasonExpired)
	if len(e.store.Fingerprints()) != 0 {
		t.Error("过期码不得配对")
	}
}

func TestCustomTTLAndBounds(t *testing.T) {
	e := newEnv(t)
	iss, err := e.pairing.CreatePairingCode(30 * time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if want := e.clock.Now().Add(30 * time.Second); !iss.ExpiresAt.Equal(want) {
		t.Errorf("ExpiresAt = %v，期望 %v", iss.ExpiresAt, want)
	}
	for _, bad := range []time.Duration{-time.Second, MaxPairingTTL + 1} {
		if _, err := e.pairing.CreatePairingCode(bad); err == nil {
			t.Errorf("ttl %v 应被拒绝", bad)
		}
	}
	if _, err := e.pairing.CreatePairingCode(MaxPairingTTL); err != nil {
		t.Errorf("ttl 上限本身应被接受: %v", err)
	}
}

func TestSingleKernelConstraint(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	if _, err := e.pairing.Pair(code, "k1", peerOf(newClientCert(t))); err != nil {
		t.Fatal(err)
	}
	_, err := e.pairing.CreatePairingCode(0)
	if !errors.Is(err, ErrAlreadyPaired) || !strings.Contains(err.Error(), "unpair") {
		t.Errorf("已配对时必须拒绝创建配对码并提示先 unpair: %v", err)
	}
	if e.pairing.Active() {
		t.Error("被拒绝后不得留下会话")
	}
	// unpair 之后可以重新配对。
	if n, err := e.store.ClearPeers(); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	next := e.issue(t)
	if _, err := e.pairing.Pair(next, "k2", peerOf(newClientCert(t))); err != nil {
		t.Errorf("unpair 后应能重新配对: %v", err)
	}
}

func TestPairRefusesWhenPeerAppearedAfterCodeIssued(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	// 会话存在期间另有路径写入了白名单：Pair 必须再核对一次单内核约束。
	if err := e.store.AddPeer(state.PairedKernel{Fingerprint: strings.Repeat("a", 64), KernelID: "x", PairedAtNs: 1}); err != nil {
		t.Fatal(err)
	}
	_, err := e.pairing.Pair(code, "k", peerOf(newClientCert(t)))
	if !errors.Is(err, ErrAlreadyPaired) {
		t.Fatalf("应返回 ErrAlreadyPaired: %v", err)
	}
	if e.pairing.Active() || len(e.store.Fingerprints()) != 1 {
		t.Error("应作废会话且不新增条目")
	}
}

func TestPersistFailureDoesNotConsumeCode(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	cert := peerOf(newClientCert(t))
	e.peers.fail.Store(true)
	_, err := e.pairing.Pair(code, "k", cert)
	if !errors.Is(err, ErrPersist) {
		t.Fatalf("落盘失败应返回 ErrPersist: %v", err)
	}
	if !e.pairing.Active() || len(e.store.Fingerprints()) != 0 {
		t.Fatal("落盘失败时配对码不得被消耗、白名单不得变化")
	}
	e.peers.fail.Store(false)
	if _, err := e.pairing.Pair(code, "k", cert); err != nil {
		t.Errorf("故障恢复后同一个码应还能配对: %v", err)
	}
}

func TestPairArgumentValidation(t *testing.T) {
	e := newEnv(t)
	good := e.issue(t)
	cert := peerOf(newClientCert(t))
	for name, c := range map[string]struct{ code, kid string }{
		"空码":          {"", "k"},
		"乱码":          {"not-a-code", "k"},
		"码含换行":        {good + "\n", "k"},
		"超长码":         {strings.Repeat("A", 500), "k"},
		"空kernel_id":  {good, ""},
		"超长kernel_id": {good, strings.Repeat("k", 129)},
		"控制字符":        {good, "k\x00"},
	} {
		_, err := e.pairing.Pair(c.code, c.kid, cert)
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: 应返回 ErrInvalidArgument: %v", name, err)
		}
	}
	if !e.pairing.Active() {
		t.Error("参数非法的调用不得消耗会话，也不计入失败次数")
	}
	// 参数校验与会话状态无关：没有会话时同样是 InvalidArgument，而不是泄露“无会话”。
	e.pairing.Cancel()
	if _, err := e.pairing.Pair("", "k", cert); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("无会话时空码仍是 ErrInvalidArgument: %v", err)
	}
}

func TestPairRequiresClientCertificate(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	for name, pa := range map[string]gwcrypto.PeerAuth{
		"零值":      {},
		"无证书":     {Presented: true, Fingerprint: strings.Repeat("a", 64)},
		"无指纹":     {Presented: true, Certificate: newClientCert(t).Leaf},
		"未出示但有证书": {Certificate: newClientCert(t).Leaf, Fingerprint: strings.Repeat("a", 64)},
	} {
		if _, err := e.pairing.Pair(code, "k", pa); !errors.Is(err, ErrNoClientCert) {
			t.Errorf("%s: 应返回 ErrNoClientCert: %v", name, err)
		}
	}
	if !e.pairing.Active() {
		t.Error("没有证书的调用不得消耗会话")
	}
}

func TestDeniedReasonsAreIndistinguishableToClients(t *testing.T) {
	e := newEnv(t)
	cert := peerOf(newClientCert(t))
	wrong, _ := gwcrypto.GeneratePairingCode(e.id.Fingerprint)
	var msgs, statuses []string
	collect := func(err error) {
		msgs = append(msgs, err.Error())
		statuses = append(statuses, StatusError(err).Error())
	}
	_, err := e.pairing.Pair(wrong.Reveal(), "k", cert) // 无会话
	collect(err)
	e.issue(t)
	_, err = e.pairing.Pair(wrong.Reveal(), "k", cert) // 码不符
	collect(err)
	e.clock.Advance(time.Hour)
	_, err = e.pairing.Pair(wrong.Reveal(), "k", cert) // 过期
	collect(err)
	e.issue(t)
	for range DefaultMaxFailures {
		_, err = e.pairing.Pair(wrong.Reveal(), "k", cert) // 锁定
	}
	collect(err)
	for i := 1; i < len(msgs); i++ {
		if msgs[i] != msgs[0] || statuses[i] != statuses[0] {
			t.Errorf("不同拒绝原因的错误信息必须一致: %q vs %q / %q vs %q", msgs[0], msgs[i], statuses[0], statuses[i])
		}
	}
}

func TestConcurrentPairWithSameCodeSucceedsAtMostOnce(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	const n = 16
	var wg sync.WaitGroup
	results := make(chan error, n)
	for range n {
		cert := peerOf(newClientCert(t))
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.pairing.Pair(code, "k", cert)
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	ok := 0
	for err := range results {
		if err == nil {
			ok++
		}
	}
	if ok != 1 || len(e.store.Fingerprints()) != 1 {
		t.Errorf("同一个配对码并发配对必须恰好成功一次: 成功 %d，白名单 %d", ok, len(e.store.Fingerprints()))
	}
}

func TestNoSensitiveValuesInErrorsOrFormatting(t *testing.T) {
	e := newEnv(t)
	iss, err := e.pairing.CreatePairingCode(0)
	if err != nil {
		t.Fatal(err)
	}
	plain := iss.Code.Reveal()
	for _, out := range []string{fmt.Sprintf("%v %+v %#v %s", iss, iss, iss, iss.Code)} {
		if strings.Contains(out, plain) {
			t.Errorf("格式化输出含配对码明文: %s", out)
		}
	}
	wrong, _ := gwcrypto.GeneratePairingCode(e.id.Fingerprint)
	_, err = e.pairing.Pair(wrong.Reveal(), "k", peerOf(newClientCert(t)))
	for _, s := range []string{err.Error(), StatusError(err).Error()} {
		if strings.Contains(s, wrong.Reveal()) || strings.Contains(s, plain) {
			t.Errorf("错误文本含配对码: %s", s)
		}
	}
	e.peers.fail.Store(true)
	_, err = e.pairing.Pair(plain, "k", peerOf(newClientCert(t)))
	if got := StatusError(err).Error(); strings.Contains(got, "磁盘") || strings.Contains(got, plain) {
		t.Errorf("对客户端的错误不得含底层错误或配对码: %s", got)
	}
}

func TestNewPairingValidatesConfig(t *testing.T) {
	e := newEnv(t)
	fp := e.id.Fingerprint
	for name, cfg := range map[string]PairingConfig{
		"无存储":     {ServerFingerprint: fp},
		"空指纹":     {Peers: e.peers},
		"非法指纹":    {ServerFingerprint: "xyz", Peers: e.peers},
		"负TTL":    {ServerFingerprint: fp, Peers: e.peers, DefaultTTL: -1},
		"超限TTL":   {ServerFingerprint: fp, Peers: e.peers, DefaultTTL: MaxPairingTTL + 1},
		"负失败次数上限": {ServerFingerprint: fp, Peers: e.peers, MaxFailures: -1},
	} {
		if _, err := NewPairing(cfg); err == nil {
			t.Errorf("%s 应被拒绝", name)
		}
	}
}

// blockingStore 让 AddPeer 在落盘前停住，用来把“已通过配对码校验、尚未写白名单”的 Pair 固定在这个窗口里。
type blockingStore struct {
	PeerStore
	entered chan struct{}
	release chan struct{}
}

func (b *blockingStore) AddPeer(p state.PairedKernel) error {
	close(b.entered)
	<-b.release
	return b.PeerStore.AddPeer(p)
}

// Unpair（Cancel + ClearPeers）与在途 Pair 并发时，Cancel 必须等在途 Pair 落完盘，随后的 ClearPeers 才能看到并清掉它；
// 否则 Unpair 返回成功后白名单里仍会冒出一个新配对的内核。
func TestCancelWaitsForInFlightPair(t *testing.T) {
	bs := &blockingStore{entered: make(chan struct{}), release: make(chan struct{})}
	e := newEnv(t, func(c *PairingConfig) {
		bs.PeerStore = c.Peers
		c.Peers = bs
	})
	code := e.issue(t)
	cert := newClientCert(t)

	pairDone := make(chan error, 1)
	go func() {
		_, err := e.pairing.Pair(code, "k", peerOf(cert))
		pairDone <- err
	}()
	<-bs.entered

	cancelDone := make(chan struct{})
	go func() {
		e.pairing.Cancel()
		close(cancelDone)
	}()
	select {
	case <-cancelDone:
		t.Fatal("Cancel 在在途 Pair 尚未落盘时就返回了：随后的 ClearPeers 会漏掉这个即将写入的内核")
	case <-time.After(150 * time.Millisecond):
	}

	close(bs.release)
	if err := <-pairDone; err != nil {
		t.Fatalf("Pair: %v", err)
	}
	select {
	case <-cancelDone:
	case <-time.After(10 * time.Second):
		t.Fatal("Pair 结束后 Cancel 仍未返回")
	}
	if n, err := e.store.ClearPeers(); err != nil || n != 1 {
		t.Fatalf("Cancel 返回后 ClearPeers 应清掉刚配对的内核: n=%d err=%v", n, err)
	}
	if got := e.store.Peers(); len(got) != 0 {
		t.Fatalf("Unpair 之后白名单应为空: %+v", got)
	}
}

// 白名单指纹必须由握手证书本身算出：直接调用 Pair 时 PeerAuth.Fingerprint 与证书不一致，不得把错误指纹写进白名单。
func TestPairDerivesFingerprintFromCertificate(t *testing.T) {
	e := newEnv(t)
	code := e.issue(t)
	cert := newClientCert(t)
	pa := peerOf(cert)
	pa.Fingerprint = strings.Repeat("a", 64)
	if _, err := e.pairing.Pair(code, "k", pa); err != nil {
		t.Fatal(err)
	}
	got := e.store.Fingerprints()
	if len(got) != 1 || got[0] != fpOf(cert) {
		t.Fatalf("白名单应记录证书真实指纹 %s，得到 %v", fpOf(cert), got)
	}
}
