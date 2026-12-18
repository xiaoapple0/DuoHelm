package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const startNs = 1_700_000_000_000_000_000

// fakeClock 是可手动推进的假时钟（并发安全）。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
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
}

type env struct {
	dir string
	st  *store.Store
	log *audit.Log
	clk *fakeClock
	s   *Store
}

// newEnv 在零污染沙箱里用真实迁移集（含 0010_audit.sql 与 0060_remote.sql）打开 Store 与 remote.Store。
func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	e := &env{dir: filepath.Join(sb.DataHome, "duohelm"), clk: &fakeClock{t: time.Unix(0, startNs).UTC()}}
	st, err := store.Open(context.Background(), e.dir)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	e.st = st
	e.log = audit.New(st, e.clk)
	s, err := New(st, e.log, e.clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	e.s = s
	return e
}

var cli = Origin{Actor: "user", Client: "cli"}

func ctx() context.Context { return context.Background() }

// tokenHash 返回确定的、与 n 相关的会话令牌哈希。
func tokenHash(n int) string { return SessionTokenHash([]byte(fmt.Sprintf("cookie-plaintext-%d", n))) }

func (e *env) pair(t *testing.T, name string, role Role, n int) Device {
	t.Helper()
	d, err := e.s.Pair(ctx(), cli, PairParams{Name: name, Role: role, SessionTokenHash: tokenHash(n)})
	if err != nil {
		t.Fatalf("Pair(%s): %v", name, err)
	}
	return d
}

func (e *env) passkey(t *testing.T, deviceID, cred string) Passkey {
	t.Helper()
	pk, err := e.s.RegisterPasskey(ctx(), cli, PasskeyParams{
		DeviceID: deviceID, CredID: cred, PublicKeyCOSE: []byte{0xa5, 0x01, 0x02}, SignCount: 0, RPID: "duohelm.example.ts.net",
	})
	if err != nil {
		t.Fatalf("RegisterPasskey(%s): %v", cred, err)
	}
	return pk
}

func (e *env) records(t *testing.T) []audit.Record {
	t.Helper()
	recs, err := e.log.List(ctx(), 0, 1000, false)
	if err != nil {
		t.Fatalf("audit.List: %v", err)
	}
	return recs
}

func payloadOf(t *testing.T, r audit.Record) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.Payload, &m); err != nil {
		t.Fatalf("payload %s: %v", r.Payload, err)
	}
	return m
}

// lastRecord 断言审计链上恰有 n 条记录并返回最后一条。
func (e *env) lastRecord(t *testing.T, n int) audit.Record {
	t.Helper()
	recs := e.records(t)
	if len(recs) != n {
		t.Fatalf("审计记录 %d 条，期望 %d：%+v", len(recs), n, recs)
	}
	if n == 0 {
		return audit.Record{}
	}
	return recs[n-1]
}

func (e *env) exec(t *testing.T, query string, args ...any) error {
	t.Helper()
	return e.st.WithWriteTx(ctx(), func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx(), query, args...)
		return err
	})
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRowContext(ctx(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (e *env) verify(t *testing.T) {
	t.Helper()
	if _, err := e.log.Verify(ctx()); err != nil {
		t.Fatalf("审计链校验失败: %v", err)
	}
}

func TestSessionTokenHashVector(t *testing.T) {
	// SHA-256("abc")
	const want = "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	if got := SessionTokenHash([]byte("abc")); got != want {
		t.Fatalf("SessionTokenHash = %s，期望 %s", got, want)
	}
}

// ---- 配置 ----

func TestSettingsDefaultIsDisabled(t *testing.T) {
	e := newEnv(t)
	got, err := e.s.GetSettings(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if got.Enabled || got.ListenAddr != "" || got.TLSMode != TLSAutoCA || len(got.AllowedHosts) != 0 || got.UpdatedAtNs != 0 {
		t.Fatalf("默认配置应是未启用：%+v", got)
	}
	if n := e.count(t, "remote_settings"); n != 0 {
		t.Fatalf("没有写入前 remote_settings 应无行，实际 %d", n)
	}
}

func TestEnableDisableLifecycleWithAudit(t *testing.T) {
	e := newEnv(t)
	cert, key := filepath.Join(t.TempDir(), "c.pem"), filepath.Join(t.TempDir(), "k.pem")
	got, err := e.s.Enable(ctx(), Origin{Actor: "user", Client: "cli"}, Settings{
		ListenAddr: "127.0.0.1:8443", TLSMode: TLSFiles, TLSCertPath: cert, TLSKeyPath: key,
		AllowedHosts: []string{"Box.Tailnet.TS.net", "192.168.1.5"},
	})
	if err != nil {
		t.Fatalf("Enable: %v", err)
	}
	if !got.Enabled || got.UpdatedAtNs != startNs || got.AllowedHosts[0] != "box.tailnet.ts.net" {
		t.Fatalf("Enable 返回 %+v", got)
	}
	read, err := e.s.GetSettings(ctx())
	if err != nil || fmt.Sprint(read) != fmt.Sprint(got) {
		t.Fatalf("GetSettings = %+v, %v；期望 %+v", read, err, got)
	}
	r := e.lastRecord(t, 1)
	p := payloadOf(t, r)
	if r.Action != ActionEnable || r.Actor != "user" || p["client"] != "cli" || p["listen_addr"] != "127.0.0.1:8443" ||
		p["tls_mode"] != "files" || p["was_enabled"] != false || fmt.Sprint(p["allowed_hosts"]) != "[box.tailnet.ts.net 192.168.1.5]" {
		t.Fatalf("remote.enable 审计 = %s %s", r.Action, r.Payload)
	}
	if _, ok := p["remote_addr"]; ok {
		t.Fatalf("本机 CLI 不应有 remote_addr：%s", r.Payload)
	}

	// 已启用时再次 Enable = 修改配置，同样写审计，was_enabled 为真。
	e.clk.Advance(time.Second)
	if _, err := e.s.Enable(ctx(), cli, Settings{ListenAddr: "0.0.0.0:9443", TLSMode: TLSAutoCA}); err != nil {
		t.Fatalf("再次 Enable: %v", err)
	}
	r = e.lastRecord(t, 2)
	if p := payloadOf(t, r); p["was_enabled"] != true || p["listen_addr"] != "0.0.0.0:9443" || p["tls_cert_path"] != "" {
		t.Fatalf("第二次 remote.enable 审计 = %s", r.Payload)
	}
	read, _ = e.s.GetSettings(ctx())
	if read.ListenAddr != "0.0.0.0:9443" || read.TLSMode != TLSAutoCA || read.TLSCertPath != "" || len(read.AllowedHosts) != 0 || read.UpdatedAtNs != startNs+int64(time.Second) {
		t.Fatalf("第二次 Enable 后配置 = %+v", read)
	}

	// Disable：保留其余配置，写审计；再次 Disable 是幂等空操作。
	e.clk.Advance(time.Second)
	if err := e.s.Disable(ctx(), cli); err != nil {
		t.Fatalf("Disable: %v", err)
	}
	r = e.lastRecord(t, 3)
	if r.Action != ActionDisable {
		t.Fatalf("remote.disable 审计 = %s", r.Action)
	}
	read, _ = e.s.GetSettings(ctx())
	if read.Enabled || read.ListenAddr != "0.0.0.0:9443" || read.UpdatedAtNs != startNs+2*int64(time.Second) {
		t.Fatalf("Disable 后配置 = %+v", read)
	}
	if err := e.s.Disable(ctx(), cli); err != nil {
		t.Fatalf("重复 Disable: %v", err)
	}
	e.lastRecord(t, 3)
	e.verify(t)
}

func TestDisableWithoutRowIsNoop(t *testing.T) {
	e := newEnv(t)
	if err := e.s.Disable(ctx(), cli); err != nil {
		t.Fatal(err)
	}
	e.lastRecord(t, 0)
	if n := e.count(t, "remote_settings"); n != 0 {
		t.Fatalf("没有行时 Disable 不应创建行，实际 %d 行", n)
	}
}

// 配置损坏时仍必须能关闭远程管理（只读 enabled 一列），而读取方 Fail-Closed。
func TestDisableWorksOnCorruptSettings(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.Enable(ctx(), cli, Settings{ListenAddr: "127.0.0.1:8443", TLSMode: TLSAutoCA}); err != nil {
		t.Fatal(err)
	}
	if err := e.exec(t, `UPDATE remote_settings SET allowed_hosts_json = 'null'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetSettings(ctx()); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("损坏配置应返回 ErrCorrupt，实际 %v", err)
	}
	if err := e.s.Disable(ctx(), cli); err != nil {
		t.Fatalf("损坏配置下 Disable 应成功: %v", err)
	}
	var enabled int
	if err := e.st.DB().QueryRowContext(ctx(), `SELECT enabled FROM remote_settings`).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("enabled = %d, %v", enabled, err)
	}
	e.lastRecord(t, 2) // enable + disable
}

func TestEnableRejectsInvalid(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "x.pem")
	ok := func() Settings { return Settings{ListenAddr: "127.0.0.1:8443", TLSMode: TLSAutoCA} }
	many := make([]string, MaxAllowedHosts+1)
	for i := range many {
		many[i] = fmt.Sprintf("h%d", i)
	}
	cases := map[string]struct {
		o  Origin
		in func() Settings
	}{
		"空地址":         {cli, func() Settings { s := ok(); s.ListenAddr = ""; return s }},
		"无端口":         {cli, func() Settings { s := ok(); s.ListenAddr = "127.0.0.1"; return s }},
		"端口 0":        {cli, func() Settings { s := ok(); s.ListenAddr = "127.0.0.1:0"; return s }},
		"端口过大":        {cli, func() Settings { s := ok(); s.ListenAddr = "127.0.0.1:65536"; return s }},
		"端口带正号":       {cli, func() Settings { s := ok(); s.ListenAddr = "127.0.0.1:+8443"; return s }},
		"端口前导零":       {cli, func() Settings { s := ok(); s.ListenAddr = "127.0.0.1:08443"; return s }},
		"空主机":         {cli, func() Settings { s := ok(); s.ListenAddr = ":8443"; return s }},
		"主机含空白":       {cli, func() Settings { s := ok(); s.ListenAddr = "a b:8443"; return s }},
		"地址含控制字符":     {cli, func() Settings { s := ok(); s.ListenAddr = "127.0.0.1:8443\n"; return s }},
		"未知 tls_mode": {cli, func() Settings { s := ok(); s.TLSMode = "plain"; return s }},
		"空 tls_mode":  {cli, func() Settings { s := ok(); s.TLSMode = ""; return s }},
		"auto_ca 带路径": {cli, func() Settings { s := ok(); s.TLSCertPath = abs; return s }},
		"files 缺私钥":   {cli, func() Settings { s := ok(); s.TLSMode = TLSFiles; s.TLSCertPath = abs; return s }},
		"files 相对路径": {cli, func() Settings {
			s := ok()
			s.TLSMode, s.TLSCertPath, s.TLSKeyPath = TLSFiles, abs, "key.pem"
			return s
		}},
		"Host 过多":        {cli, func() Settings { s := ok(); s.AllowedHosts = many; return s }},
		"Host 为空串":       {cli, func() Settings { s := ok(); s.AllowedHosts = []string{""}; return s }},
		"Host 含斜杠":       {cli, func() Settings { s := ok(); s.AllowedHosts = []string{"a/b"}; return s }},
		"Host 含空白":       {cli, func() Settings { s := ok(); s.AllowedHosts = []string{"a b"}; return s }},
		"Host 大小写重复":     {cli, func() Settings { s := ok(); s.AllowedHosts = []string{"A.com", "a.COM"}; return s }},
		"client 为空":      {Origin{Actor: "user"}, ok},
		"client 含控制字符":   {Origin{Actor: "user", Client: "c\x00"}, ok},
		"remote_addr 超长": {Origin{Actor: "user", Client: "web", RemoteAddr: strings.Repeat("a", MaxRemoteAddrBytes+1)}, ok},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			_, err := e.s.Enable(ctx(), c.o, c.in())
			if !errors.Is(err, ErrInvalid) {
				t.Fatalf("应返回 ErrInvalid，实际 %v", err)
			}
			if n := e.count(t, "remote_settings"); n != 0 {
				t.Fatalf("非法参数不应写库，remote_settings 有 %d 行", n)
			}
			e.lastRecord(t, 0)
		})
	}
}

// ---- 设备 ----

func TestPairPersistsHashOnlyAndAudits(t *testing.T) {
	e := newEnv(t)
	e.s.rand = bytes.NewReader(bytes.Repeat([]byte{0xab}, 16))
	const plain = "cookie-plaintext-1"
	o := Origin{Actor: "user", Client: "cli", RemoteAddr: "127.0.0.1:5555"}
	d, err := e.s.Pair(ctx(), o, PairParams{Name: "我的手机", Role: RoleOps, SessionTokenHash: tokenHash(1)})
	if err != nil {
		t.Fatal(err)
	}
	if d.DeviceID != strings.Repeat("ab", 16) || d.Name != "我的手机" || d.Role != RoleOps ||
		d.CreatedAtNs != startNs || d.LastSeenNs != startNs || d.Revoked() {
		t.Fatalf("Pair 返回 %+v", d)
	}
	got, err := e.s.GetDevice(ctx(), d.DeviceID)
	if err != nil || got != d {
		t.Fatalf("GetDevice = %+v, %v；期望 %+v", got, err, d)
	}
	var hash string
	if err := e.st.DB().QueryRowContext(ctx(), `SELECT session_token_hash FROM remote_devices`).Scan(&hash); err != nil || hash != tokenHash(1) {
		t.Fatalf("库里的 session_token_hash = %q, %v", hash, err)
	}
	r := e.lastRecord(t, 1)
	p := payloadOf(t, r)
	if r.Action != ActionPair || p["device_id"] != d.DeviceID || p["role"] != "ops" || p["name"] != "我的手机" ||
		p["client"] != "cli" || p["remote_addr"] != "127.0.0.1:5555" {
		t.Fatalf("remote.pair 审计 = %s", r.Payload)
	}
	assertNoSecretLeak(t, e, plain, tokenHash(1))
	e.verify(t)
}

// assertNoSecretLeak 断言三张表与审计 payload 里都不含给定的明文或哈希（审计里哈希同样不应出现）。
func assertNoSecretLeak(t *testing.T, e *env, plain, hash string) {
	t.Helper()
	for _, r := range e.records(t) {
		if bytes.Contains(r.Payload, []byte(plain)) || bytes.Contains(r.Payload, []byte(hash)) {
			t.Errorf("审计 payload 含令牌明文或哈希：%s", r.Payload)
		}
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM remote_devices WHERE instr(device_id || name || role || session_token_hash, ?) > 0`,
		`SELECT COUNT(*) FROM remote_passkeys WHERE instr(cred_id || device_id || rp_id, ?) > 0`,
	} {
		var n int
		if err := e.st.DB().QueryRowContext(ctx(), q, plain).Scan(&n); err != nil || n != 0 {
			t.Errorf("表中出现令牌明文：%d, %v（%s）", n, err, q)
		}
	}
}

func TestPairRejectsInvalid(t *testing.T) {
	good := PairParams{Name: "d", Role: RoleReadonly, SessionTokenHash: tokenHash(1)}
	cases := map[string]PairParams{
		"空名":       {Name: "", Role: good.Role, SessionTokenHash: good.SessionTokenHash},
		"名过长":      {Name: strings.Repeat("a", MaxNameBytes+1), Role: good.Role, SessionTokenHash: good.SessionTokenHash},
		"名含控制字符":   {Name: "a\nb", Role: good.Role, SessionTokenHash: good.SessionTokenHash},
		"名非 UTF-8": {Name: "a\xffb", Role: good.Role, SessionTokenHash: good.SessionTokenHash},
		"未知角色":     {Name: "d", Role: "root", SessionTokenHash: good.SessionTokenHash},
		"空角色":      {Name: "d", Role: "", SessionTokenHash: good.SessionTokenHash},
		"角色大小写":    {Name: "d", Role: "Admin", SessionTokenHash: good.SessionTokenHash},
		"哈希过短":     {Name: "d", Role: good.Role, SessionTokenHash: "abc"},
		"哈希大写":     {Name: "d", Role: good.Role, SessionTokenHash: strings.ToUpper(good.SessionTokenHash)},
		"哈希非十六进制":  {Name: "d", Role: good.Role, SessionTokenHash: strings.Repeat("g", TokenHashLen)},
		"哈希为明文":    {Name: "d", Role: good.Role, SessionTokenHash: "cookie-plaintext-1"},
	}
	for name, p := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if _, err := e.s.Pair(ctx(), cli, p); !errors.Is(err, ErrInvalid) {
				t.Fatalf("应返回 ErrInvalid，实际 %v", err)
			}
			if n := e.count(t, "remote_devices"); n != 0 {
				t.Fatalf("非法参数不应写库，%d 行", n)
			}
			e.lastRecord(t, 0)
		})
	}
}

func TestPairDuplicateTokenHash(t *testing.T) {
	e := newEnv(t)
	e.pair(t, "a", RoleReadonly, 1)
	_, err := e.s.Pair(ctx(), cli, PairParams{Name: "b", Role: RoleAdmin, SessionTokenHash: tokenHash(1)})
	if !errors.Is(err, ErrTokenHashInUse) {
		t.Fatalf("应返回 ErrTokenHashInUse，实际 %v", err)
	}
	if n := e.count(t, "remote_devices"); n != 1 {
		t.Fatalf("重复哈希不应新增设备：%d 行", n)
	}
	e.lastRecord(t, 1)
}

func TestPairRandFailureWritesNothing(t *testing.T) {
	e := newEnv(t)
	e.s.rand = bytes.NewReader([]byte{1, 2, 3}) // 不足 16 字节
	if _, err := e.s.Pair(ctx(), cli, PairParams{Name: "a", Role: RoleReadonly, SessionTokenHash: tokenHash(1)}); err == nil {
		t.Fatal("随机源不足应失败")
	}
	if e.count(t, "remote_devices") != 0 {
		t.Fatal("随机源失败不应写库")
	}
	e.lastRecord(t, 0)
}

func TestGetDeviceErrors(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.GetDevice(ctx(), "nope"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("格式非法应 ErrInvalid：%v", err)
	}
	if _, err := e.s.GetDevice(ctx(), strings.Repeat("0", DeviceIDLen)); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("不存在应 ErrDeviceNotFound：%v", err)
	}
}

func TestListDevicesOrderAndRevokedFilter(t *testing.T) {
	e := newEnv(t)
	a := e.pair(t, "a", RoleReadonly, 1)
	e.clk.Advance(time.Second)
	b := e.pair(t, "b", RoleOps, 2)
	e.clk.Advance(time.Second)
	c := e.pair(t, "c", RoleAdmin, 3)
	if _, err := e.s.Revoke(ctx(), cli, b.DeviceID); err != nil {
		t.Fatal(err)
	}
	all, err := e.s.ListDevices(ctx(), true)
	if err != nil || len(all) != 3 || all[0].DeviceID != a.DeviceID || all[1].DeviceID != b.DeviceID || all[2].DeviceID != c.DeviceID {
		t.Fatalf("含吊销的列表 = %+v, %v", all, err)
	}
	if !all[1].Revoked() {
		t.Fatal("b 应已吊销")
	}
	active, err := e.s.ListDevices(ctx(), false)
	if err != nil || len(active) != 2 || active[0].DeviceID != a.DeviceID || active[1].DeviceID != c.DeviceID {
		t.Fatalf("有效设备列表 = %+v, %v", active, err)
	}
	empty := newEnv(t)
	if got, err := empty.s.ListDevices(ctx(), true); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("空列表应是非 nil 空切片：%#v, %v", got, err)
	}
}

func TestRevokeInvalidatesAllPasskeysSameTx(t *testing.T) {
	e := newEnv(t)
	admin := e.pair(t, "admin", RoleAdmin, 1)
	other := e.pair(t, "other", RoleAdmin, 2)
	e.passkey(t, admin.DeviceID, "cred-a1")
	e.passkey(t, admin.DeviceID, "cred-a2")
	e.passkey(t, other.DeviceID, "cred-o1")
	e.clk.Advance(time.Minute)

	d, err := e.s.Revoke(ctx(), Origin{Actor: "user", Client: "cli"}, admin.DeviceID)
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	wantAt := startNs + int64(time.Minute)
	if !d.Revoked() || d.RevokedAtNs != wantAt || d.Role != RoleAdmin {
		t.Fatalf("Revoke 返回 %+v", d)
	}
	got, _ := e.s.GetDevice(ctx(), admin.DeviceID)
	if got != d {
		t.Fatalf("库里设备 %+v 与返回 %+v 不一致", got, d)
	}
	pks, err := e.s.ListPasskeys(ctx(), admin.DeviceID, true)
	if err != nil || len(pks) != 2 {
		t.Fatalf("ListPasskeys = %+v, %v", pks, err)
	}
	for _, pk := range pks {
		if !pk.Revoked() || pk.RevokedAtNs != wantAt {
			t.Errorf("吊销设备的 Passkey 应同事务失效：%+v", pk)
		}
	}
	if live, _ := e.s.ListPasskeys(ctx(), admin.DeviceID, false); len(live) != 0 {
		t.Errorf("吊销后不应再有有效 Passkey：%+v", live)
	}
	if pk, _ := e.s.GetPasskey(ctx(), "cred-o1"); pk.Revoked() {
		t.Error("其他设备的 Passkey 不应受影响")
	}
	r := e.lastRecord(t, 6)
	if p := payloadOf(t, r); r.Action != ActionRevoke || p["device_id"] != admin.DeviceID || p["role"] != "admin" || p["passkeys_revoked"] != float64(2) {
		t.Fatalf("remote.revoke 审计 = %s %s", r.Action, r.Payload)
	}

	// 已吊销：幂等，不改吊销时间、不写审计。
	e.clk.Advance(time.Hour)
	again, err := e.s.Revoke(ctx(), cli, admin.DeviceID)
	if err != nil || again != d {
		t.Fatalf("重复 Revoke = %+v, %v；期望 %+v", again, err, d)
	}
	e.lastRecord(t, 6)
	e.verify(t)
}

func TestRevokeNotFoundAndInvalid(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.Revoke(ctx(), cli, strings.Repeat("1", DeviceIDLen)); !errors.Is(err, ErrDeviceNotFound) {
		t.Fatalf("应 ErrDeviceNotFound：%v", err)
	}
	if _, err := e.s.Revoke(ctx(), cli, "ZZ"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("应 ErrInvalid：%v", err)
	}
	e.lastRecord(t, 0)
}

// ---- Passkey ----

func TestRegisterPasskey(t *testing.T) {
	e := newEnv(t)
	admin := e.pair(t, "admin", RoleAdmin, 1)
	pub := []byte{0xa5, 0x01, 0x02, 0x03, 0x26}
	o := Origin{Actor: "user", Client: "web", RemoteAddr: "100.64.0.9:41000"}
	pk, err := e.s.RegisterPasskey(ctx(), o, PasskeyParams{
		DeviceID: admin.DeviceID, CredID: "Abc-_123", PublicKeyCOSE: pub, SignCount: 7, RPID: "box.ts.net",
	})
	if err != nil {
		t.Fatal(err)
	}
	pub[0] = 0 // 调用方之后改动切片不影响已保存的值
	got, err := e.s.GetPasskey(ctx(), "Abc-_123")
	if err != nil || !bytes.Equal(got.PublicKeyCOSE, []byte{0xa5, 0x01, 0x02, 0x03, 0x26}) || got.SignCount != 7 ||
		got.RPID != "box.ts.net" || got.DeviceID != admin.DeviceID || got.CreatedAtNs != startNs || got.Revoked() {
		t.Fatalf("GetPasskey = %+v, %v", got, err)
	}
	if !bytes.Equal(got.PublicKeyCOSE, pk.PublicKeyCOSE) {
		t.Fatalf("返回值公钥 %x 与库内 %x 不一致", pk.PublicKeyCOSE, got.PublicKeyCOSE)
	}
	r := e.lastRecord(t, 2)
	p := payloadOf(t, r)
	if r.Action != ActionPasskeyRegister || p["device_id"] != admin.DeviceID || p["role"] != "admin" || p["cred_id"] != "Abc-_123" ||
		p["rp_id"] != "box.ts.net" || p["client"] != "web" || p["remote_addr"] != "100.64.0.9:41000" {
		t.Fatalf("remote.passkey_register 审计 = %s", r.Payload)
	}
	if bytes.Contains(r.Payload, []byte("public")) || strings.Contains(string(r.Payload), "pgEC") {
		t.Fatalf("审计不应含公钥：%s", r.Payload)
	}
	list, err := e.s.ListPasskeys(ctx(), admin.DeviceID, false)
	if err != nil || len(list) != 1 {
		t.Fatalf("ListPasskeys = %+v, %v", list, err)
	}
	e.verify(t)
}

func TestRegisterPasskeyRejections(t *testing.T) {
	e := newEnv(t)
	admin := e.pair(t, "admin", RoleAdmin, 1)
	ops := e.pair(t, "ops", RoleOps, 2)
	ro := e.pair(t, "ro", RoleReadonly, 3)
	gone := e.pair(t, "gone", RoleAdmin, 4)
	if _, err := e.s.Revoke(ctx(), cli, gone.DeviceID); err != nil {
		t.Fatal(err)
	}
	e.passkey(t, admin.DeviceID, "dup")
	base := e.records(t)
	good := PasskeyParams{DeviceID: admin.DeviceID, CredID: "ok", PublicKeyCOSE: []byte{1}, RPID: "h"}
	mod := func(f func(*PasskeyParams)) PasskeyParams { p := good; f(&p); return p }
	cases := map[string]struct {
		p    PasskeyParams
		want error
	}{
		"ops 设备":      {mod(func(p *PasskeyParams) { p.DeviceID = ops.DeviceID }), ErrRoleNotAllowed},
		"readonly 设备": {mod(func(p *PasskeyParams) { p.DeviceID = ro.DeviceID }), ErrRoleNotAllowed},
		"已吊销设备":       {mod(func(p *PasskeyParams) { p.DeviceID = gone.DeviceID }), ErrDeviceRevoked},
		"设备不存在":       {mod(func(p *PasskeyParams) { p.DeviceID = strings.Repeat("0", DeviceIDLen) }), ErrDeviceNotFound},
		"凭据重复":        {mod(func(p *PasskeyParams) { p.CredID = "dup" }), ErrPasskeyExists},
		"设备 id 非法":    {mod(func(p *PasskeyParams) { p.DeviceID = "x" }), ErrInvalid},
		"凭据 id 为空":    {mod(func(p *PasskeyParams) { p.CredID = "" }), ErrInvalid},
		"凭据 id 非 b64": {mod(func(p *PasskeyParams) { p.CredID = "a=b" }), ErrInvalid},
		"凭据 id 超长":    {mod(func(p *PasskeyParams) { p.CredID = strings.Repeat("a", MaxCredIDBytes+1) }), ErrInvalid},
		"公钥为空":        {mod(func(p *PasskeyParams) { p.PublicKeyCOSE = nil }), ErrInvalid},
		"公钥超长":        {mod(func(p *PasskeyParams) { p.PublicKeyCOSE = make([]byte, MaxPublicKeyBytes+1) }), ErrInvalid},
		"计数为负":        {mod(func(p *PasskeyParams) { p.SignCount = -1 }), ErrInvalid},
		"计数超 32 位":    {mod(func(p *PasskeyParams) { p.SignCount = MaxSignCount + 1 }), ErrInvalid},
		"rp_id 为空":    {mod(func(p *PasskeyParams) { p.RPID = "" }), ErrInvalid},
		"rp_id 含控制字符": {mod(func(p *PasskeyParams) { p.RPID = "a\tb" }), ErrInvalid},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := e.s.RegisterPasskey(ctx(), cli, c.p); !errors.Is(err, c.want) {
				t.Fatalf("应返回 %v，实际 %v", c.want, err)
			}
			if n := e.count(t, "remote_passkeys"); n != 1 {
				t.Fatalf("被拒绝的登记不应写库：%d 行", n)
			}
			if got := e.records(t); len(got) != len(base) {
				t.Fatalf("被拒绝的登记不应写审计：%d 条，期望 %d", len(got), len(base))
			}
		})
	}
	// 边界值合法：sign_count = 2^32-1。
	p := good
	p.SignCount = MaxSignCount
	if _, err := e.s.RegisterPasskey(ctx(), cli, p); err != nil {
		t.Fatalf("sign_count 上限应合法：%v", err)
	}
}

func TestGetPasskeyErrors(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.GetPasskey(ctx(), "missing"); !errors.Is(err, ErrPasskeyNotFound) {
		t.Fatalf("应 ErrPasskeyNotFound：%v", err)
	}
	if _, err := e.s.GetPasskey(ctx(), "a b"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("应 ErrInvalid：%v", err)
	}
	if _, err := e.s.ListPasskeys(ctx(), "x", true); !errors.Is(err, ErrInvalid) {
		t.Fatalf("应 ErrInvalid：%v", err)
	}
}

// ---- 同事务：审计失败则整个写入回滚 ----

func TestAuditFailureRollsBackEveryWrite(t *testing.T) {
	bad := Origin{Actor: strings.Repeat("a", audit.MaxActorBytes+1), Client: "cli"} // 通过本包校验、被 audit 拒绝
	e := newEnv(t)
	admin := e.pair(t, "admin", RoleAdmin, 1)
	e.passkey(t, admin.DeviceID, "cred-1")
	if _, err := e.s.Enable(ctx(), cli, Settings{ListenAddr: "127.0.0.1:8443", TLSMode: TLSAutoCA}); err != nil {
		t.Fatal(err)
	}
	base := len(e.records(t))
	check := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, audit.ErrInvalidEntry) {
			t.Fatalf("%s：应返回审计错误，实际 %v", name, err)
		}
		if got := len(e.records(t)); got != base {
			t.Fatalf("%s：审计条数 %d，期望 %d", name, got, base)
		}
	}

	_, err := e.s.Pair(ctx(), bad, PairParams{Name: "x", Role: RoleReadonly, SessionTokenHash: tokenHash(9)})
	check("Pair", err)
	if e.count(t, "remote_devices") != 1 {
		t.Fatal("Pair 的审计失败后设备行必须回滚")
	}

	_, err = e.s.RegisterPasskey(ctx(), bad, PasskeyParams{DeviceID: admin.DeviceID, CredID: "cred-2", PublicKeyCOSE: []byte{1}, RPID: "h"})
	check("RegisterPasskey", err)
	if e.count(t, "remote_passkeys") != 1 {
		t.Fatal("RegisterPasskey 的审计失败后 Passkey 行必须回滚")
	}

	_, err = e.s.Revoke(ctx(), bad, admin.DeviceID)
	check("Revoke", err)
	if d, _ := e.s.GetDevice(ctx(), admin.DeviceID); d.Revoked() {
		t.Fatal("Revoke 的审计失败后设备不应已吊销")
	}
	if pk, _ := e.s.GetPasskey(ctx(), "cred-1"); pk.Revoked() {
		t.Fatal("Revoke 的审计失败后 Passkey 不应已失效")
	}

	_, err = e.s.Enable(ctx(), bad, Settings{ListenAddr: "0.0.0.0:1", TLSMode: TLSAutoCA})
	check("Enable", err)
	if s, _ := e.s.GetSettings(ctx()); s.ListenAddr != "127.0.0.1:8443" {
		t.Fatalf("Enable 的审计失败后配置不应改变：%+v", s)
	}

	check("Disable", e.s.Disable(ctx(), bad))
	if s, _ := e.s.GetSettings(ctx()); !s.Enabled {
		t.Fatal("Disable 的审计失败后不应已关闭")
	}
	e.verify(t)
}

func TestCanceledContextWritesNothing(t *testing.T) {
	e := newEnv(t)
	c, cancel := context.WithCancel(ctx())
	cancel()
	if _, err := e.s.Pair(c, cli, PairParams{Name: "a", Role: RoleReadonly, SessionTokenHash: tokenHash(1)}); err == nil {
		t.Fatal("已取消的 ctx 应失败")
	}
	if e.count(t, "remote_devices") != 0 {
		t.Fatal("已取消的 ctx 不应写库")
	}
	e.lastRecord(t, 0)
}

func TestConcurrentPairs(t *testing.T) {
	e := newEnv(t)
	const n = 16
	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.s.Pair(ctx(), cli, PairParams{Name: fmt.Sprintf("d%d", i), Role: RoleReadonly, SessionTokenHash: tokenHash(i)})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发 Pair: %v", err)
		}
	}
	if got := e.count(t, "remote_devices"); got != n {
		t.Fatalf("设备 %d 台，期望 %d", got, n)
	}
	e.lastRecord(t, n)
	e.verify(t)
}

// ---- 迁移与表约束 ----

func TestMigrationRegisteredInReadme(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "store", "migrations", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "0060_remote.sql") {
		t.Error("migrations/README.md 未登记 0060_remote.sql")
	}
	if _, err := os.Stat(filepath.Join("..", "store", "migrations", "0060_remote.sql")); err != nil {
		t.Error(err)
	}
}

func TestSchemaConstraints(t *testing.T) {
	e := newEnv(t)
	hash := tokenHash(1)
	dev := strings.Repeat("c", DeviceIDLen)
	if err := e.exec(t, `INSERT INTO remote_devices (device_id, name, role, session_token_hash, created_at_ns, last_seen_ns) VALUES (?, 'x', 'admin', ?, 1, 1)`, dev, hash); err != nil {
		t.Fatalf("合法设备应能插入：%v", err)
	}
	cases := map[string]struct {
		sql  string
		args []any
	}{
		"settings id 只能是 1":       {`INSERT INTO remote_settings (id) VALUES (2)`, nil},
		"settings enabled 只能 0/1": {`INSERT INTO remote_settings (id, enabled) VALUES (1, 2)`, nil},
		"settings tls_mode 白名单":   {`INSERT INTO remote_settings (id, tls_mode) VALUES (1, 'plain')`, nil},
		"device role 白名单":         {`INSERT INTO remote_devices (device_id, name, role, session_token_hash, created_at_ns, last_seen_ns) VALUES ('d1', 'x', 'root', ?, 1, 1)`, []any{tokenHash(2)}},
		"device 哈希长度":             {`INSERT INTO remote_devices (device_id, name, role, session_token_hash, created_at_ns, last_seen_ns) VALUES ('d2', 'x', 'ops', 'short', 1, 1)`, nil},
		"device 哈希唯一":             {`INSERT INTO remote_devices (device_id, name, role, session_token_hash, created_at_ns, last_seen_ns) VALUES ('d3', 'x', 'ops', ?, 1, 1)`, []any{hash}},
		"device 哈希不可为 NULL":       {`INSERT INTO remote_devices (device_id, name, role, session_token_hash, created_at_ns, last_seen_ns) VALUES ('d4', 'x', 'ops', NULL, 1, 1)`, nil},
		"passkey 必须关联已有设备（外键）":    {`INSERT INTO remote_passkeys (cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns) VALUES ('c1', 'nodev', x'01', 0, 'h', 1)`, nil},
		"passkey sign_count 非负":   {`INSERT INTO remote_passkeys (cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns) VALUES ('c2', ?, x'01', -1, 'h', 1)`, []any{dev}},
		"passkey 公钥不可为 NULL":      {`INSERT INTO remote_passkeys (cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns) VALUES ('c3', ?, NULL, 0, 'h', 1)`, []any{dev}},
		"passkey 凭据 id 唯一":        {`INSERT INTO remote_passkeys (cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns) VALUES ('c4', ?, x'01', 0, 'h', 1), ('c4', ?, x'01', 0, 'h', 1)`, []any{dev, dev}},
		"被引用的设备不能直接删除（外键）":        {`DELETE FROM remote_devices WHERE device_id = ?`, []any{dev}},
	}
	// 外键删除用例需要先有 Passkey。
	if err := e.exec(t, `INSERT INTO remote_passkeys (cred_id, device_id, public_key_cose, sign_count, rp_id, created_at_ns) VALUES ('ref', ?, x'01', 0, 'h', 1)`, dev); err != nil {
		t.Fatal(err)
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if err := e.exec(t, c.sql, c.args...); err == nil {
				t.Fatal("违反约束的写入应被数据库拒绝")
			}
		})
	}
}

// 读取方 Fail-Closed：弱类型列里被写入不合法的值时返回 ErrCorrupt，而不是当作“没有”或默认值。
func TestCorruptRowsFailClosed(t *testing.T) {
	validDev := func(e *env) string { return e.pair(t, "admin", RoleAdmin, 1).DeviceID }
	cases := map[string]func(t *testing.T, e *env) error{
		"设备哈希含大写": func(t *testing.T, e *env) error {
			id := validDev(e)
			if err := e.exec(t, `UPDATE remote_devices SET session_token_hash = upper(session_token_hash)`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetDevice(ctx(), id)
			return err
		},
		"设备吊销时间为 0": func(t *testing.T, e *env) error {
			id := validDev(e)
			if err := e.exec(t, `UPDATE remote_devices SET revoked_at_ns = 0`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetDevice(ctx(), id)
			return err
		},
		"设备吊销时间是文本": func(t *testing.T, e *env) error {
			id := validDev(e)
			if err := e.exec(t, `UPDATE remote_devices SET revoked_at_ns = 'yes'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetDevice(ctx(), id)
			return err
		},
		"设备创建时间是文本": func(t *testing.T, e *env) error {
			validDev(e)
			if err := e.exec(t, `UPDATE remote_devices SET created_at_ns = 'x'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.ListDevices(ctx(), true)
			return err
		},
		"设备 id 不合法": func(t *testing.T, e *env) error {
			validDev(e)
			if err := e.exec(t, `PRAGMA foreign_keys = OFF`); err != nil { // 事务内是空操作，设备没有被引用，直接改即可
				t.Fatal(err)
			}
			if err := e.exec(t, `UPDATE remote_devices SET device_id = 'short'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.ListDevices(ctx(), true)
			return err
		},
		"设备名为空": func(t *testing.T, e *env) error {
			validDev(e)
			if err := e.exec(t, `UPDATE remote_devices SET name = ''`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.ListDevices(ctx(), true)
			return err
		},
		"Passkey 公钥为文本": func(t *testing.T, e *env) error {
			id := validDev(e)
			e.passkey(t, id, "c1")
			if err := e.exec(t, `UPDATE remote_passkeys SET public_key_cose = 'text'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetPasskey(ctx(), "c1")
			return err
		},
		"Passkey sign_count 超 32 位": func(t *testing.T, e *env) error {
			id := validDev(e)
			e.passkey(t, id, "c1")
			if err := e.exec(t, `UPDATE remote_passkeys SET sign_count = 4294967296`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.ListPasskeys(ctx(), id, true)
			return err
		},
		"Passkey 吊销时间为负": func(t *testing.T, e *env) error {
			id := validDev(e)
			e.passkey(t, id, "c1")
			if err := e.exec(t, `UPDATE remote_passkeys SET revoked_at_ns = -5`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetPasskey(ctx(), "c1")
			return err
		},
		"配置的 Host 列表是 null": func(t *testing.T, e *env) error {
			enableOK(t, e)
			if err := e.exec(t, `UPDATE remote_settings SET allowed_hosts_json = 'null'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetSettings(ctx())
			return err
		},
		"配置的 Host 列表含非字符串": func(t *testing.T, e *env) error {
			enableOK(t, e)
			if err := e.exec(t, `UPDATE remote_settings SET allowed_hosts_json = '[1]'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetSettings(ctx())
			return err
		},
		"配置的 Host 列表含大写": func(t *testing.T, e *env) error {
			enableOK(t, e)
			if err := e.exec(t, `UPDATE remote_settings SET allowed_hosts_json = '["A.com"]'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetSettings(ctx())
			return err
		},
		"已启用但地址为空": func(t *testing.T, e *env) error {
			enableOK(t, e)
			if err := e.exec(t, `UPDATE remote_settings SET listen_addr = ''`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetSettings(ctx())
			return err
		},
		"files 模式缺路径": func(t *testing.T, e *env) error {
			enableOK(t, e)
			if err := e.exec(t, `UPDATE remote_settings SET tls_mode = 'files'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetSettings(ctx())
			return err
		},
		"配置更新时间是文本": func(t *testing.T, e *env) error {
			enableOK(t, e)
			if err := e.exec(t, `UPDATE remote_settings SET updated_at_ns = 'x'`); err != nil {
				t.Fatal(err)
			}
			_, err := e.s.GetSettings(ctx())
			return err
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			if err := run(t, e); !errors.Is(err, ErrCorrupt) {
				t.Fatalf("应返回 ErrCorrupt，实际 %v", err)
			}
		})
	}
}

func enableOK(t *testing.T, e *env) {
	t.Helper()
	if _, err := e.s.Enable(ctx(), cli, Settings{ListenAddr: "127.0.0.1:8443", TLSMode: TLSAutoCA}); err != nil {
		t.Fatal(err)
	}
}

func TestNewRejectsNil(t *testing.T) {
	e := newEnv(t)
	if _, err := New(nil, e.log, nil); err == nil {
		t.Error("nil store 应报错")
	}
	if _, err := New(e.st, nil, nil); err == nil {
		t.Error("nil audit.Log 应报错")
	}
	s, err := New(e.st, e.log, nil)
	if err != nil || s.clock == nil {
		t.Errorf("nil 时钟应回退到 SystemClock：%v", err)
	}
}
