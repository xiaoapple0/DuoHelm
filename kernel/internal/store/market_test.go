package store

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func openMarketOn(t *testing.T, s *Store, fsys fs.FS) *Market {
	t.Helper()
	m, err := s.openMarket(context.Background(), fsys)
	if err != nil {
		t.Fatalf("openMarket: %v", err)
	}
	return m
}

// marketOpenErr 期望行情库打开失败，检查错误带库名、能识别 want（为 nil 时只要求失败）并包含 mentions。
func marketOpenErr(t *testing.T, s *Store, fsys fs.FS, want error, mentions ...string) {
	t.Helper()
	m, err := s.openMarket(context.Background(), fsys)
	if err == nil {
		t.Fatal("行情库应拒绝打开")
	}
	if m != nil {
		t.Errorf("失败时不应返回 Market: %v", m)
	}
	for _, text := range append(mentions, MarketDBFileName) {
		if !strings.Contains(err.Error(), text) {
			t.Errorf("错误应包含 %q: %v", text, err)
		}
	}
	if want != nil && !errors.Is(err, want) {
		t.Errorf("err = %v，期望 %v", err, want)
	}
}

func marketMustWrite(t *testing.T, m *Market, query string, args ...any) {
	t.Helper()
	ctx := context.Background()
	if err := m.WithWriteTx(ctx, func(tx *WriteTx) error {
		_, err := tx.ExecContext(ctx, query, args...)
		return err
	}); err != nil {
		t.Fatalf("行情库写入 %q: %v", query, err)
	}
}

func requireNotExist(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("%s 不应存在: %v", filepath.Base(path), err)
	}
}

func TestOpenMarketUsesSeparateFileAndMigrations(t *testing.T) {
	s, dir := openStore(t, options{migrations: mig("0010_main.sql", "CREATE TABLE main_only (x);")})
	m := openMarketOn(t, s, mig("0010_market.sql", "CREATE TABLE market_only (x);")) // 与主库编号相同

	if MarketDBFileName == DBFileName {
		t.Fatal("两个库不得同名")
	}
	// 经独立连接读磁盘上的两个文件，而不是只看两个句柄各自的视图。
	mainFile := rawDB(t, dir, 5000)
	marketFile := rawDBFile(t, filepath.Join(dir, MarketDBFileName), 5000)
	if !tableExists(t, mainFile, "main_only") || tableExists(t, mainFile, "market_only") {
		t.Error("主库文件应只有主库的表")
	}
	if !tableExists(t, marketFile, "market_only") || tableExists(t, marketFile, "main_only") {
		t.Error("行情库文件应只有行情库的表")
	}
	if tableExists(t, s.DB(), "market_only") || tableExists(t, m.DB(), "main_only") {
		t.Error("一个库里建的表不应在另一个库里可见")
	}
}

func TestOpenDoesNotCreateMarketDB(t *testing.T) {
	dir := sandboxDir(t)
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	execW(t, s, "CREATE TABLE t (x)")
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, DBFileName)); err != nil {
		t.Fatalf("主库文件应存在: %v", err)
	}
	requireNotExist(t, filepath.Join(dir, MarketDBFileName))
}

func TestMarketWriteTxAndReadOnlyDB(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	m := openMarketOn(t, s, mig("0001_t.sql", "CREATE TABLE t (x);"))
	ctx := context.Background()

	marketMustWrite(t, m, "INSERT INTO t VALUES (1)")
	boom := errors.New("boom")
	err := m.WithWriteTx(ctx, func(tx *WriteTx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO t VALUES (2)"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Errorf("fn 的错误应原样返回: %v", err)
	}
	if got := countRows(t, m.DB(), "t"); got != 1 {
		t.Errorf("提交 1 行、回滚 1 行后应有 1 行，实际 %d", got)
	}
	if _, err := m.DB().ExecContext(ctx, "INSERT INTO t VALUES (3)"); err == nil {
		t.Error("经 DB() 写入应被拒绝（query_only）")
	}
	if got := countRows(t, m.DB(), "t"); got != 1 {
		t.Errorf("被拒绝的写入不应生效，实际 %d 行", got)
	}
}

func TestMarketPragmasHoldOnEveryConnection(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations(), writerConns: 4})
	m := openMarketOn(t, s, emptyMigrations())
	checkPragmas(t, "行情读池", m.DB(), "1")
	checkPragmas(t, "行情写池", m.wdb, "0")
}

// holdWrite 在后台开一个写事务并停在 fn 里，返回时事务已取得写锁。finish 放行并返回事务结果（可重复调用）。
func holdWrite(t *testing.T, write func(context.Context, func(*WriteTx) error) error) (finish func() error) {
	t.Helper()
	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- write(ctx, func(tx *WriteTx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO t VALUES (1)"); err != nil {
				return err
			}
			close(entered)
			<-release
			return nil
		})
	}()
	var once sync.Once
	var result error
	finish = func() error {
		once.Do(func() {
			close(release)
			result = <-done
		})
		return result
	}
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("写事务提前结束: %v", err)
	}
	t.Cleanup(func() { _ = finish() }) // 后注册先执行：在关闭 Store 之前放行
	return finish
}

func TestMarketAndMainWritesDoNotBlockEachOther(t *testing.T) {
	s, _ := openStore(t, options{migrations: mig("0001_t.sql", "CREATE TABLE t (x);")})
	m := openMarketOn(t, s, mig("0001_t.sql", "CREATE TABLE t (x);"))

	cases := []struct {
		name        string
		held, other func(context.Context, func(*WriteTx) error) error
	}{
		{"主库写事务未结束时写行情库", s.WithWriteTx, m.WithWriteTx},
		{"行情库写事务未结束时写主库", m.WithWriteTx, s.WithWriteTx},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			finish := holdWrite(t, c.held)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := c.other(ctx, func(tx *WriteTx) error {
				_, err := tx.ExecContext(ctx, "INSERT INTO t VALUES (2)")
				return err
			}); err != nil {
				t.Errorf("另一个库的写入被阻塞或失败: %v", err)
			}
			if err := finish(); err != nil {
				t.Errorf("持有中的写事务应能提交: %v", err)
			}
		})
	}
}

func TestOpenMarketRejectsIncompatibleSchema(t *testing.T) {
	dir := sandboxDir(t)
	ctx := context.Background()
	newer := mig("0001_a.sql", "CREATE TABLE a (x);", "0002_b.sql", "CREATE TABLE b (x);")

	s, err := open(ctx, dir, options{migrations: emptyMigrations()})
	if err != nil {
		t.Fatal(err)
	}
	openMarketOn(t, s, newer)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	s = openStoreAt(t, dir, options{migrations: emptyMigrations()})
	marketOpenErr(t, s, mig("0001_a.sql", "CREATE TABLE a (x);"), ErrSchemaTooNew)
	marketOpenErr(t, s, mig("0001_renamed.sql", "CREATE TABLE a (x);", "0002_b.sql", "CREATE TABLE b (x);"), ErrMigrationConflict)
	marketOpenErr(t, s, mig("0002_b.sql", "CREATE TABLE b (x);", "0003_c.sql", "CREATE TABLE c (x);"), ErrMigrationConflict) // 缺 0001

	m := openMarketOn(t, s, newer) // 被拒绝的打开没有改变行情库
	if tableExists(t, m.DB(), "c") || countRows(t, m.DB(), "schema_migrations") != 2 {
		t.Error("被拒绝的打开不得应用任何迁移")
	}
}

// 把主库文件误拷成 marketdata.db：迁移版本对不上，拒绝打开。
// 注入固定的迁移集：返回哪个哨兵取决于行情库认识哪些版本，不能随内嵌行情目录的内容变化。
func TestOpenMarketRejectsCopiedMainDB(t *testing.T) {
	dir := sandboxDir(t)
	ctx := context.Background()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, DBFileName))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, MarketDBFileName), body, 0o600); err != nil {
		t.Fatal(err)
	}
	s = openStoreAt(t, dir, options{})
	marketOpenErr(t, s, emptyMigrations(), ErrSchemaTooNew)
	// 行情库认识的版本号与主库相同时，按名称不符拒绝。
	marketOpenErr(t, s, mig("0010_market.sql", "CREATE TABLE market_only (x);"), ErrMigrationConflict)
}

func TestOpenMarketFailureKeepsMainStoreUsable(t *testing.T) {
	good := mig("0001_ok.sql", "CREATE TABLE ok (x);", "0002_next.sql", "CREATE TABLE next (x);")

	mainStillUsable := func(t *testing.T, s *Store, dir string) {
		t.Helper()
		execW(t, s, "CREATE TABLE IF NOT EXISTS still (x)")
		execW(t, s, "INSERT INTO still VALUES (1)")
		requireLocked(t, dir)
	}

	t.Run("迁移失败", func(t *testing.T) {
		s, dir := openStore(t, options{migrations: emptyMigrations()})
		marketOpenErr(t, s, mig("0001_ok.sql", "CREATE TABLE ok (x);", "0002_next.sql", "INSERT INTO no_such_table VALUES (1);"), nil, "0002_next")
		mainStillUsable(t, s, dir)
		m := openMarketOn(t, s, good)
		if !tableExists(t, m.DB(), "next") {
			t.Error("换成正确的迁移集后应补上失败的迁移")
		}
	})

	t.Run("文件不是 SQLite", func(t *testing.T) {
		s, dir := openStore(t, options{migrations: emptyMigrations()})
		path := filepath.Join(dir, MarketDBFileName)
		garbage := bytes.Repeat([]byte("not a sqlite database\n"), 200)
		if err := os.WriteFile(path, garbage, 0o600); err != nil {
			t.Fatal(err)
		}
		marketOpenErr(t, s, good, nil)
		got, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(got, garbage) {
			t.Errorf("损坏的文件不得被删除、重建或覆盖: len=%d err=%v", len(got), err)
		}
		mainStillUsable(t, s, dir)
		// Windows 上句柄未关闭时删除会失败，顺带证明失败路径没有泄漏句柄。
		if err := os.Remove(path); err != nil {
			t.Fatalf("移走损坏文件: %v", err)
		}
		openMarketOn(t, s, good)
	})
}

func TestOpenMarketTwiceAndAfterClose(t *testing.T) {
	t.Run("重复打开", func(t *testing.T) {
		s, _ := openStore(t, options{migrations: emptyMigrations()})
		m := openMarketOn(t, s, mig("0001_t.sql", "CREATE TABLE t (x);"))
		again, err := s.OpenMarket(context.Background())
		if err == nil || again != nil {
			t.Fatalf("重复打开应返回错误: %v, %v", again, err)
		}
		if errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), MarketDBFileName) {
			t.Errorf("错误应指明行情库且不是 ErrClosed: %v", err)
		}
		marketMustWrite(t, m, "INSERT INTO t VALUES (1)")
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if _, err := s.OpenMarket(context.Background()); !errors.Is(err, ErrClosed) {
			t.Errorf("关闭后 OpenMarket err = %v，期望 ErrClosed", err)
		}
	})

	t.Run("关闭后打开不创建文件", func(t *testing.T) {
		s, dir := openStore(t, options{migrations: emptyMigrations()})
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		_, err := s.OpenMarket(context.Background())
		if !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), MarketDBFileName) {
			t.Errorf("err = %v，期望带库名的 ErrClosed", err)
		}
		requireNotExist(t, filepath.Join(dir, MarketDBFileName))
	})
}

// Close 的顺序：等行情库在途写事务提交 → 关主库 → 放锁。
func TestCloseWaitsForMarketWriteAndReleasesLock(t *testing.T) {
	dir := sandboxDir(t)
	ctx := context.Background()
	schema := mig("0001_t.sql", "CREATE TABLE t (x);")
	s, err := open(ctx, dir, options{migrations: schema})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	m := openMarketOn(t, s, schema)
	finish := holdWrite(t, m.WithWriteTx)

	closed := make(chan error, 1)
	go func() { closed <- s.Close() }()
	// 等 Close 走到关闭行情库这一步（它持有行情库的 closeMu 并等写信号量），不靠固定时长。
	deadline := time.Now().Add(20 * time.Second)
	for m.closeMu.TryLock() {
		m.closeMu.Unlock()
		if time.Now().After(deadline) {
			t.Fatal("Close 没有进入行情库的关闭步骤")
		}
		time.Sleep(time.Millisecond)
	}

	requireLocked(t, dir)
	execW(t, s, "INSERT INTO t VALUES (2)") // 行情库还没关完时，主库尚未关闭
	select {
	case err := <-closed:
		t.Fatalf("行情库写事务未结束时 Close 就返回了: %v", err)
	default:
	}

	if err := finish(); err != nil {
		t.Fatalf("在途的行情写事务应提交成功: %v", err)
	}
	first := <-closed
	if first != nil {
		t.Fatalf("Close: %v", first)
	}
	if again := s.Close(); again != first {
		t.Errorf("重复 Close 结果不同: %v != %v", again, first)
	}
	if err := m.WithWriteTx(ctx, func(*WriteTx) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Errorf("关闭后行情库写入 err = %v，期望 ErrClosed", err)
	}

	reopened := openStoreAt(t, dir, options{migrations: schema}) // 能打开即证明锁已释放
	if got := countRows(t, openMarketOn(t, reopened, schema).DB(), "t"); got != 1 {
		t.Errorf("重开后行情库应有 1 行，实际 %d", got)
	}
}

func TestBuiltinMarketMigrationsOpenCleanly(t *testing.T) {
	dir := sandboxDir(t)
	s, err := Open(context.Background(), dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	m, err := s.OpenMarket(context.Background())
	if err != nil {
		t.Fatalf("OpenMarket: %v", err)
	}
	if !tableExists(t, m.DB(), "schema_migrations") {
		t.Error("迁移器应在行情库创建 schema_migrations")
	}
	// 行情库不得套用主库的迁移集。先确认这些表在主库里确实存在，下面的“不存在”才有意义。
	for _, table := range []string{"audit_log", "config_kv", "sched_task", "halt_state"} {
		if !tableExists(t, s.DB(), table) {
			t.Fatalf("前提：主库应有表 %s", table)
		}
		if tableExists(t, m.DB(), table) {
			t.Errorf("行情库里不应有主库的表 %s", table)
		}
	}
	if _, err := loadMigrations(builtinMarketMigrations()); err != nil {
		t.Errorf("内嵌行情迁移集不合规: %v", err)
	}
}
