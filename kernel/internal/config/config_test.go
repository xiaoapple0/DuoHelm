package config

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const pluginNS = "com.example.demo"

// fakeClock 是可手动推进的假时钟（并发安全）。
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

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type env struct {
	st  *store.Store
	log *audit.Log
	cfg *Store
	clk *fakeClock
}

// newEnv 在零污染沙箱里用真实迁移集（含 0010_audit.sql 与 0020_config.sql）打开 Store。
func newEnv(t *testing.T) *env {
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
	clk := newFakeClock(1_700_000_000_000_000_000)
	log := audit.New(st, clk)
	return &env{st: st, log: log, cfg: New(st, log, clk), clk: clk}
}

func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("写入 %q: %v", query, err)
	}
}

func (e *env) count(t *testing.T, table string) int {
	t.Helper()
	var n int
	if err := e.st.DB().QueryRow("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
		t.Fatalf("COUNT %s: %v", table, err)
	}
	return n
}

// auditPayloads 返回全部 config.change 审计的 payload 原始字节（按 seq）。
func (e *env) auditPayloads(t *testing.T) [][]byte {
	t.Helper()
	rows, err := e.st.DB().Query(`SELECT payload FROM audit_log WHERE action = 'config.change' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out [][]byte
	for rows.Next() {
		var p []byte
		if err := rows.Scan(&p); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (e *env) mustVerify(t *testing.T, wantRecords int64) {
	t.Helper()
	res, err := e.log.Verify(context.Background())
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.Records != wantRecords {
		t.Fatalf("审计记录数 = %d，want %d", res.Records, wantRecords)
	}
}

func sum(b string) string {
	s := sha256.Sum256([]byte(b))
	return hex.EncodeToString(s[:])
}

func TestNamespaceAndKeyValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	long128 := strings.Repeat("a", 128)
	namespaces := []struct {
		ns string
		ok bool
	}{
		{"kernel", true},
		{pluginNS, true},
		{"a.b", true},
		{"a.b-c.d", true},
		{"", false},
		{"Kernel", false},
		{"kernel\n", false},
		{"single", false},
		{"Com.Example.Demo", false},
		{"com.example.demo\n", false},
		{"com_example.demo", false},
		{"com..demo", false},
		{"中文.插件", false},
	}
	keys := []struct {
		key string
		ok  bool
	}{
		{"a", true},
		{"_x", true},
		{"A9", true},
		{"a.b-c_d", true},
		{long128, true},
		{"", false},
		{long128 + "a", false},
		{"-a", false},
		{".a", false},
		{"a b", false},
		{"a\n", false},
		{"a/b", false},
		{"中文", false},
	}
	for _, c := range namespaces {
		_, err := e.cfg.List(ctx, c.ns)
		if c.ok != (err == nil) {
			t.Errorf("List(%q) err = %v, want ok=%v", c.ns, err, c.ok)
		}
		if !c.ok && !errors.Is(err, ErrInvalid) {
			t.Errorf("List(%q) 非法 namespace 应满足 ErrInvalid: %v", c.ns, err)
		}
	}
	for _, c := range namespaces {
		for _, k := range keys {
			wantOK := c.ok && k.ok
			if !wantOK {
				if _, err := e.cfg.Get(ctx, c.ns, k.key); !errors.Is(err, ErrInvalid) {
					t.Errorf("Get(%q, %q) = %v, want ErrInvalid", c.ns, k.key, err)
				}
				if err := e.cfg.Set(ctx, "kernel", c.ns, k.key, json.RawMessage(`1`)); !errors.Is(err, ErrInvalid) {
					t.Errorf("Set(%q, %q) = %v, want ErrInvalid", c.ns, k.key, err)
				}
				if err := e.cfg.Delete(ctx, "kernel", c.ns, k.key); !errors.Is(err, ErrInvalid) {
					t.Errorf("Delete(%q, %q) = %v, want ErrInvalid", c.ns, k.key, err)
				}
				continue
			}
			if err := e.cfg.Set(ctx, "kernel", c.ns, k.key, json.RawMessage(`1`)); err != nil {
				t.Errorf("Set(%q, %q): %v", c.ns, k.key, err)
			}
		}
	}
	// 非法参数的调用既不写配置也不写审计；合法的每次 Set 各一条审计。
	wantRows := 0
	for _, c := range namespaces {
		for _, k := range keys {
			if c.ok && k.ok {
				wantRows++
			}
		}
	}
	if got := e.count(t, "config_kv"); got != wantRows {
		t.Errorf("config_kv 行数 = %d，want %d", got, wantRows)
	}
	if got := e.count(t, "audit_log"); got != wantRows {
		t.Errorf("audit_log 行数 = %d，want %d", got, wantRows)
	}
	e.mustVerify(t, int64(wantRows))
}

func TestValueValidation(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	// 恰好 64 KiB 的合法 JSON 字符串："" 占 2 字节。
	exact := `"` + strings.Repeat("x", MaxValueBytes-2) + `"`
	if len(exact) != MaxValueBytes {
		t.Fatalf("测试数据长度 %d", len(exact))
	}
	over := `"` + strings.Repeat("x", MaxValueBytes-1) + `"`
	good := []string{`null`, `0`, `-1.5e3`, `true`, `"s"`, `[1,2]`, `{"a":{"b":[]}}`, " \n{\"a\": 1}\t ", exact}
	bad := []string{``, ` `, `{`, `nope`, `{"a":}`, `{'a':1}`, `1 2`, `{"a":1}{"b":2}`, `undefined`, `NaN`, over}
	for i, v := range good {
		key := fmt.Sprintf("good%d", i)
		if err := e.cfg.Set(ctx, "kernel", "kernel", key, json.RawMessage(v)); err != nil {
			t.Errorf("Set 合法值 %d: %v", i, err)
			continue
		}
		got, err := e.cfg.Get(ctx, "kernel", key)
		if err != nil || string(got) != v {
			t.Errorf("Get 合法值 %d 应原样返回: err=%v，长度 %d vs %d", i, err, len(got), len(v))
		}
	}
	// 注意第二个参数是 actor。
	for i, v := range bad {
		err := e.cfg.Set(ctx, "kernel", "kernel", fmt.Sprintf("bad%d", i), json.RawMessage(v))
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("Set 非法值 %d (%.20q) = %v，want ErrInvalid", i, v, err)
		}
	}
	if err := e.cfg.Set(ctx, "kernel", "kernel", "nilvalue", nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("Set nil 值 = %v，want ErrInvalid", err)
	}
	if got := e.count(t, "config_kv"); got != len(good) {
		t.Errorf("config_kv 行数 = %d，want %d（非法值不得落库）", got, len(good))
	}
	if got := e.count(t, "audit_log"); got != len(good) {
		t.Errorf("audit_log 行数 = %d，want %d", got, len(good))
	}
}

func TestInvalidValueErrorDoesNotEchoValue(t *testing.T) {
	e := newEnv(t)
	const sentinel = "SENTINEL-sk-live-12345"
	err := e.cfg.Set(context.Background(), "kernel", "kernel", "k", json.RawMessage(`{"token": `+sentinel+`}`))
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(err.Error(), sentinel) {
		t.Errorf("错误文案回显了值: %v", err)
	}
}

func TestSetGetOverwriteAndCopySemantics(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if _, err := e.cfg.Get(ctx, "kernel", "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get 不存在 = %v，want ErrNotFound", err)
	}
	in := json.RawMessage(`{"a":1}`)
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", in); err != nil {
		t.Fatal(err)
	}
	in[2] = 'Z' // 调用方事后改自己的切片不得影响已存的值
	got, err := e.cfg.Get(ctx, "kernel", "k")
	if err != nil || string(got) != `{"a":1}` {
		t.Fatalf("Get = %q, %v", got, err)
	}
	got[2] = 'Y' // 改返回值也不得影响存储
	if again, _ := e.cfg.Get(ctx, "kernel", "k"); string(again) != `{"a":1}` {
		t.Errorf("存储被返回值的修改影响: %q", again)
	}
	e.clk.Advance(time.Second)
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(`[2]`)); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.cfg.Get(ctx, "kernel", "k"); string(got) != `[2]` {
		t.Errorf("覆盖后 Get = %q", got)
	}
	if n := e.count(t, "config_kv"); n != 1 {
		t.Errorf("覆盖不应新增行: %d", n)
	}
	// 同一 key 在不同命名空间互不影响。
	if err := e.cfg.Set(ctx, "kernel", pluginNS, "k", json.RawMessage(`"p"`)); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.cfg.Get(ctx, "kernel", "k"); string(got) != `[2]` {
		t.Errorf("kernel 命名空间被污染: %q", got)
	}
	if got, _ := e.cfg.Get(ctx, pluginNS, "k"); string(got) != `"p"` {
		t.Errorf("插件命名空间 Get = %q", got)
	}
}

func TestUpdatedAtNsFromClock(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	t0 := e.clk.Now().UnixNano()
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(`1`)); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(5 * time.Second)
	t1 := e.clk.Now().UnixNano()
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(`2`)); err != nil {
		t.Fatal(err)
	}
	items, err := e.cfg.List(ctx, "kernel")
	if err != nil || len(items) != 1 {
		t.Fatalf("List = %v, %v", items, err)
	}
	if items[0].UpdatedAtNs != t1 || t1 == t0 {
		t.Errorf("UpdatedAtNs = %d，want %d", items[0].UpdatedAtNs, t1)
	}
}

func TestListSortedByKeyAndIsolatedByNamespace(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	empty, err := e.cfg.List(ctx, "kernel")
	if err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("空命名空间 List = %#v, %v，want 非 nil 空切片", empty, err)
	}
	// 故意乱序写入；字节序：大写 < '_' < 小写，"a" < "a.b" < "a1"。
	for _, k := range []string{"b", "a1", "_z", "a.b", "a", "Z", "m"} {
		if err := e.cfg.Set(ctx, "kernel", "kernel", k, json.RawMessage(fmt.Sprintf("%q", k))); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.cfg.Set(ctx, "kernel", pluginNS, "other", json.RawMessage(`1`)); err != nil {
		t.Fatal(err)
	}
	items, err := e.cfg.List(ctx, "kernel")
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, it := range items {
		keys = append(keys, it.Key)
		if string(it.Value) != fmt.Sprintf("%q", it.Key) {
			t.Errorf("key %q 的值 = %s", it.Key, it.Value)
		}
	}
	want := []string{"Z", "_z", "a", "a.b", "a1", "b", "m"}
	if strings.Join(keys, ",") != strings.Join(want, ",") {
		t.Errorf("List keys = %v，want %v", keys, want)
	}
	pl, _ := e.cfg.List(ctx, pluginNS)
	if len(pl) != 1 || pl[0].Key != "other" {
		t.Errorf("插件命名空间 List = %v", pl)
	}
}

func TestDeleteRemovesAndMissingIsNotFoundWithoutAudit(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "absent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Delete 不存在 = %v，want ErrNotFound", err)
	}
	if n := e.count(t, "audit_log"); n != 0 {
		t.Fatalf("Delete 不存在不得写审计，audit_log 行数 = %d", n)
	}
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(`1`)); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "k"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.cfg.Get(ctx, "kernel", "k"); !errors.Is(err, ErrNotFound) {
		t.Errorf("删除后 Get = %v", err)
	}
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "k"); !errors.Is(err, ErrNotFound) {
		t.Errorf("重复 Delete = %v", err)
	}
	e.mustVerify(t, 2)
}

func TestAuditRecordContent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const secretish = "SENTINEL-VALUE-should-never-be-audited"
	v1 := `{"note":"` + secretish + `"}`
	v2 := `[1,2,3]`
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(v1)); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Set(ctx, "plugin:"+pluginNS, pluginNS, "k", json.RawMessage(v2)); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(v2)); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "k"); err != nil {
		t.Fatal(err)
	}
	// audit 的 payload 是键排序的规范化 JSON，逐字节比对 key 集合与取值，防止多记或漏记字段。
	want := []string{
		`{"key":"k","namespace":"kernel","new_sha256":"` + sum(v1) + `","old_sha256":null,"op":"set"}`,
		`{"key":"k","namespace":"` + pluginNS + `","new_sha256":"` + sum(v2) + `","old_sha256":null,"op":"set"}`,
		`{"key":"k","namespace":"kernel","new_sha256":"` + sum(v2) + `","old_sha256":"` + sum(v1) + `","op":"set"}`,
		`{"key":"k","namespace":"kernel","new_sha256":null,"old_sha256":"` + sum(v2) + `","op":"delete"}`,
	}
	got := e.auditPayloads(t)
	if len(got) != len(want) {
		t.Fatalf("config.change 审计 %d 条，want %d", len(got), len(want))
	}
	for i := range want {
		if string(got[i]) != want[i] {
			t.Errorf("审计 %d payload =\n%s\nwant\n%s", i, got[i], want[i])
		}
		if bytes.Contains(got[i], []byte(secretish)) {
			t.Errorf("审计 %d 含配置原值", i)
		}
	}
	rows, err := e.st.DB().Query(`SELECT actor, action FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	wantActors := []string{"kernel", "plugin:" + pluginNS, "kernel", "kernel"}
	i := 0
	for rows.Next() {
		var actor, action string
		if err := rows.Scan(&actor, &action); err != nil {
			t.Fatal(err)
		}
		if actor != wantActors[i] || action != "config.change" {
			t.Errorf("审计 %d actor/action = %q/%q", i, actor, action)
		}
		i++
	}
	e.mustVerify(t, 4)
}

// 审计写入失败时，配置与审计都不落库：用 audit_log 上的 BEFORE INSERT 触发器注入一次真实的审计失败。
func TestAuditFailureRollsBackConfigWrites(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := e.cfg.Set(ctx, "kernel", "kernel", "keep", json.RawMessage(`"old"`)); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Minute)
	before, err := e.cfg.List(ctx, "kernel")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(t, `CREATE TRIGGER fail_audit BEFORE INSERT ON audit_log BEGIN SELECT RAISE(ABORT, 'injected audit failure'); END`)

	// 新键 Set：不得留下配置行。
	err = e.cfg.Set(ctx, "kernel", "kernel", "fresh", json.RawMessage(`1`))
	if err == nil || !strings.Contains(err.Error(), "injected audit failure") {
		t.Fatalf("Set 新键应因审计失败返回错误: %v", err)
	}
	if _, err := e.cfg.Get(ctx, "kernel", "fresh"); !errors.Is(err, ErrNotFound) {
		t.Errorf("审计失败后新键仍可读: %v", err)
	}
	// 覆盖 Set：旧值与 updated_at_ns 都不变。
	if err := e.cfg.Set(ctx, "kernel", "kernel", "keep", json.RawMessage(`"new"`)); err == nil {
		t.Fatal("Set 覆盖应因审计失败返回错误")
	}
	// Delete：行仍在。
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "keep"); err == nil {
		t.Fatal("Delete 应因审计失败返回错误")
	}
	after, err := e.cfg.List(ctx, "kernel")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) || len(after) != 1 || string(after[0].Value) != `"old"` || after[0].UpdatedAtNs != before[0].UpdatedAtNs {
		t.Errorf("审计失败后配置被改变: before=%v after=%v", before, after)
	}
	if n := e.count(t, "audit_log"); n != 1 {
		t.Errorf("audit_log 行数 = %d，want 1", n)
	}

	// 恢复后同样的操作成功，链不留空洞（失败的事务没有消耗 seq）。
	e.exec(t, `DROP TRIGGER fail_audit`)
	if err := e.cfg.Set(ctx, "kernel", "kernel", "fresh", json.RawMessage(`1`)); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "keep"); err != nil {
		t.Fatal(err)
	}
	e.mustVerify(t, 3)
}

// 非法 actor 是审计层拒绝的另一种失败路径：同样整体回滚，且发生在配置写入之后。
func TestInvalidActorRollsBackConfigWrite(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	for _, actor := range []string{"", "bad\nactor", strings.Repeat("a", audit.MaxActorBytes+1)} {
		err := e.cfg.Set(ctx, actor, "kernel", "k", json.RawMessage(`1`))
		if !errors.Is(err, audit.ErrInvalidEntry) {
			t.Errorf("Set actor=%q err = %v，want audit.ErrInvalidEntry", actor, err)
		}
	}
	if _, err := e.cfg.Get(ctx, "kernel", "k"); !errors.Is(err, ErrNotFound) {
		t.Errorf("非法 actor 的 Set 留下了配置: %v", err)
	}
	if err := e.cfg.Set(ctx, "kernel", "kernel", "k", json.RawMessage(`1`)); err != nil {
		t.Fatal(err)
	}
	if err := e.cfg.Delete(ctx, "", "kernel", "k"); !errors.Is(err, audit.ErrInvalidEntry) {
		t.Errorf("Delete 非法 actor = %v", err)
	}
	if got, err := e.cfg.Get(ctx, "kernel", "k"); err != nil || string(got) != `1` {
		t.Errorf("非法 actor 的 Delete 删掉了配置: %q, %v", got, err)
	}
	if n := e.count(t, "audit_log"); n != 1 {
		t.Errorf("audit_log 行数 = %d，want 1", n)
	}
}

func TestVerifyPassesAfterManySetsAndDeletes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	records := int64(0)
	for round := 0; round < 5; round++ {
		for i := 0; i < 6; i++ {
			e.clk.Advance(time.Millisecond)
			if err := e.cfg.Set(ctx, "kernel", "kernel", fmt.Sprintf("k%d", i), json.RawMessage(fmt.Sprintf(`{"round":%d}`, round))); err != nil {
				t.Fatal(err)
			}
			records++
		}
		for i := 0; i < 6; i += 2 {
			if err := e.cfg.Delete(ctx, "kernel", "kernel", fmt.Sprintf("k%d", i)); err != nil {
				t.Fatal(err)
			}
			records++
			if err := e.cfg.Delete(ctx, "kernel", "kernel", fmt.Sprintf("k%d", i)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("重复删除 = %v", err)
			}
		}
	}
	e.mustVerify(t, records)
	if got := e.count(t, "config_kv"); got != 3 {
		t.Errorf("config_kv 行数 = %d，want 3", got)
	}
}

func TestConcurrentWritesKeepConfigAndAuditConsistent(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	const workers, perWorker = 6, 15
	var ok, reads atomic.Int64
	var wg, readers sync.WaitGroup
	stop := make(chan struct{})
	for r := 0; r < 2; r++ { // 并发读者；测试结束前必须全部退出（见下方 readers.Wait）
		readers.Add(1)
		go func() {
			defer readers.Done()
			for { // 先读后查 stop：每个读者至少完成一次读取，断言不依赖调度
				if _, err := e.cfg.List(ctx, "kernel"); err != nil {
					t.Errorf("并发 List: %v", err)
					return
				}
				reads.Add(1)
				select {
				case <-stop:
					return
				default:
				}
			}
		}()
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				key := fmt.Sprintf("k%d", i%5) // 多个 worker 争同一批键
				var err error
				if i%3 == 2 {
					err = e.cfg.Delete(ctx, "kernel", "kernel", key)
					if errors.Is(err, ErrNotFound) {
						continue
					}
				} else {
					err = e.cfg.Set(ctx, "kernel", "kernel", key, json.RawMessage(fmt.Sprintf(`{"w":%d,"i":%d}`, w, i)))
				}
				if err != nil {
					t.Errorf("并发写: %v", err)
					return
				}
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	close(stop)
	readers.Wait()
	if reads.Load() == 0 {
		t.Error("并发读者一次读取都没有完成，用例没有覆盖读写并发")
	}
	e.mustVerify(t, ok.Load())
	if n := int64(e.count(t, "audit_log")); n != ok.Load() {
		t.Errorf("audit_log 行数 %d != 成功操作数 %d", n, ok.Load())
	}
}

func TestNewNilArgumentsPanic(t *testing.T) {
	e := newEnv(t)
	mustPanic := func(name string, f func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Errorf("%s 应 panic", name)
			}
		}()
		f()
	}
	mustPanic("nil store", func() { New(nil, e.log, nil) })
	mustPanic("nil log", func() { New(e.st, nil, nil) })
	if New(e.st, e.log, nil).clock == nil {
		t.Error("nil clock 应回退到 audit.SystemClock")
	}
}

func TestReadFailureIsNotNotFound(t *testing.T) {
	e := newEnv(t)
	e.exec(t, `DROP TABLE config_kv`)
	ctx := context.Background()
	if _, err := e.cfg.Get(ctx, "kernel", "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Get 读取失败 = %v，不得当作 ErrNotFound", err)
	}
	if _, err := e.cfg.List(ctx, "kernel"); err == nil {
		t.Error("List 读取失败应返回错误而不是空切片")
	}
	if err := e.cfg.Delete(ctx, "kernel", "kernel", "k"); err == nil || errors.Is(err, ErrNotFound) {
		t.Errorf("Delete 读取旧值失败 = %v，不得当作 ErrNotFound", err)
	}
}

// 迁移 0020 创建的表结构与规格一致，且重复打开（已应用）不报错。
func TestMigrationSchema(t *testing.T) {
	e := newEnv(t)
	rows, err := e.st.DB().Query(`SELECT name, type, "notnull", pk FROM pragma_table_info('config_kv') ORDER BY cid`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var name, typ string
		var notNull, pk int
		if err := rows.Scan(&name, &typ, &notNull, &pk); err != nil {
			t.Fatal(err)
		}
		got = append(got, fmt.Sprintf("%s %s %d %d", name, typ, notNull, pk))
	}
	want := []string{"namespace TEXT 1 1", "key TEXT 1 2", "value BLOB 1 0", "updated_at_ns INTEGER 1 0"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("config_kv 列 = %v，want %v", got, want)
	}
	var v int
	if err := e.st.DB().QueryRow(`SELECT version FROM schema_migrations WHERE name = 'config'`).Scan(&v); err != nil || v != 20 {
		t.Errorf("schema_migrations 中 config 的版本 = %d, %v，want 20", v, err)
	}
}
