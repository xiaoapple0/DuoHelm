package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestOpenCreatesDataDirAndDB(t *testing.T) {
	s, dir := openStore(t, options{migrations: emptyMigrations()})
	fi, err := os.Stat(dir)
	if err != nil || !fi.IsDir() {
		t.Fatalf("数据目录应被创建: %v", err)
	}
	if runtime.GOOS != "windows" {
		if perm := fi.Mode().Perm(); perm != 0o700 {
			t.Errorf("新建数据目录权限 = %#o，期望 0700", perm)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, DBFileName)); err != nil {
		t.Errorf("数据库文件应是 <dataDir>/%s: %v", DBFileName, err)
	}
	if s.DB() == nil {
		t.Error("DB() 不应为 nil")
	}
}

func TestOpenRejectsUnusableDataDir(t *testing.T) {
	root := sandboxDir(t)
	file := filepath.Join(root, "afile")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	linkErr := os.Symlink(real, link)

	cases := []struct {
		name string
		dir  string
	}{
		{"相对路径", "relative/dir"},
		{"空串", ""},
		{"含问号", filepath.Join(root, "a?b")},
		{"是普通文件", file},
	}
	if linkErr == nil {
		cases = append(cases, struct{ name, dir string }{"符号链接（即使指向合规目录）", link})
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := open(context.Background(), c.dir, options{migrations: emptyMigrations()})
			if err == nil {
				_ = s.Close()
				t.Fatal("应拒绝打开")
			}
			if !errors.Is(err, ErrDataDir) {
				t.Errorf("err = %v，期望 ErrDataDir", err)
			}
		})
	}
}

// 预先存在的私有目录必须由平台的私有目录创建函数建出：Windows 上 os.MkdirAll 建出的目录会继承父目录的 ACE，
// 在 %TEMP% 下常含其他账户，按设计会被拒绝（不得为了通过而放宽校验）。
func TestOpenAcceptsExistingOwnPrivateDir(t *testing.T) {
	dir := sandboxDir(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := mkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	if err := chmodPrivate(dir); err != nil {
		t.Fatal(err)
	}
	openStoreAt(t, dir, options{migrations: emptyMigrations()})
}

// 每个连接（读池、写池里同时持有的多个连接）都必须带上 PRAGMA：只在第一个连接上设置的实现会在这里失败。
func TestPragmasHoldOnEveryConnection(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations(), writerConns: 4})
	ctx := context.Background()

	check := func(name string, db *sql.DB, wantQueryOnly string) {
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
	check("读池", s.DB(), "1")
	// 写池同时持有多个连接只在测试注入 writerConns>1 时可能；生产里写池只有 1 个连接。
	check("写池", s.wdb, "0")
}

func TestOpenFailsWhenPragmaCannotBeVerified(t *testing.T) {
	// busy_timeout 在 verifyPragmas 里与注入值核对：用错误期望调用它，证明核对会失败而不是被忽略。
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	err := s.verifyPragmas(context.Background(), 1234)
	if err == nil || !strings.Contains(err.Error(), "busy_timeout") {
		t.Fatalf("PRAGMA 与期望不符时应报错: %v", err)
	}
}

func TestDBIsReadOnly(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	_, err := s.DB().ExecContext(context.Background(), "CREATE TABLE sneaky (x)")
	if err == nil {
		t.Fatal("经 DB() 写入应被拒绝（query_only）")
	}
	if tableExists(t, s.DB(), "sneaky") {
		t.Error("表不应被创建")
	}
}

func TestCloseIsIdempotentAndBlocksWrites(t *testing.T) {
	dir := sandboxDir(t)
	s, err := open(context.Background(), dir, options{migrations: emptyMigrations()})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Errorf("重复 Close 应返回同一结果: %v", err)
	}
	err = s.WithWriteTx(context.Background(), func(*WriteTx) error { return nil })
	if !errors.Is(err, ErrClosed) {
		t.Errorf("关闭后 WithWriteTx err = %v，期望 ErrClosed", err)
	}
}

func TestBuiltinMigrationsOpenCleanly(t *testing.T) {
	// 真实内嵌目录：本 PR 只有 README.md；之后各包添加迁移时它仍应能加载并应用。
	dir := sandboxDir(t)
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if !tableExists(t, s.DB(), "schema_migrations") {
		t.Error("迁移器应创建 schema_migrations")
	}
	if _, err := loadMigrations(builtinMigrations()); err != nil {
		t.Errorf("内嵌迁移集不合规: %v", err)
	}
}
