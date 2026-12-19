package runver

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

type env struct {
	st  *store.Store
	log *audit.Log
}

// newEnv 在零污染沙箱里用真实迁移集（含 0010_audit.sql 与 0070_run_version.sql）打开 Store。
func newEnv(t *testing.T) *env {
	t.Helper()
	sb := testsandbox.New(t)
	st, err := store.Open(context.Background(), filepath.Join(sb.DataHome, "duohelm"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &env{st: st, log: audit.New(st, nil)}
}

func (e *env) record(t *testing.T, version string) Result {
	t.Helper()
	res, err := Record(context.Background(), e.st, e.log, "kernel", version)
	if err != nil {
		t.Fatalf("Record(%q): %v", version, err)
	}
	return res
}

// updatedRecords 返回全部 kernel.updated 审计的 payload。
func (e *env) updatedRecords(t *testing.T) []map[string]string {
	t.Helper()
	recs, err := e.log.List(context.Background(), 0, 100, false)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]string
	for _, r := range recs {
		if r.Action != ActionUpdated {
			continue
		}
		var p map[string]string
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			t.Fatalf("payload %s: %v", r.Payload, err)
		}
		out = append(out, p)
	}
	return out
}

func (e *env) stored(t *testing.T) (string, bool) {
	t.Helper()
	var v string
	err := e.st.DB().QueryRowContext(context.Background(), `SELECT version FROM kernel_run_version WHERE id = 1`).Scan(&v)
	if err != nil {
		return "", false
	}
	return v, true
}

func (e *env) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := e.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestFirstRunRecordsWithoutAudit(t *testing.T) {
	e := newEnv(t)
	res := e.record(t, "1.0.0")
	if !res.Recorded || res.Changed || res.Previous != "" {
		t.Fatalf("首次记录的结果不对: %+v", res)
	}
	if v, ok := e.stored(t); !ok || v != "1.0.0" {
		t.Fatalf("记录的版本 = %q, %v", v, ok)
	}
	if got := e.updatedRecords(t); len(got) != 0 {
		t.Fatalf("首次记录不应写 kernel.updated，实际 %v", got)
	}
}

func TestSameVersionWritesNothing(t *testing.T) {
	e := newEnv(t)
	e.record(t, "1.0.0")
	res := e.record(t, "1.0.0")
	if res.Changed || res.Recorded || res.Previous != "1.0.0" {
		t.Fatalf("同版本重启的结果不对: %+v", res)
	}
	if got := e.updatedRecords(t); len(got) != 0 {
		t.Fatalf("同版本重启不应写 kernel.updated，实际 %v", got)
	}
}

func TestVersionChangeWritesUpdatedAudit(t *testing.T) {
	e := newEnv(t)
	e.record(t, "1.0.0")
	res := e.record(t, "1.1.0")
	if !res.Changed || res.Previous != "1.0.0" {
		t.Fatalf("版本变化的结果不对: %+v", res)
	}
	got := e.updatedRecords(t)
	if len(got) != 1 || got[0]["from_version"] != "1.0.0" || got[0]["to_version"] != "1.1.0" {
		t.Fatalf("kernel.updated 的 payload 不对: %v", got)
	}
	if v, _ := e.stored(t); v != "1.1.0" {
		t.Fatalf("记录的版本 = %q，应更新为 1.1.0", v)
	}
	// 随后的同版本重启不再写审计。
	e.record(t, "1.1.0")
	if got := e.updatedRecords(t); len(got) != 1 {
		t.Fatalf("同版本重启重复写了审计: %v", got)
	}
	if _, err := e.log.Verify(context.Background()); err != nil {
		t.Fatalf("审计链校验: %v", err)
	}
}

// 降级与 dev 构建切换同样是版本变化：审计要如实记录，而不是只记“升级”。
func TestDowngradeAndDevAreRecorded(t *testing.T) {
	e := newEnv(t)
	e.record(t, "2.0.0")
	e.record(t, "1.9.0")
	e.record(t, "dev")
	got := e.updatedRecords(t)
	if len(got) != 2 || got[0]["from_version"] != "2.0.0" || got[0]["to_version"] != "1.9.0" ||
		got[1]["from_version"] != "1.9.0" || got[1]["to_version"] != "dev" {
		t.Fatalf("降级与 dev 切换的审计不对: %v", got)
	}
}

// 审计写入失败时版本记录必须同事务回滚：否则下一次启动看到“版本相同”，这次更新就永远没有审计。
func TestAuditFailureRollsBackRecord(t *testing.T) {
	e := newEnv(t)
	e.record(t, "1.0.0")
	if _, err := Record(context.Background(), e.st, e.log, "", "1.1.0"); err == nil {
		t.Fatal("actor 为空时审计应失败，Record 却成功了")
	}
	if v, _ := e.stored(t); v != "1.0.0" {
		t.Fatalf("审计失败后记录的版本 = %q，应仍为 1.0.0（同事务回滚）", v)
	}
	res := e.record(t, "1.1.0")
	if !res.Changed {
		t.Fatalf("重试时应仍然检测到版本变化: %+v", res)
	}
	if got := e.updatedRecords(t); len(got) != 1 {
		t.Fatalf("重试后应恰有一条 kernel.updated，实际 %v", got)
	}
}

func TestCorruptRowFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		sql  string
		args []any
	}{
		{"版本列是二进制类型", `INSERT INTO kernel_run_version (id, version) VALUES (1, X'31')`, nil},
		{"版本含控制字符", `INSERT INTO kernel_run_version (id, version) VALUES (1, ?)`, []any{"1.0\x01.0"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.exec(t, tc.sql, tc.args...)
			_, err := Record(context.Background(), e.st, e.log, "kernel", "1.1.0")
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("损坏的行应返回 ErrCorrupt，实际 %v", err)
			}
			if got := e.updatedRecords(t); len(got) != 0 {
				t.Fatalf("损坏的行不应写审计: %v", got)
			}
		})
	}
}

func TestInvalidVersionRejectedWithoutWrite(t *testing.T) {
	e := newEnv(t)
	for _, v := range []string{"", strings.Repeat("v", MaxVersionBytes+1), "1.0\n0", "1.0\x00", "\xff\xfe"} {
		if _, err := Record(context.Background(), e.st, e.log, "kernel", v); !errors.Is(err, ErrInvalidVersion) {
			t.Errorf("Record(%q) = %v，应返回 ErrInvalidVersion", v, err)
		}
	}
	if _, ok := e.stored(t); ok {
		t.Fatal("非法版本不应写入任何记录")
	}
	if _, err := Record(context.Background(), nil, e.log, "kernel", "1.0.0"); err == nil {
		t.Fatal("store 为 nil 应报错")
	}
}

// 迁移编号必须在 migrations/README.md 的预分配表里登记，且迁移文件真实存在。
func TestMigrationRegistered(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "store", "migrations", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(readme), "0070_run_version.sql") {
		t.Error("migrations/README.md 未登记 0070_run_version.sql")
	}
	if _, err := os.Stat(filepath.Join("..", "store", "migrations", "0070_run_version.sql")); err != nil {
		t.Error(err)
	}
}
