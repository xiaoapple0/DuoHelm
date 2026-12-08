package audit

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// fakeClock 是手动推进的假时钟；测试不靠 sleep 与墙钟。
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(ns int64) *fakeClock { return &fakeClock{t: time.Unix(0, ns).UTC()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// Advance 推进 d 并返回推进后的时间戳（纳秒）。
func (c *fakeClock) Advance(d time.Duration) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t.UnixNano()
}

// openStore 在零污染沙箱里用真实迁移集打开 Store（其中包含 0010_audit.sql）。
// Close 登记在沙箱之后，所以先于沙箱清理执行。
func openStore(t *testing.T) *store.Store {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := store.Open(context.Background(), filepath.Join(sb.DataHome, "duohelm"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() {
		if err := st.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return st
}

func newLog(t *testing.T, ns int64) (*Log, *store.Store, *fakeClock) {
	t.Helper()
	st := openStore(t)
	clk := newFakeClock(ns)
	return New(st, clk), st, clk
}

func execW(t *testing.T, st *store.Store, query string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("写入 %q: %v", query, err)
	}
}

func rowCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_log`).Scan(&n); err != nil {
		t.Fatalf("COUNT: %v", err)
	}
	return n
}

// loadRows 按 seq 读出全部记录。
func loadRows(t *testing.T, db *sql.DB) []Record {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT seq, ts_ns, actor, action, payload, prev_hash, hash FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatalf("查询 audit_log: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Record
	for rows.Next() {
		var r Record
		if err := rows.Scan(&r.Seq, &r.TsNs, &r.Actor, &r.Action, &r.Payload, &r.PrevHash, &r.Hash); err != nil {
			t.Fatalf("Scan: %v", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	return out
}

// checkChain 用与实现无关的循环重新校验链：seq 从 1 严格 +1、prev_hash 连续、hash 与重算一致。
// 它与正式的 [Log.Verify] 互为独立实现，供测试交叉确认。
func checkChain(t *testing.T, rows []Record) {
	t.Helper()
	prev := make([]byte, HashSize)
	for i, r := range rows {
		if r.Seq != int64(i+1) {
			t.Fatalf("第 %d 行 seq=%d，期望 %d", i, r.Seq, i+1)
		}
		if !bytes.Equal(r.PrevHash, prev) {
			t.Fatalf("seq=%d 的 prev_hash 与上一条的 hash 不一致", r.Seq)
		}
		want := computeHash(r.Seq, r.TsNs, r.Actor, r.Action, r.Payload, r.PrevHash)
		if !bytes.Equal(r.Hash, want[:]) {
			t.Fatalf("seq=%d 的 hash 与重算结果不一致", r.Seq)
		}
		prev = r.Hash
	}
}

// 固定向量由与本实现无关的独立实现（Node.js crypto，按 duohelm.audit.v1 定义逐字节拼接）算出。
const (
	vec1 = "495f5e397b730fe5152451facde8d11df88865e2c611fd0f917219d464249a75"
	vec2 = "574cd0c4a8bbba2dfd3081051830542fe712c159ee4a4657132d0a76bf66ca63"
	vec3 = "542cd0130c0c645538b425c9629db0ca696113d9db0c45a636667243c2822a6c"
)

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestComputeHashVectors(t *testing.T) {
	zero := make([]byte, HashSize)
	h1 := computeHash(1, 1700000000123456789, "kernel", "kernel.start", []byte(`{"version":"0.1.0"}`), zero)
	if got := hex.EncodeToString(h1[:]); got != vec1 {
		t.Fatalf("向量 1 = %s，期望 %s", got, vec1)
	}
	h2 := computeHash(2, 1700000001000000000, "plugin:测试", "plugin.state",
		[]byte(`{"from":"starting","n":4611686018427387905,"to":"ready"}`), h1[:])
	if got := hex.EncodeToString(h2[:]); got != vec2 {
		t.Fatalf("向量 2 = %s，期望 %s", got, vec2)
	}
	h3 := computeHash(3, -1, "user", "config.change", []byte(`{}`), h2[:])
	if got := hex.EncodeToString(h3[:]); got != vec3 {
		t.Fatalf("向量 3 = %s，期望 %s", got, vec3)
	}
}

// 同一组向量经 Append 端到端复现：覆盖 seq / 时间戳 / 规范化 payload / prev_hash 的取值与落库。
func TestAppendReproducesHashVectors(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1700000000123456789)

	r1, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start", Payload: map[string]any{"version": "0.1.0"}})
	if err != nil {
		t.Fatal(err)
	}
	clk.Set(time.Unix(0, 1700000001000000000))
	r2, err := l.Append(ctx, Entry{Actor: "plugin:测试", Action: "plugin.state",
		Payload: map[string]any{"to": "ready", "from": "starting", "n": int64(1<<62 + 1)}})
	if err != nil {
		t.Fatal(err)
	}
	clk.Set(time.Unix(0, -1))
	r3, err := l.Append(ctx, Entry{Actor: "user", Action: "config.change"})
	if err != nil {
		t.Fatal(err)
	}

	for i, want := range []string{vec1, vec2, vec3} {
		r := []Record{r1, r2, r3}[i]
		if got := hex.EncodeToString(r.Hash); got != want {
			t.Errorf("seq=%d 的 hash = %s，期望 %s", r.Seq, got, want)
		}
	}
	if r1.Seq != 1 || !bytes.Equal(r1.PrevHash, make([]byte, HashSize)) {
		t.Errorf("首条记录 seq=%d prev=%x，期望 1 与 32 个零字节", r1.Seq, r1.PrevHash)
	}
	if !bytes.Equal(r2.PrevHash, mustHex(t, vec1)) || !bytes.Equal(r3.PrevHash, mustHex(t, vec2)) {
		t.Error("prev_hash 没有指向上一条的 hash")
	}
	rows := loadRows(t, st.DB())
	if len(rows) != 3 {
		t.Fatalf("落库 %d 行，期望 3", len(rows))
	}
	for i, r := range []Record{r1, r2, r3} {
		if !reflect.DeepEqual(rows[i], r) {
			t.Errorf("落库的第 %d 行与 Append 返回值不一致:\n库 %+v\n返 %+v", i, rows[i], r)
		}
	}
	checkChain(t, rows)
}

func TestHashSensitiveToEveryField(t *testing.T) {
	zero := make([]byte, HashSize)
	base := computeHash(1, 10, "a", "b.c", []byte(`{}`), zero)
	other := make([]byte, HashSize)
	other[31] = 1
	variants := map[string][HashSize]byte{
		"seq":      computeHash(2, 10, "a", "b.c", []byte(`{}`), zero),
		"ts":       computeHash(1, 11, "a", "b.c", []byte(`{}`), zero),
		"actor":    computeHash(1, 10, "x", "b.c", []byte(`{}`), zero),
		"action":   computeHash(1, 10, "a", "b.d", []byte(`{}`), zero),
		"payload":  computeHash(1, 10, "a", "b.c", []byte(`{"k":1}`), zero),
		"prevHash": computeHash(1, 10, "a", "b.c", []byte(`{}`), other),
		// 长度前缀使 actor / action 的边界不可移动：("ab","c.d") 与 ("a","bc.d") 不能撞。
		"boundary": computeHash(1, 10, "ab", "c.d", []byte(`{}`), zero),
	}
	for name, h := range variants {
		if h == base {
			t.Errorf("只改 %s，哈希没有变化", name)
		}
	}
	if computeHash(1, 10, "a", "bc.d", []byte(`{}`), zero) == variants["boundary"] {
		t.Error("actor / action 边界移动后哈希相同，长度前缀失效")
	}
}

func TestTriggersRejectUpdateAndDelete(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 1000)
	rec, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`UPDATE audit_log SET actor = 'evil' WHERE seq = 1`,
		`UPDATE audit_log SET payload = x'7b7d'`,
		`UPDATE audit_log SET seq = 9`,
		`DELETE FROM audit_log WHERE seq = 1`,
		`DELETE FROM audit_log`,
		// INSERT OR REPLACE 会隐式删除旧行而不触发 DELETE 触发器，必须被 BEFORE INSERT 触发器拦下。
		`INSERT OR REPLACE INTO audit_log VALUES (1, 5, 'evil', 'a.b', x'7b7d', zeroblob(32), zeroblob(32))`,
		`REPLACE INTO audit_log VALUES (1, 5, 'evil', 'a.b', x'7b7d', zeroblob(32), zeroblob(32))`,
	} {
		err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			_, err := tx.ExecContext(ctx, q)
			return err
		})
		if err == nil || !strings.Contains(err.Error(), "audit_log is append-only") {
			t.Errorf("%q: err = %v，期望触发器拒绝（audit_log is append-only）", q, err)
		}
	}
	rows := loadRows(t, st.DB())
	if len(rows) != 1 || !reflect.DeepEqual(rows[0], rec) {
		t.Fatalf("被拒绝的 UPDATE / DELETE 之后记录发生变化: %+v", rows)
	}
}

func TestRedactionNestedAndArrays(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLog(t, 1)
	in := map[string]any{
		"keyring_backend": "file",
		"Password":        "p1",
		"API_TOKEN":       "t1",
		"db":              map[string]any{"host": "h", "Passphrase": "p2", "nested": map[string]any{"my_private_key_pem": "k"}},
		"list": []any{
			map[string]any{"name": "a", "client_secret": "s1"},
			[]any{map[string]any{"Credentials": map[string]any{"user": "u"}}},
			"plain",
			float64(1.5),
		},
		"secretish": nil,
		"n":         int64(7),
	}
	rec, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start", Payload: in})
	if err != nil {
		t.Fatal(err)
	}
	got := string(rec.Payload)
	// 键按字节序排序（大写字母在小写之前），json.Marshal 输出确定。
	wantSorted := `{"API_TOKEN":"[REDACTED]","Password":"[REDACTED]","db":{"Passphrase":"[REDACTED]","host":"h","nested":{"my_private_key_pem":"[REDACTED]"}},` +
		`"keyring_backend":"file","list":[{"client_secret":"[REDACTED]","name":"a"},[{"Credentials":"[REDACTED]"}],"plain",1.5],"n":7,"secretish":"[REDACTED]"}`
	if got != wantSorted {
		t.Fatalf("payload =\n%s\n期望\n%s", got, wantSorted)
	}
	for _, leak := range []string{"p1", "t1", "p2", `"k"`, "s1", `"u"`} {
		if strings.Contains(got, leak) {
			t.Errorf("敏感值 %s 泄露到 payload: %s", leak, got)
		}
	}
}

func TestRedactionCoversEverySubstringCaseInsensitive(t *testing.T) {
	for _, part := range []string{"secret", "token", "password", "passphrase", "credential", "private_key"} {
		for _, key := range []string{part, strings.ToUpper(part), "x_" + part + "_y", "Pre" + strings.ToUpper(part[:1]) + part[1:]} {
			p, err := canonicalPayload(map[string]any{key: "v", "safe": "v"})
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(p), `"`+key+`":"[REDACTED]"`) || !strings.Contains(string(p), `"safe":"v"`) {
				t.Errorf("键 %q: payload = %s", key, p)
			}
		}
	}
}

func TestAppendDoesNotMutateCallerPayload(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLog(t, 1)
	build := func() map[string]any {
		return map[string]any{
			"password": "p",
			"inner":    map[string]any{"token": "t", "keep": []any{map[string]any{"secret": "s"}}},
			"list":     []any{map[string]any{"credential": "c"}},
		}
	}
	in := build()
	if _, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start", Payload: in}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, build()) {
		t.Fatalf("Append 修改了调用方的 map: %#v", in)
	}
	// AppendTx 同理。
	if err := l.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := l.AppendTx(ctx, tx, Entry{Actor: "kernel", Action: "kernel.start", Payload: in})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in, build()) {
		t.Fatalf("AppendTx 修改了调用方的 map: %#v", in)
	}
}

func TestInt64PrecisionPreserved(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 1)
	big := int64(1<<62 + 1)
	rec, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start", Payload: map[string]any{
		"ts": big, "nested": map[string]any{"ts": big}, "list": []any{big, int64(-(1<<62 + 3))}, "u": uint64(1<<63 + 5),
	}})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"list":[4611686018427387905,-4611686018427387907],"nested":{"ts":4611686018427387905},"ts":4611686018427387905,"u":9223372036854775813}`
	if string(rec.Payload) != want {
		t.Fatalf("payload = %s，期望 %s", rec.Payload, want)
	}
	if got := loadRows(t, st.DB())[0].Payload; string(got) != want {
		t.Fatalf("落库 payload = %s，期望 %s", got, want)
	}
}

func TestNilAndEmptyPayloadAreEmptyObject(t *testing.T) {
	ctx := context.Background()
	l, _, _ := newLog(t, 1)
	for _, p := range []map[string]any{nil, {}} {
		rec, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start", Payload: p})
		if err != nil {
			t.Fatal(err)
		}
		if string(rec.Payload) != "{}" {
			t.Errorf("payload = %s，期望 {}", rec.Payload)
		}
	}
}

func TestEntryValidation(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 1)
	bad := []struct {
		name string
		e    Entry
	}{
		{"empty actor", Entry{Actor: "", Action: "a.b"}},
		{"actor too long", Entry{Actor: strings.Repeat("a", MaxActorBytes+1), Action: "a.b"}},
		{"actor invalid utf8", Entry{Actor: "k\xffx", Action: "a.b"}},
		{"actor NUL", Entry{Actor: "k\x00x", Action: "a.b"}},
		{"actor newline", Entry{Actor: "k\nx", Action: "a.b"}},
		{"actor C1 control", Entry{Actor: "k\u0085x", Action: "a.b"}},
		{"empty action", Entry{Actor: "kernel", Action: ""}},
		{"uppercase action", Entry{Actor: "kernel", Action: "Kernel.start"}},
		{"leading dot", Entry{Actor: "kernel", Action: ".a"}},
		{"trailing dot", Entry{Actor: "kernel", Action: "a."}},
		{"double dot", Entry{Actor: "kernel", Action: "a..b"}},
		{"digit-leading segment", Entry{Actor: "kernel", Action: "a.1b"}},
		{"underscore-leading segment", Entry{Actor: "kernel", Action: "_a"}},
		{"dash", Entry{Actor: "kernel", Action: "a-b"}},
		{"space", Entry{Actor: "kernel", Action: "a b"}},
		{"non-ASCII", Entry{Actor: "kernel", Action: "a.é"}},
		{"action too long", Entry{Actor: "kernel", Action: strings.Repeat("a", MaxActionBytes+1)}},
		{"channel in payload", Entry{Actor: "kernel", Action: "a.b", Payload: map[string]any{"c": make(chan int)}}},
		{"func in payload", Entry{Actor: "kernel", Action: "a.b", Payload: map[string]any{"f": func() {}}}},
	}
	for _, tc := range bad {
		if _, err := l.Append(ctx, tc.e); !errors.Is(err, ErrInvalidEntry) {
			t.Errorf("%s: Append err = %v，期望 ErrInvalidEntry", tc.name, err)
		}
		err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			_, err := l.AppendTx(ctx, tx, tc.e)
			return err
		})
		if !errors.Is(err, ErrInvalidEntry) {
			t.Errorf("%s: AppendTx err = %v，期望 ErrInvalidEntry", tc.name, err)
		}
	}
	if n := rowCount(t, st.DB()); n != 0 {
		t.Fatalf("非法条目之后 audit_log 有 %d 行，期望 0", n)
	}
	// 失败不消耗 seq。
	rec, err := l.Append(ctx, Entry{Actor: strings.Repeat("a", MaxActorBytes), Action: "plugin.state2.x_1"})
	if err != nil || rec.Seq != 1 {
		t.Fatalf("边界合法条目: rec=%+v err=%v，期望 seq=1", rec, err)
	}
	if _, err := l.AppendTx(ctx, nil, Entry{Actor: "kernel", Action: "a.b"}); err == nil {
		t.Error("AppendTx(nil tx) 应返回错误")
	}
}

func TestPayloadSizeLimit(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 1)
	// {"a":"<n 个 x>"} 共 n+8 字节。
	at := map[string]any{"a": strings.Repeat("x", MaxPayloadBytes-8)}
	rec, err := l.Append(ctx, Entry{Actor: "kernel", Action: "a.b", Payload: at})
	if err != nil {
		t.Fatalf("恰为上限的 payload 应被接受: %v", err)
	}
	if len(rec.Payload) != MaxPayloadBytes {
		t.Fatalf("payload %d 字节，期望 %d", len(rec.Payload), MaxPayloadBytes)
	}
	over := map[string]any{"a": strings.Repeat("x", MaxPayloadBytes-8+1)}
	_, err = l.Append(ctx, Entry{Actor: "kernel", Action: "a.b", Payload: over})
	if !errors.Is(err, ErrPayloadTooLarge) || !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("超限 payload err = %v，期望 ErrPayloadTooLarge（同时是 ErrInvalidEntry）", err)
	}
	if n := rowCount(t, st.DB()); n != 1 {
		t.Fatalf("audit_log 有 %d 行，期望 1", n)
	}
	// 上限按规范化后的字节计：脱敏把大值替换成短串后不超限。
	if _, err := l.Append(ctx, Entry{Actor: "kernel", Action: "a.b", Payload: map[string]any{"password": strings.Repeat("x", 2*MaxPayloadBytes)}}); err != nil {
		t.Fatalf("脱敏后很小的 payload 不应被拒绝: %v", err)
	}
}

type leakyMarshaler struct{}

func (leakyMarshaler) MarshalJSON() ([]byte, error) { return nil, errors.New("leaked-value-xyz") }

func TestMarshalErrorDoesNotLeakValues(t *testing.T) {
	l, _, _ := newLog(t, 1)
	_, err := l.Append(context.Background(), Entry{Actor: "kernel", Action: "a.b", Payload: map[string]any{"k": leakyMarshaler{}}})
	if !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("err = %v，期望 ErrInvalidEntry", err)
	}
	if strings.Contains(err.Error(), "leaked-value-xyz") {
		t.Fatalf("错误信息泄露了 MarshalJSON 的错误文本: %v", err)
	}
}

func TestClockOutOfRangeRejected(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1)
	clk.Set(time.Date(3000, 1, 1, 0, 0, 0, 0, time.UTC)) // 超出 int64 纳秒范围（约 2262 年）
	if _, err := l.Append(ctx, Entry{Actor: "kernel", Action: "a.b"}); err == nil {
		t.Fatal("超出纳秒范围的时钟应返回错误")
	}
	if n := rowCount(t, st.DB()); n != 0 {
		t.Fatalf("audit_log 有 %d 行，期望 0", n)
	}
}

func TestTimestampIsUTCNanosFromClock(t *testing.T) {
	ctx := context.Background()
	l, _, clk := newLog(t, 0)
	zone := time.FixedZone("UTC+8", 8*3600)
	clk.Set(time.Date(2026, 12, 8, 20, 42, 2, 123, zone))
	rec, err := l.Append(ctx, Entry{Actor: "kernel", Action: "a.b"})
	if err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 8, 12, 42, 2, 123, time.UTC).UnixNano(); rec.TsNs != want {
		t.Fatalf("TsNs = %d，期望 %d", rec.TsNs, want)
	}
	if got := clk.Advance(time.Second); got != rec.TsNs+int64(time.Second) {
		t.Fatalf("假时钟推进异常: %d", got)
	}
}

func TestNewNilArguments(t *testing.T) {
	func() {
		defer func() {
			if recover() == nil {
				t.Error("New(nil store) 应 panic")
			}
		}()
		New(nil, SystemClock)
	}()
	st := openStore(t)
	l := New(st, nil) // nil 时钟 → SystemClock
	rec, err := l.Append(context.Background(), Entry{Actor: "kernel", Action: "a.b"})
	if err != nil || rec.TsNs <= 0 {
		t.Fatalf("nil 时钟应退回系统时钟: rec=%+v err=%v", rec, err)
	}
}

func TestAppendTxCommitsWithOuterTransaction(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 100)
	var recs []Record
	if err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		for i := 0; i < 3; i++ {
			clk.Advance(time.Millisecond)
			r, err := l.AppendTx(ctx, tx, Entry{Actor: "kernel", Action: "config.change", Payload: map[string]any{"i": i}})
			if err != nil {
				return err
			}
			recs = append(recs, r)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	rows := loadRows(t, st.DB())
	if len(rows) != 3 {
		t.Fatalf("提交后 %d 行，期望 3", len(rows))
	}
	for i := range rows {
		if !reflect.DeepEqual(rows[i], recs[i]) {
			t.Errorf("第 %d 行与 AppendTx 返回值不一致", i)
		}
	}
	checkChain(t, rows)
}

func TestAppendTxOuterRollbackLeavesNoRecord(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 100)
	first, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start"})
	if err != nil {
		t.Fatal(err)
	}
	errBoom := errors.New("boom")
	var rolledBack Record
	err = st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var err error
		if rolledBack, err = l.AppendTx(ctx, tx, Entry{Actor: "kernel", Action: "config.change"}); err != nil {
			return err
		}
		if _, err := l.AppendTx(ctx, tx, Entry{Actor: "kernel", Action: "config.change"}); err != nil {
			return err
		}
		return errBoom
	})
	if !errors.Is(err, errBoom) {
		t.Fatalf("err = %v，期望 errBoom", err)
	}
	if rolledBack.Seq != 2 {
		t.Fatalf("事务内第一条 seq = %d，期望 2", rolledBack.Seq)
	}
	rows := loadRows(t, st.DB())
	if len(rows) != 1 || !reflect.DeepEqual(rows[0], first) {
		t.Fatalf("回滚后应只剩第一条: %+v", rows)
	}
	// panic 同样回滚，且继续向上抛。
	func() {
		defer func() {
			if recover() == nil {
				t.Error("panic 应继续向上抛")
			}
		}()
		_ = st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			if _, err := l.AppendTx(ctx, tx, Entry{Actor: "kernel", Action: "config.change"}); err != nil {
				return err
			}
			panic("boom")
		})
	}()
	if n := rowCount(t, st.DB()); n != 1 {
		t.Fatalf("panic 回滚后 %d 行，期望 1", n)
	}
	// 链未被破坏：回滚没有消耗 seq，后续追加仍从 2 接续。
	next, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.stop"})
	if err != nil {
		t.Fatal(err)
	}
	if next.Seq != 2 || !bytes.Equal(next.PrevHash, first.Hash) {
		t.Fatalf("回滚后接续: seq=%d prev=%x，期望 2 与首条的 hash", next.Seq, next.PrevHash)
	}
	checkChain(t, loadRows(t, st.DB()))
}

func TestAppendFailureInOuterTxLeavesCallersWriteAndAuditAtomic(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 100)
	execW(t, st, `CREATE TABLE biz (k TEXT PRIMARY KEY)`)
	err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO biz (k) VALUES ('a')`); err != nil {
			return err
		}
		_, err := l.AppendTx(ctx, tx, Entry{Actor: "", Action: "config.change"}) // 非法 actor
		return err
	})
	if !errors.Is(err, ErrInvalidEntry) {
		t.Fatalf("err = %v", err)
	}
	var n int
	if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM biz`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("业务行 %d（err=%v），期望随审计失败一并回滚为 0", n, err)
	}
}

func TestAppendRefusesCorruptTail(t *testing.T) {
	ctx := context.Background()
	l, st, _ := newLog(t, 100)
	if _, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.start"}); err != nil {
		t.Fatal(err)
	}
	execW(t, st, `DROP TRIGGER audit_log_no_update`)
	execW(t, st, `UPDATE audit_log SET hash = x'00'`)
	_, err := l.Append(ctx, Entry{Actor: "kernel", Action: "kernel.stop"})
	if !errors.Is(err, ErrCorruptTail) {
		t.Fatalf("err = %v，期望 ErrCorruptTail（未知不等于空链）", err)
	}
	if n := rowCount(t, st.DB()); n != 1 {
		t.Fatalf("拒绝后 %d 行，期望 1", n)
	}
}

func TestAppendHonoursCancelledContext(t *testing.T) {
	l, st, _ := newLog(t, 100)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := l.Append(ctx, Entry{Actor: "kernel", Action: "a.b"}); err == nil {
		t.Fatal("已取消的 ctx 应返回错误")
	}
	if n := rowCount(t, st.DB()); n != 0 {
		t.Fatalf("取消后 %d 行，期望 0", n)
	}
}

// 并发 Append / AppendTx（含会回滚的事务）加并发读者：无 SQLITE_BUSY、无重复 seq、链完整。
func TestConcurrentAppendAndAppendTxWithReaders(t *testing.T) {
	ctx := context.Background()
	l, st, clk := newLog(t, 1_000_000)
	const (
		appenders = 6
		perWorker = 25
		readers   = 3
		verifiers = 2
	)
	var wg sync.WaitGroup
	var committed atomic.Int64
	errc := make(chan error, appenders*perWorker+(readers+verifiers)*4)

	stop := make(chan struct{})
	var rwg sync.WaitGroup
	for r := 0; r < readers; r++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			var lastMax int64
			for {
				select {
				case <-stop:
					return
				default:
				}
				var n, mx int64
				if err := st.DB().QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(seq), 0) FROM audit_log`).Scan(&n, &mx); err != nil {
					errc <- fmt.Errorf("并发读: %w", err)
					return
				}
				if n != mx || mx < lastMax { // 快照内 seq 必须是 1..n 的连续前缀，且不回退
					errc <- fmt.Errorf("读到不一致的快照: count=%d max=%d last=%d", n, mx, lastMax)
					return
				}
				lastMax = mx
			}
		}()
	}

	// 校验者：写入期间反复 Verify，每次都必须通过（读池快照里的链永远是自洽的前缀），且链尾不回退。
	for v := 0; v < verifiers; v++ {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			var last int64
			for {
				select {
				case <-stop:
					return
				default:
				}
				res, err := l.Verify(ctx)
				if err != nil {
					errc <- fmt.Errorf("并发 Verify: %w", err)
					return
				}
				if res.Records != res.HeadSeq || res.HeadSeq < last {
					errc <- fmt.Errorf("并发 Verify 结果不一致: %+v last=%d", res, last)
					return
				}
				last = res.HeadSeq
			}
		}()
	}

	for w := 0; w < appenders; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				clk.Advance(time.Microsecond)
				e := Entry{Actor: fmt.Sprintf("plugin:w%d", w), Action: "plugin.state", Payload: map[string]any{"i": i, "w": w}}
				var err error
				switch w % 3 {
				case 0:
					_, err = l.Append(ctx, e)
				case 1:
					err = st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
						_, err := l.AppendTx(ctx, tx, e)
						return err
					})
				default: // 一半回滚，不得留下记录或空洞
					err = st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
						if _, err := l.AppendTx(ctx, tx, e); err != nil {
							return err
						}
						if i%2 == 0 {
							return errRollback
						}
						return nil
					})
					if errors.Is(err, errRollback) {
						continue
					}
				}
				if err != nil {
					errc <- fmt.Errorf("worker %d #%d: %w", w, i, err)
					return
				}
				committed.Add(1)
			}
		}(w)
	}
	wg.Wait()
	close(stop)
	rwg.Wait()
	close(errc)
	for err := range errc {
		t.Error(err)
	}

	rows := loadRows(t, st.DB())
	if int64(len(rows)) != committed.Load() {
		t.Fatalf("落库 %d 行，已提交 %d 次", len(rows), committed.Load())
	}
	seen := map[int64]bool{}
	for _, r := range rows {
		if seen[r.Seq] {
			t.Fatalf("重复 seq %d", r.Seq)
		}
		seen[r.Seq] = true
	}
	checkChain(t, rows)

	// 并发写入结束后：整条链校验通过，记录数与链尾和落库内容、Head 一致。
	res, err := l.Verify(ctx)
	if err != nil {
		t.Fatalf("并发写入后 Verify: %v", err)
	}
	last := rows[len(rows)-1]
	if res.Records != committed.Load() || res.HeadSeq != last.Seq || !bytes.Equal(res.HeadHash, last.Hash) {
		t.Fatalf("Verify 结果 = %+v，期望 %d 条、链尾 (%d, %x)", res, committed.Load(), last.Seq, last.Hash)
	}
	if seq, hash, err := l.Head(ctx); err != nil || seq != res.HeadSeq || !bytes.Equal(hash, res.HeadHash) {
		t.Fatalf("Head = (%d, %x, %v)，期望 (%d, %x)", seq, hash, err, res.HeadSeq, res.HeadHash)
	}
}

var errRollback = errors.New("rollback requested")
