package gatewayclient

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/gwcrypto"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const startNs = 1_700_000_000_000_000_000

// fakeClock 是可手动推进的假时钟（并发安全），同时是与它联动的假 [Timers]：Advance 触发到期的定时器。
type fakeClock struct {
	mu      sync.Mutex
	t       time.Time
	timers  []*fakeTimer
	created int // 累计创建的定时器数，测试据此等待“被测代码已重新装填定时器”
}

func newFakeClock(ns int64) *fakeClock { return &fakeClock{t: time.Unix(0, ns).UTC()} }

type fakeTimer struct {
	clk     *fakeClock
	c       chan time.Time
	at      time.Time
	d       time.Duration
	stopped bool
	fired   bool
}

func (t *fakeTimer) C() <-chan time.Time { return t.c }

func (t *fakeTimer) Stop() bool {
	t.clk.mu.Lock()
	defer t.clk.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{clk: c, c: make(chan time.Time, 1), at: c.t.Add(d), d: d}
	c.created++
	if d <= 0 {
		t.fired = true
		t.c <- c.t
	} else {
		c.timers = append(c.timers, t)
	}
	return t
}

// Created 返回累计创建的定时器数。
func (c *fakeClock) Created() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.created
}

// PendingDurations 返回尚未到期也未被停止的定时器的原始时长（按创建顺序）。
func (c *fakeClock) PendingDurations() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			out = append(out, t.d)
		}
	}
	return out
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	live := c.timers[:0]
	for _, t := range c.timers {
		switch {
		case t.stopped || t.fired:
		case !t.at.After(c.t):
			t.fired = true
			t.c <- c.t // 容量 1 且只写一次，不会阻塞
		default:
			live = append(live, t)
		}
	}
	c.timers = live
}

// badClock 返回超出纳秒时间戳范围的时间，使 audit.AppendTx 必然失败（真实的审计写入失败，用来触发事务回滚）。
type badClock struct{}

func (badClock) Now() time.Time { return time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC) }

// fakeSecrets 是内存密钥库，可注入各操作的失败，并记录调用。
type fakeSecrets struct {
	mu      sync.Mutex
	m       map[string][]byte
	setErr  error
	getErr  error
	delErr  error
	sets    int
	deletes int
}

func newFakeSecrets() *fakeSecrets { return &fakeSecrets{m: map[string][]byte{}} }

func (f *fakeSecrets) Set(_ context.Context, id string, v []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets++
	if f.setErr != nil {
		return f.setErr
	}
	f.m[id] = append([]byte(nil), v...)
	return nil
}

func (f *fakeSecrets) Get(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return nil, f.getErr
	}
	v, ok := f.m[id]
	if !ok {
		return nil, secrets.ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (f *fakeSecrets) Delete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletes++
	if f.delErr != nil {
		return f.delErr
	}
	if _, ok := f.m[id]; !ok {
		return secrets.ErrNotFound
	}
	delete(f.m, id)
	return nil
}

func (f *fakeSecrets) ids() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for k := range f.m {
		out = append(out, k)
	}
	return out
}

func (f *fakeSecrets) value(id string) []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m[id]
}

type env struct {
	dir string
	st  *store.Store
	log *audit.Log
	sec *fakeSecrets
	clk *fakeClock
	ps  *PeerStore

	halted atomic.Bool // 假的“内核全局急停状态”，newManager 把它接给 ManagerConfig.HaltState
	bus    *eventbus.Bus
}

// newEnv 在零污染沙箱里用真实迁移集（含 0010_audit.sql 与 0050_gateway.sql）打开 Store 与 PeerStore。
func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	e := &env{dir: filepath.Join(sb.DataHome, "duohelm"), clk: newFakeClock(startNs), sec: newFakeSecrets()}
	st, err := store.Open(context.Background(), e.dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	e.log = audit.New(st, e.clk)
	e.ps = e.newStore(t, e.log, e.sec)
	e.bus = eventbus.New(eventbus.Options{})
	t.Cleanup(e.bus.Close)
	return e
}

func (e *env) newStore(t *testing.T, log *audit.Log, sec secrets.Store) *PeerStore {
	t.Helper()
	ps, err := NewPeerStore(e.st, log, sec, e.clk)
	if err != nil {
		t.Fatalf("NewPeerStore: %v", err)
	}
	return ps
}

// newPeer 生成一份合法的 NewPeer（真实的客户端身份），gateway_id 取 n 的 32 位十六进制。
func newPeer(t *testing.T, n int) NewPeer {
	t.Helper()
	id, err := gwcrypto.GenerateIdentity("kernel-test", 0, nil)
	if err != nil {
		t.Fatalf("GenerateIdentity: %v", err)
	}
	return NewPeer{
		GatewayID:         fmt.Sprintf("%032x", n),
		Name:              "办公室网关",
		Addr:              "192.168.1.20:7443",
		ServerFingerprint: strings.Repeat("ab", 32),
		ClientCertPEM:     id.CertPEM,
		ClientKey:         id.Key,
	}
}

func (e *env) mustSave(t *testing.T, np NewPeer) Peer {
	t.Helper()
	p, err := e.ps.SavePeer(context.Background(), "user", np)
	if err != nil {
		t.Fatalf("SavePeer: %v", err)
	}
	return p
}

// rawExec 绕过 PeerStore 直接写库（构造损坏行、验证表约束）；读池是只读连接，所以走 WithWriteTx。
func (e *env) rawExec(query string, args ...any) (sql.Result, error) {
	var res sql.Result
	err := e.st.WithWriteTx(context.Background(), func(tx *store.WriteTx) error {
		var err error
		res, err = tx.ExecContext(context.Background(), query, args...)
		return err
	})
	return res, err
}

func (e *env) peerRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRow(`SELECT COUNT(*) FROM gateway_peers`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *env) auditRecords(t *testing.T) []audit.Record {
	t.Helper()
	recs, err := e.log.List(context.Background(), 0, 1000, false)
	if err != nil {
		t.Fatalf("audit.List: %v", err)
	}
	return recs
}

// mustVerify 要求审计链全链校验通过且记录数为 want。
func (e *env) mustVerify(t *testing.T, want int64) {
	t.Helper()
	res, err := e.log.Verify(context.Background())
	if err != nil {
		t.Fatalf("audit.Verify: %v", err)
	}
	if res.Records != want {
		t.Fatalf("审计记录数 = %d，期望 %d", res.Records, want)
	}
}

// 全流程：保存 → 读取 → 组装证书 → 解除配对；每一步的表、密钥库与审计都逐项核对。
func TestPeerLifecycle(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	np := newPeer(t, 1)
	keyPEM := np.ClientKey.Bytes()

	saved := e.mustSave(t, np)
	wantKeyID := "gw.key." + np.GatewayID
	if saved.SecretKeyID != wantKeyID || !saved.Enabled || saved.PairedAtNs != startNs {
		t.Fatalf("SavePeer 返回 %+v", saved)
	}
	// 服务端指纹被规范化为小写，客户端指纹由证书算出。
	if saved.ServerFingerprint != np.ServerFingerprint {
		t.Errorf("ServerFingerprint = %q", saved.ServerFingerprint)
	}
	leaf, err := gwcrypto.ParseCertificatePEM(np.ClientCertPEM)
	if err != nil {
		t.Fatal(err)
	}
	if saved.ClientFingerprint != gwcrypto.CertFingerprintSHA256(leaf) {
		t.Errorf("ClientFingerprint = %q", saved.ClientFingerprint)
	}

	got, err := e.ps.GetPeer(ctx, np.GatewayID)
	if err != nil || got != saved {
		t.Fatalf("GetPeer = %+v, %v；期望 %+v", got, err, saved)
	}
	list, err := e.ps.ListPeers(ctx)
	if err != nil || len(list) != 1 || list[0] != saved {
		t.Fatalf("ListPeers = %+v, %v", list, err)
	}

	// 私钥只在密钥库里，且原样存入；SQLite 与审计里没有它。
	if !bytes.Equal(e.sec.value(wantKeyID), keyPEM) {
		t.Fatal("密钥库里的私钥与写入的不一致")
	}
	for _, tbl := range []string{"gateway_peers", "audit_log"} {
		rows, err := e.st.DB().Query(`SELECT * FROM ` + tbl)
		if err != nil {
			t.Fatal(err)
		}
		cols, _ := rows.Columns()
		for rows.Next() {
			dest := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range dest {
				ptrs[i] = &dest[i]
			}
			if err := rows.Scan(ptrs...); err != nil {
				t.Fatal(err)
			}
			for _, v := range dest {
				var s string
				switch x := v.(type) {
				case string:
					s = x
				case []byte:
					s = string(x)
				}
				if strings.Contains(s, "PRIVATE KEY") || strings.Contains(s, string(keyPEM[28:60])) {
					t.Errorf("%s 表里出现了私钥内容", tbl)
				}
			}
		}
		_ = rows.Close()
	}

	cert, err := e.ps.LoadClientCert(ctx, np.GatewayID)
	if err != nil {
		t.Fatalf("LoadClientCert: %v", err)
	}
	if cert.Leaf == nil || gwcrypto.CertFingerprintSHA256(cert.Leaf) != saved.ClientFingerprint || cert.PrivateKey == nil {
		t.Fatalf("LoadClientCert 返回的证书不对: %+v", cert)
	}

	recs := e.auditRecords(t)
	if len(recs) != 1 || recs[0].Action != "gateway.pair" || recs[0].Actor != "user" {
		t.Fatalf("配对后的审计 = %+v", recs)
	}
	wantPayload := `{"addr":"192.168.1.20:7443","client_fingerprint":"` + saved.ClientFingerprint +
		`","gateway_id":"` + np.GatewayID + `","name":"办公室网关","server_fingerprint":"` + saved.ServerFingerprint + `"}`
	if string(recs[0].Payload) != wantPayload {
		t.Fatalf("gateway.pair payload = %s，期望 %s", recs[0].Payload, wantPayload)
	}

	e.clk.Advance(time.Second)
	if err := e.ps.DeletePeer(ctx, "user", np.GatewayID); err != nil {
		t.Fatalf("DeletePeer: %v", err)
	}
	if e.peerRows(t) != 0 || len(e.sec.ids()) != 0 {
		t.Fatalf("解除配对后表行 %d、密钥条目 %v", e.peerRows(t), e.sec.ids())
	}
	if _, err := e.ps.GetPeer(ctx, np.GatewayID); !errors.Is(err, ErrPeerNotFound) {
		t.Fatalf("解除后 GetPeer = %v", err)
	}
	if _, err := e.ps.LoadClientCert(ctx, np.GatewayID); !errors.Is(err, ErrPeerNotFound) {
		t.Fatalf("解除后 LoadClientCert = %v", err)
	}
	if l, err := e.ps.ListPeers(ctx); err != nil || len(l) != 0 {
		t.Fatalf("解除后 ListPeers = %v, %v", l, err)
	}
	recs = e.auditRecords(t)
	if len(recs) != 2 || recs[1].Action != "gateway.unpair" {
		t.Fatalf("解除后的审计 = %+v", recs)
	}
	if want := `{"addr":"192.168.1.20:7443","gateway_id":"` + np.GatewayID + `","name":"办公室网关","server_fingerprint":"` + saved.ServerFingerprint + `"}`; string(recs[1].Payload) != want {
		t.Fatalf("gateway.unpair payload = %s，期望 %s", recs[1].Payload, want)
	}
	for _, r := range recs {
		if bytes.Contains(r.Payload, []byte("PRIVATE")) || strings.Contains(string(r.Payload), wantKeyID) {
			t.Errorf("审计含私钥或私钥条目 id: %s", r.Payload)
		}
	}
	e.mustVerify(t, 2)
}

func TestListPeersOrderAndGetByID(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	b := e.mustSave(t, newPeer(t, 2))
	e.clk.Advance(time.Second)
	a := e.mustSave(t, newPeer(t, 1)) // 后配对、gateway_id 更小：按配对时间排在后面
	list, err := e.ps.ListPeers(ctx)
	if err != nil || len(list) != 2 || list[0] != b || list[1] != a {
		t.Fatalf("ListPeers = %+v, %v", list, err)
	}
	e.mustVerify(t, 2)
}

// 缺失密钥库（daemon 以 --secrets-backend none 启动）：写与读私钥一律 Fail-Closed，且没有任何副作用；读公开信息不受影响。
func TestNilSecretsFailClosed(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	np := newPeer(t, 1)
	saved := e.mustSave(t, np)

	none := e.newStore(t, e.log, nil)
	if _, err := none.SavePeer(ctx, "user", newPeer(t, 2)); !errors.Is(err, ErrSecretsUnavailable) {
		t.Errorf("SavePeer = %v", err)
	}
	if err := none.DeletePeer(ctx, "user", np.GatewayID); !errors.Is(err, ErrSecretsUnavailable) {
		t.Errorf("DeletePeer = %v", err)
	}
	if _, err := none.LoadClientCert(ctx, np.GatewayID); !errors.Is(err, ErrSecretsUnavailable) {
		t.Errorf("LoadClientCert = %v", err)
	}
	// 无副作用：表仍只有第一个网关，私钥仍在，审计只有一条。
	if e.peerRows(t) != 1 || len(e.sec.ids()) != 1 {
		t.Errorf("表行 %d，密钥条目 %v", e.peerRows(t), e.sec.ids())
	}
	e.mustVerify(t, 1)
	// 公开信息仍可读。
	if p, err := none.GetPeer(ctx, np.GatewayID); err != nil || p != saved {
		t.Errorf("GetPeer = %+v, %v", p, err)
	}
	if l, err := none.ListPeers(ctx); err != nil || len(l) != 1 {
		t.Errorf("ListPeers = %v, %v", l, err)
	}
}

func TestNewPeerStoreRejectsNil(t *testing.T) {
	e := newEnv(t)
	if _, err := NewPeerStore(nil, e.log, e.sec, nil); err == nil {
		t.Error("nil store 应报错")
	}
	if _, err := NewPeerStore(e.st, nil, e.sec, nil); err == nil {
		t.Error("nil audit.Log 应报错")
	}
	ps, err := NewPeerStore(e.st, e.log, e.sec, nil)
	if err != nil || ps.clock != SystemClock {
		t.Errorf("nil 时钟应取 SystemClock: %v", err)
	}
}

// 事务失败（审计写入失败）：表、审计与密钥库都回到保存前，没有孤儿私钥；修复后同一网关可以重新配对。
func TestSavePeerTxFailureLeavesNoOrphanKey(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	np := newPeer(t, 1)
	badLog := audit.New(e.st, badClock{})
	ps := e.newStore(t, badLog, e.sec)

	_, err := ps.SavePeer(ctx, "user", np)
	if err == nil {
		t.Fatal("审计写入失败时 SavePeer 应报错")
	}
	if errors.Is(err, ErrKeyCleanup) {
		t.Fatalf("清理成功时不应报 ErrKeyCleanup: %v", err)
	}
	if e.sec.sets != 1 || e.sec.deletes != 1 {
		t.Errorf("密钥库 Set %d 次、Delete %d 次，期望各 1 次", e.sec.sets, e.sec.deletes)
	}
	if ids := e.sec.ids(); len(ids) != 0 {
		t.Fatalf("事务失败后残留孤儿私钥: %v", ids)
	}
	if e.peerRows(t) != 0 {
		t.Fatal("事务失败后表里仍有行")
	}
	e.mustVerify(t, 0)
	if strings.Contains(err.Error(), "PRIVATE") {
		t.Errorf("错误信息含私钥: %v", err)
	}

	// 失败不留后患：用正常的审计重新配对成功。
	e.mustSave(t, np)
	if ids := e.sec.ids(); len(ids) != 1 {
		t.Fatalf("重新配对后密钥条目 = %v", ids)
	}
	e.mustVerify(t, 1)
}

// 事务失败且回滚删私钥也失败：如实返回 ErrKeyCleanup（并说明条目 id），不吞掉原始错误。
func TestSavePeerTxFailureCleanupFailureReported(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	e.sec.delErr = errors.New("密钥库删除失败")
	ps := e.newStore(t, audit.New(e.st, badClock{}), e.sec)
	_, err := ps.SavePeer(context.Background(), "user", np)
	if !errors.Is(err, ErrKeyCleanup) || !strings.Contains(err.Error(), KeyID(np.GatewayID)) || !strings.Contains(err.Error(), "时钟") {
		t.Fatalf("SavePeer = %v", err)
	}
	if e.peerRows(t) != 0 {
		t.Fatal("表里不应有行")
	}
}

// 密钥库写入失败：不写表、不写审计，并尽力删除可能已部分写入的条目。
func TestSavePeerSecretsSetFailure(t *testing.T) {
	e := newEnv(t)
	e.sec.setErr = secrets.ErrUnavailable
	_, err := e.ps.SavePeer(context.Background(), "user", newPeer(t, 1))
	if !errors.Is(err, secrets.ErrUnavailable) {
		t.Fatalf("SavePeer = %v", err)
	}
	if e.peerRows(t) != 0 || len(e.sec.ids()) != 0 {
		t.Fatal("密钥库写入失败后不应有表行或条目")
	}
	e.mustVerify(t, 0)
}

// 提交结果无法确认时（表里已有行）不得删除私钥：误删已提交网关的私钥比残留条目更糟。
func TestRollbackKeyKeepsKeyWhenRowExists(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	e.mustSave(t, np)
	err := e.ps.rollbackKey(context.Background(), np.GatewayID)
	if !errors.Is(err, ErrKeyCleanup) {
		t.Fatalf("rollbackKey = %v", err)
	}
	if e.sec.deletes != 0 || len(e.sec.ids()) != 1 {
		t.Fatalf("行存在时不得删私钥: deletes=%d ids=%v", e.sec.deletes, e.sec.ids())
	}
}

// 回滚清理不受调用方 ctx 取消影响：私钥写入后调用方 ctx 被取消，写事务因此失败，私钥仍被删除（且清理用的 ctx 未被取消）。
func TestSavePeerCancelledContextStillCleansKey(t *testing.T) {
	e := newEnv(t)
	rec := &ctxSecrets{fakeSecrets: e.sec}
	ps := e.newStore(t, e.log, rec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec.onSet = cancel
	if _, err := ps.SavePeer(ctx, "user", newPeer(t, 1)); err == nil {
		t.Fatal("ctx 在私钥写入后被取消，SavePeer 应报错")
	}
	if rec.delCtxErr != nil || e.sec.deletes != 1 || len(e.sec.ids()) != 0 || e.peerRows(t) != 0 {
		t.Fatalf("取消后残留: delCtxErr=%v deletes=%d ids=%v rows=%d", rec.delCtxErr, e.sec.deletes, e.sec.ids(), e.peerRows(t))
	}
	e.mustVerify(t, 0)
}

// 重复配对同一 gateway_id：拒绝，且不覆盖已有私钥（也不触碰密钥库）。
func TestSavePeerDuplicateKeepsOriginalKey(t *testing.T) {
	e := newEnv(t)
	first := newPeer(t, 1)
	e.mustSave(t, first)
	before := append([]byte(nil), e.sec.value(KeyID(first.GatewayID))...)
	sets := e.sec.sets

	second := newPeer(t, 1) // 同 gateway_id、另一份身份
	if _, err := e.ps.SavePeer(context.Background(), "user", second); !errors.Is(err, ErrPeerExists) {
		t.Fatalf("SavePeer = %v", err)
	}
	if e.sec.sets != sets || e.sec.deletes != 0 || !bytes.Equal(e.sec.value(KeyID(first.GatewayID)), before) {
		t.Fatal("重复配对改动了已有私钥")
	}
	e.mustVerify(t, 1)
}

// 并发保存同一 gateway_id：恰好一个成功，其余 ErrPeerExists，私钥是成功者的；并发保存不同网关全部成功；审计链完整。
func TestConcurrentSavePeers(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const dup = 6
	var wg sync.WaitGroup
	errs := make([]error, dup)
	nps := make([]NewPeer, dup)
	for i := range nps {
		nps[i] = newPeer(t, 100)
	}
	for i := 0; i < dup; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.ps.SavePeer(ctx, "user", nps[i])
		}()
	}
	wg.Wait()
	ok, winner := 0, -1
	for i, err := range errs {
		switch {
		case err == nil:
			ok++
			winner = i
		case !errors.Is(err, ErrPeerExists):
			t.Errorf("意外错误: %v", err)
		}
	}
	if ok != 1 {
		t.Fatalf("同一网关并发保存成功 %d 次，期望 1", ok)
	}
	if !bytes.Equal(e.sec.value(KeyID(nps[winner].GatewayID)), nps[winner].ClientKey.Bytes()) {
		t.Fatal("密钥库里的私钥不是成功者的")
	}

	other := make([]NewPeer, 5)
	for i := range other {
		other[i] = newPeer(t, 200+i)
	}
	for i := range other {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.ps.SavePeer(ctx, "user", other[i]); err != nil {
				t.Errorf("SavePeer %d: %v", i, err)
			}
		}()
	}
	wg.Wait()
	if l, err := e.ps.ListPeers(ctx); err != nil || len(l) != 6 {
		t.Fatalf("ListPeers = %d 项, %v", len(l), err)
	}
	e.mustVerify(t, 6)
}

func TestSavePeerRejectsInvalidInput(t *testing.T) {
	other, err := gwcrypto.GenerateIdentity("other", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(np *NewPeer){
		"gateway_id 过短":    func(np *NewPeer) { np.GatewayID = "abc" },
		"gateway_id 大写":    func(np *NewPeer) { np.GatewayID = strings.ToUpper(np.GatewayID[:31]) + "A" },
		"gateway_id 含点":    func(np *NewPeer) { np.GatewayID = np.GatewayID[:31] + "." },
		"name 为空":          func(np *NewPeer) { np.Name = "" },
		"name 超长":          func(np *NewPeer) { np.Name = strings.Repeat("a", MaxNameBytes+1) },
		"name 含控制字符":       func(np *NewPeer) { np.Name = "a\nb" },
		"name 非 UTF-8":     func(np *NewPeer) { np.Name = "a\xffb" },
		"addr 无端口":         func(np *NewPeer) { np.Addr = "gw.example.com" },
		"addr 空主机":         func(np *NewPeer) { np.Addr = ":7443" },
		"addr 端口为 0":       func(np *NewPeer) { np.Addr = "gw:0" },
		"addr 端口过大":        func(np *NewPeer) { np.Addr = "gw:65536" },
		"addr 端口带加号":       func(np *NewPeer) { np.Addr = "gw:+80" },
		"addr 端口带前导零":      func(np *NewPeer) { np.Addr = "gw:080" },
		"addr 端口多个前导零":     func(np *NewPeer) { np.Addr = "gw:00443" },
		"addr 端口非数字":       func(np *NewPeer) { np.Addr = "gw:http" },
		"addr 主机含空白":       func(np *NewPeer) { np.Addr = "g w:80" },
		"addr 含控制字符":       func(np *NewPeer) { np.Addr = "gw:80\r" },
		"指纹过短":             func(np *NewPeer) { np.ServerFingerprint = "abcd" },
		"指纹非十六进制":          func(np *NewPeer) { np.ServerFingerprint = strings.Repeat("zz", 32) },
		"指纹为空":             func(np *NewPeer) { np.ServerFingerprint = "" },
		"证书不是 PEM":         func(np *NewPeer) { np.ClientCertPEM = []byte("not a cert") },
		"证书为空":             func(np *NewPeer) { np.ClientCertPEM = nil },
		"私钥为空":             func(np *NewPeer) { np.ClientKey = nil },
		"私钥与证书不匹配":         func(np *NewPeer) { np.ClientKey = other.Key },
		"私钥不是 PEM":         func(np *NewPeer) { np.ClientKey = gwcrypto.PrivateKeyPEM("garbage") },
		"私钥超过密钥库单条目上限":     func(np *NewPeer) { np.ClientKey = gwcrypto.PrivateKeyPEM(strings.Repeat("x", secrets.MaxValueSize+1)) },
		"证书带多余尾随内容":        func(np *NewPeer) { np.ClientCertPEM = append(append([]byte(nil), np.ClientCertPEM...), "junk"...) },
		"证书前有垃圾":           func(np *NewPeer) { np.ClientCertPEM = append([]byte("junk\n"), np.ClientCertPEM...) },
		"server_fp 带冒号写法错": func(np *NewPeer) { np.ServerFingerprint = strings.Repeat("ab;", 31) + "ab" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			np := newPeer(t, 1)
			mutate(&np)
			_, err := e.ps.SavePeer(context.Background(), "user", np)
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("SavePeer = %v，期望 ErrInvalid", err)
			}
			if e.sec.sets != 0 || e.sec.deletes != 0 || e.peerRows(t) != 0 {
				t.Fatalf("非法输入产生了副作用: sets=%d deletes=%d rows=%d", e.sec.sets, e.sec.deletes, e.peerRows(t))
			}
			e.mustVerify(t, 0)
			if strings.Contains(err.Error(), "PRIVATE KEY") || strings.Contains(err.Error(), "garbage") {
				t.Errorf("错误信息回显了输入: %v", err)
			}
		})
	}
}

func TestSavePeerAcceptsBoundariesAndColonFingerprint(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	np.Name = strings.Repeat("名", MaxNameBytes/3) + "a" // 恰好 64 字节
	np.Addr = "[::1]:65535"
	pairs := make([]string, 32)
	for i := range pairs {
		pairs[i] = "AB"
	}
	np.ServerFingerprint = strings.Join(pairs, ":") // 大写冒号写法被规范化
	p := e.mustSave(t, np)
	if p.ServerFingerprint != strings.Repeat("ab", 32) || p.Addr != "[::1]:65535" || len(p.Name) != MaxNameBytes {
		t.Fatalf("SavePeer = %+v", p)
	}
	if got, err := e.ps.GetPeer(context.Background(), np.GatewayID); err != nil || got != p {
		t.Fatalf("GetPeer = %+v, %v", got, err)
	}
}

func TestInvalidGatewayIDOnReads(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.ps.GetPeer(ctx, "../x"); !errors.Is(err, ErrInvalid) {
		t.Errorf("GetPeer = %v", err)
	}
	if err := e.ps.DeletePeer(ctx, "user", "gw.key."+strings.Repeat("0", 25)); !errors.Is(err, ErrInvalid) {
		t.Errorf("DeletePeer = %v", err)
	}
	if _, err := e.ps.LoadClientCert(ctx, ""); !errors.Is(err, ErrInvalid) {
		t.Errorf("LoadClientCert = %v", err)
	}
	if e.sec.deletes != 0 {
		t.Error("非法 id 不得触碰密钥库")
	}
}

func TestDeletePeerNotFound(t *testing.T) {
	e := newEnv(t)
	err := e.ps.DeletePeer(context.Background(), "user", fmt.Sprintf("%032x", 9))
	if !errors.Is(err, ErrPeerNotFound) {
		t.Fatalf("DeletePeer = %v", err)
	}
	if e.sec.deletes != 0 {
		t.Error("不存在的网关不得删除密钥条目")
	}
	e.mustVerify(t, 0)
}

// 解除配对的审计写入失败：整个事务回滚，表行与私钥都保留。
func TestDeletePeerTxFailureKeepsEverything(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	e.mustSave(t, np)
	ps := e.newStore(t, audit.New(e.st, badClock{}), e.sec)
	if err := ps.DeletePeer(context.Background(), "user", np.GatewayID); err == nil {
		t.Fatal("审计失败时 DeletePeer 应报错")
	}
	if e.peerRows(t) != 1 || len(e.sec.ids()) != 1 || e.sec.deletes != 0 {
		t.Fatalf("回滚后: rows=%d ids=%v deletes=%d", e.peerRows(t), e.sec.ids(), e.sec.deletes)
	}
	e.mustVerify(t, 1)
	if _, err := e.ps.LoadClientCert(context.Background(), np.GatewayID); err != nil {
		t.Errorf("回滚后 LoadClientCert: %v", err)
	}
}

// 提交后删私钥失败：网关已解除配对，错误是 ErrKeyCleanup；密钥条目已经缺失（ErrNotFound）不算错误。
func TestDeletePeerKeyCleanup(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	e.mustSave(t, np)
	e.sec.delErr = errors.New("密钥库不可达")
	err := e.ps.DeletePeer(context.Background(), "user", np.GatewayID)
	if !errors.Is(err, ErrKeyCleanup) {
		t.Fatalf("DeletePeer = %v", err)
	}
	if e.peerRows(t) != 0 {
		t.Fatal("表行应已删除")
	}
	e.mustVerify(t, 2)

	np2 := newPeer(t, 2)
	e.mustSave(t, np2)
	e.sec.delErr = nil
	delete(e.sec.m, KeyID(np2.GatewayID)) // 条目已经不在
	if err := e.ps.DeletePeer(context.Background(), "user", np2.GatewayID); err != nil {
		t.Fatalf("条目已缺失时 DeletePeer = %v", err)
	}
}

// 解除配对不受调用方 ctx 取消影响的清理：写事务成功后 ctx 取消不会残留私钥（用已取消 ctx 无法跑事务，所以只验证传给密钥库的 ctx 未取消）。
func TestDeletePeerKeyCleanupUsesDetachedContext(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	e.mustSave(t, np)
	rec := &ctxSecrets{fakeSecrets: e.sec}
	ps := e.newStore(t, e.log, rec)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rec.onDelete = cancel // 在删除私钥之前（事务已提交）取消调用方 ctx
	if err := ps.DeletePeer(ctx, "user", np.GatewayID); err != nil {
		t.Fatalf("DeletePeer = %v", err)
	}
	if rec.delCtxErr != nil || len(e.sec.ids()) != 0 {
		t.Fatalf("清理用的 ctx 被取消: %v, 残留 %v", rec.delCtxErr, e.sec.ids())
	}
}

// ctxSecrets 在 Set / Delete 里触发回调（用来在两步之间取消调用方 ctx），并记录 Delete 收到的 ctx 状态。
type ctxSecrets struct {
	*fakeSecrets
	onSet, onDelete func()
	delCtxErr       error
}

func (c *ctxSecrets) Set(ctx context.Context, id string, v []byte) error {
	err := c.fakeSecrets.Set(ctx, id, v)
	if c.onSet != nil {
		c.onSet()
	}
	return err
}

func (c *ctxSecrets) Delete(ctx context.Context, id string) error {
	if c.onDelete != nil {
		c.onDelete()
	}
	c.delCtxErr = ctx.Err()
	return c.fakeSecrets.Delete(ctx, id)
}

func TestLoadClientCertFailures(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	np := newPeer(t, 1)
	e.mustSave(t, np)
	keyID := KeyID(np.GatewayID)

	if _, err := e.ps.LoadClientCert(ctx, fmt.Sprintf("%032x", 7)); !errors.Is(err, ErrPeerNotFound) {
		t.Errorf("未知网关: %v", err)
	}

	// 密钥库里的私钥与证书不匹配（被替换）。
	other, err := gwcrypto.GenerateIdentity("other", 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	good := e.sec.value(keyID)
	e.sec.m[keyID] = other.Key.Bytes()
	_, err = e.ps.LoadClientCert(ctx, np.GatewayID)
	if !errors.Is(err, ErrCorruptPeer) {
		t.Errorf("私钥被替换: %v", err)
	}
	if err != nil && (strings.Contains(err.Error(), "PRIVATE") || strings.Contains(err.Error(), string(other.Key.Bytes()[30:50]))) {
		t.Errorf("错误信息含私钥: %v", err)
	}
	e.sec.m[keyID] = good

	// 私钥条目缺失：错误链里能判别 ErrNotFound，且不是 ErrCorruptPeer 之外的成功。
	delete(e.sec.m, keyID)
	if _, err := e.ps.LoadClientCert(ctx, np.GatewayID); !errors.Is(err, secrets.ErrNotFound) {
		t.Errorf("私钥缺失: %v", err)
	}
	// 密钥库读取失败。
	e.sec.m[keyID] = good
	e.sec.getErr = secrets.ErrUnavailable
	if _, err := e.ps.LoadClientCert(ctx, np.GatewayID); !errors.Is(err, secrets.ErrUnavailable) {
		t.Errorf("密钥库不可用: %v", err)
	}
	e.sec.getErr = nil
	if _, err := e.ps.LoadClientCert(ctx, np.GatewayID); err != nil {
		t.Errorf("恢复后: %v", err)
	}
}

// 读取到不合法的行是 ErrCorruptPeer（状态未知），而不是“没有网关”；DeletePeer 也不会按被篡改的行删除任何东西。
func TestCorruptRowsFailClosed(t *testing.T) {
	e0 := newEnv(t)
	np0 := newPeer(t, 1)
	good := e0.mustSave(t, np0)
	otherCert := newPeer(t, 2).ClientCertPEM

	type row struct {
		id, name, addr, srvFP, cert, cliFP, keyID any
		enabled, paired                           any
	}
	base := row{good.GatewayID, good.Name, good.Addr, good.ServerFingerprint, good.ClientCertPEM, good.ClientFingerprint, good.SecretKeyID, int64(1), good.PairedAtNs}
	cases := map[string]func(r *row){
		"gateway_id 非十六进制": func(r *row) { r.id = strings.Repeat("z", 32) },
		"name 为空":          func(r *row) { r.name = "" },
		"addr 非法":          func(r *row) { r.addr = "nohost" },
		"addr 端口带前导零":      func(r *row) { r.addr = "gw:0080" },
		"服务端指纹大写":          func(r *row) { r.srvFP = strings.ToUpper(good.ServerFingerprint) },
		"服务端指纹为空":          func(r *row) { r.srvFP = "" },
		"证书不是 PEM":         func(r *row) { r.cert = "x" },
		"客户端指纹与证书不一致":      func(r *row) { r.cliFP = strings.Repeat("0", 64) },
		"证书被换成另一份":         func(r *row) { r.cert = string(otherCert) },
		"私钥条目 id 被篡改":      func(r *row) { r.keyID = "other.secret" },
		"paired_at_ns 为 0": func(r *row) { r.paired = int64(0) },
		"paired_at_ns 是文本": func(r *row) { r.paired = "x" },
		"name 是 blob":      func(r *row) { r.name = []byte("blob") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			r := base
			mutate(&r)
			if _, err := e.rawExec(`INSERT INTO gateway_peers VALUES (?,?,?,?,?,?,?,?,?)`,
				r.id, r.name, r.addr, r.srvFP, r.cert, r.cliFP, r.keyID, r.enabled, r.paired); err != nil {
				t.Fatalf("插入测试行: %v", err)
			}
			e.sec.m[KeyID(good.GatewayID)] = []byte("k")
			ctx := context.Background()
			if _, err := e.ps.ListPeers(ctx); !errors.Is(err, ErrCorruptPeer) {
				t.Errorf("ListPeers = %v", err)
			}
			if id, ok := r.id.(string); ok && validateGatewayID(id) == nil {
				if _, err := e.ps.GetPeer(ctx, id); !errors.Is(err, ErrCorruptPeer) {
					t.Errorf("GetPeer = %v", err)
				}
				if err := e.ps.DeletePeer(ctx, "user", id); !errors.Is(err, ErrCorruptPeer) {
					t.Errorf("DeletePeer = %v", err)
				}
				if _, err := e.ps.LoadClientCert(ctx, id); !errors.Is(err, ErrCorruptPeer) {
					t.Errorf("LoadClientCert = %v", err)
				}
			}
			if e.peerRows(t) != 1 || e.sec.deletes != 0 || len(e.sec.ids()) != 1 {
				t.Errorf("损坏行的读写不得改动任何东西: rows=%d deletes=%d", e.peerRows(t), e.sec.deletes)
			}
			e.mustVerify(t, 0)
		})
	}
}

// 迁移 0050 的登记与表约束；README 登记了 0050。
func TestMigrationShape(t *testing.T) {
	e := newEnv(t)
	var v int
	if err := e.st.DB().QueryRow(`SELECT version FROM schema_migrations WHERE name = 'gateway'`).Scan(&v); err != nil || v != 50 {
		t.Fatalf("schema_migrations: version=%d err=%v", v, err)
	}
	np := newPeer(t, 1)
	p := e.mustSave(t, np)
	_, err := e.rawExec(`INSERT INTO gateway_peers VALUES (?,?,?,?,?,?,?,2,1)`,
		fmt.Sprintf("%032x", 5), "n", "h:1", p.ServerFingerprint, p.ClientCertPEM, p.ClientFingerprint, "k")
	if err == nil {
		t.Error("enabled = 2 应被 CHECK 拒绝")
	}
	_, err = e.rawExec(`INSERT INTO gateway_peers VALUES (?,?,?,?,?,?,?,1,1)`,
		p.GatewayID, "n", "h:1", p.ServerFingerprint, p.ClientCertPEM, p.ClientFingerprint, "k")
	if err == nil {
		t.Error("重复 gateway_id 应被主键拒绝")
	}
	readme, err := os.ReadFile(filepath.Join("..", "store", "migrations", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "0050_gateway.sql") {
		t.Error("migrations/README.md 未登记 0050_gateway.sql")
	}
}

// 重新打开同一数据库：已配对网关与私钥引用都保持（持久化）。
func TestPersistsAcrossReopen(t *testing.T) {
	e := newEnv(t)
	np := newPeer(t, 1)
	saved := e.mustSave(t, np)
	if err := e.st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), e.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	ps, err := NewPeerStore(st, audit.New(st, e.clk), e.sec, e.clk)
	if err != nil {
		t.Fatal(err)
	}
	got, err := ps.GetPeer(context.Background(), np.GatewayID)
	if err != nil || got != saved {
		t.Fatalf("GetPeer = %+v, %v", got, err)
	}
	if _, err := ps.LoadClientCert(context.Background(), np.GatewayID); err != nil {
		t.Fatalf("LoadClientCert: %v", err)
	}
}

// 非法 actor 由 audit 在写事务内拒绝：SavePeer 失败、表无行、私钥被回滚删除（不留孤儿私钥），审计链仍为空。
func TestSavePeerInvalidActorLeavesNoOrphanKey(t *testing.T) {
	for _, actor := range []string{"", "a\nb", strings.Repeat("a", audit.MaxActorBytes+1)} {
		e := newEnv(t)
		if _, err := e.ps.SavePeer(context.Background(), actor, newPeer(t, 1)); !errors.Is(err, audit.ErrInvalidEntry) {
			t.Fatalf("actor=%q: err = %v，期望 audit.ErrInvalidEntry", actor, err)
		}
		if ids := e.sec.ids(); len(ids) != 0 {
			t.Errorf("actor=%q: 残留孤儿私钥 %v", actor, ids)
		}
		if e.peerRows(t) != 0 {
			t.Errorf("actor=%q: 表里不应有行", actor)
		}
		e.mustVerify(t, 0)
	}
}

// 同一行两个指纹都不合法时，报错固定指向 server_fingerprint（不依赖 map 遍历顺序）。
func TestValidateRowErrorIsDeterministic(t *testing.T) {
	e := newEnv(t)
	p := e.mustSave(t, newPeer(t, 1))
	p.ServerFingerprint = strings.ToUpper(p.ServerFingerprint)
	p.ClientFingerprint = strings.ToUpper(p.ClientFingerprint)
	for i := 0; i < 200; i++ {
		err := validateRow(p)
		if err == nil || !strings.HasPrefix(err.Error(), "server_fingerprint") {
			t.Fatalf("第 %d 次: err = %v，期望固定指向 server_fingerprint", i, err)
		}
	}
}
