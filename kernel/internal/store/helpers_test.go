package store

import (
	"context"
	"database/sql"
	"net/url"
	"path/filepath"
	"strconv"
	"testing"
	"testing/fstest"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// sandboxDir 建立零污染沙箱并返回其下尚不存在的数据目录路径。
func sandboxDir(t *testing.T) string {
	t.Helper()
	sb := testsandbox.New(t)
	return filepath.Join(sb.DataHome, "duohelm")
}

// openStore 在沙箱里按 opt 打开 Store。Close 登记在沙箱之后，所以先于沙箱清理执行（避免 Windows 上 -wal / -shm 被占用）。
func openStore(t *testing.T, opt options) (*Store, string) {
	t.Helper()
	dir := sandboxDir(t)
	return openStoreAt(t, dir, opt), dir
}

func openStoreAt(t *testing.T, dir string, opt options) *Store {
	t.Helper()
	s, err := open(context.Background(), dir, opt)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return s
}

// emptyMigrations 是不含任何迁移的迁移集，让测试不依赖真实 migrations/ 目录的内容。
func emptyMigrations() fstest.MapFS { return fstest.MapFS{} }

func mig(sqls ...string) fstest.MapFS {
	fs := fstest.MapFS{}
	for i := 0; i+1 < len(sqls); i += 2 {
		fs[sqls[i]] = &fstest.MapFile{Data: []byte(sqls[i+1])}
	}
	return fs
}

// rawDB 用独立的 sql.DB 打开同一个主库文件（测试自己持有的“另一个进程”），busy_timeout 毫秒可调。
func rawDB(t *testing.T, dir string, busyMS int) *sql.DB {
	t.Helper()
	return rawDBFile(t, filepath.Join(dir, DBFileName), busyMS)
}

// rawDBFile 与 rawDB 相同，但打开指定的库文件。
func rawDBFile(t *testing.T, path string, busyMS int) *sql.DB {
	t.Helper()
	q := url.Values{}
	q.Add("_pragma", "busy_timeout("+strconv.Itoa(busyMS)+")")
	db, err := sql.Open("sqlite", path+"?"+q.Encode())
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func execW(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := s.WithWriteTx(ctx, func(tx *WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("写入 %q: %v", query, err)
	}
}

func countRows(t *testing.T, db *sql.DB, table string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM "+table).Scan(&n); err != nil {
		t.Fatalf("COUNT %s: %v", table, err)
	}
	return n
}

func tableExists(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?`, name).Scan(&n); err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	return n > 0
}

// checkPragmas 在 db 的 4 个同时持有的连接上逐一读回五项 PRAGMA。
func checkPragmas(t *testing.T, name string, db *sql.DB, wantQueryOnly string) {
	t.Helper()
	ctx := context.Background()
	const n = 4
	conns := make([]*sql.Conn, 0, n)
	for range n { // 同时持有 n 个连接，迫使连接池打开 n 个不同的物理连接
		c, err := db.Conn(ctx)
		if err != nil {
			t.Fatalf("%s: Conn: %v", name, err)
		}
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i, c := range conns {
		for pragma, want := range map[string]string{
			"journal_mode": "wal", "foreign_keys": "1", "busy_timeout": "5000", "synchronous": "2", "query_only": wantQueryOnly,
		} {
			var got string
			if err := c.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil {
				t.Fatalf("%s 连接 %d: PRAGMA %s: %v", name, i, pragma, err)
			}
			if got != want {
				t.Errorf("%s 连接 %d: PRAGMA %s = %q，期望 %q", name, i, pragma, got, want)
			}
		}
	}
}
