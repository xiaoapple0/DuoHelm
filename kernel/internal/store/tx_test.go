package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

func createItems(t *testing.T, s *Store) {
	t.Helper()
	execW(t, s, "CREATE TABLE items (id INTEGER PRIMARY KEY, n INTEGER NOT NULL UNIQUE)")
}

func TestWithWriteTxCommits(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	createItems(t, s)
	execW(t, s, "INSERT INTO items (n) VALUES (1)")
	if got := countRows(t, s.DB(), "items"); got != 1 {
		t.Errorf("提交后读池应看到 1 行，实际 %d", got)
	}
}

func TestWithWriteTxRollsBackOnError(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	createItems(t, s)
	ctx := context.Background()
	boom := errors.New("boom")
	err := s.WithWriteTx(ctx, func(tx *WriteTx) error {
		if _, err := tx.ExecContext(ctx, "INSERT INTO items (n) VALUES (1)"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v，期望原样返回 fn 的错误", err)
	}
	if got := countRows(t, s.DB(), "items"); got != 0 {
		t.Errorf("fn 出错后应回滚，实际有 %d 行", got)
	}
	execW(t, s, "INSERT INTO items (n) VALUES (2)") // 回滚后连接可继续使用
}

func TestWithWriteTxRollsBackOnPanicAndRepanics(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	createItems(t, s)
	ctx := context.Background()
	func() {
		defer func() {
			if r := recover(); r != "kaboom" {
				t.Errorf("recover = %v，期望原 panic 值继续向上抛", r)
			}
		}()
		_ = s.WithWriteTx(ctx, func(tx *WriteTx) error {
			if _, err := tx.ExecContext(ctx, "INSERT INTO items (n) VALUES (1)"); err != nil {
				t.Error(err)
			}
			panic("kaboom")
		})
		t.Error("panic 应向上抛，不应走到这里")
	}()
	if got := countRows(t, s.DB(), "items"); got != 0 {
		t.Errorf("panic 后应回滚，实际有 %d 行", got)
	}
	execW(t, s, "INSERT INTO items (n) VALUES (2)") // panic 之后锁与连接都已释放
}

func TestWriteTxIsUnusableAfterReturn(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	createItems(t, s)
	ctx := context.Background()
	var kept *WriteTx
	execW(t, s, "SELECT 1")
	if err := s.WithWriteTx(ctx, func(tx *WriteTx) error { kept = tx; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := kept.ExecContext(ctx, "INSERT INTO items (n) VALUES (9)"); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("fn 返回后继续写 err = %v，期望 sql.ErrConnDone", err)
	}
	if _, err := (&WriteTx{}).ExecContext(ctx, "SELECT 1"); err == nil {
		t.Error("零值 WriteTx 不应可用")
	}
	if got := countRows(t, s.DB(), "items"); got != 0 {
		t.Errorf("事务外的写入不应落库，实际 %d 行", got)
	}
}

// 事务在开始时就取得写锁：fn 还没做任何事时，另一个连接已不能取得写锁。
// 若用 DEFERRED 的 BEGIN，这里的探测会成功，测试失败。
func TestWriteTxTakesWriteLockAtBegin(t *testing.T) {
	s, dir := openStore(t, options{migrations: emptyMigrations()})
	other := rawDB(t, dir, 0)
	ctx := context.Background()
	err := s.WithWriteTx(ctx, func(*WriteTx) error {
		c, err := other.Conn(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err == nil {
			_, _ = c.ExecContext(ctx, "ROLLBACK")
			return errors.New("fn 尚未写入时另一个连接就能取得写锁：事务不是 BEGIN IMMEDIATE")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// 进程内互斥：写池有多个连接、busy_timeout=0 时，没有互斥的并发写会直接得到 SQLITE_BUSY。
// 持有者在 fn 里等待，第二个调用者带截止时间：有互斥时它只会因 ctx 超时返回，没有互斥时它会立刻得到 BUSY。
func TestWriteTxsAreSerializedInProcess(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations(), writerConns: 4, busyTimeout: -1})
	holding, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	var holderErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		holderErr = s.WithWriteTx(context.Background(), func(*WriteTx) error {
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	err := s.WithWriteTx(ctx, func(*WriteTx) error { return errors.New("持有者未结束时第二个写事务不应进入 fn") })
	close(release)
	wg.Wait()
	if holderErr != nil {
		t.Fatalf("持有者: %v", holderErr)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("第二个写事务应在等待互斥时因 ctx 超时返回，实际: %v", err)
	}
	// 等待者超时返回后互斥与连接不应泄漏。
	execW(t, s, "SELECT 1")
}

// 多 goroutine 并发写（每个事务先读最大值再插入下一行）并发读：无 SQLITE_BUSY、无重复值。
func TestConcurrentWriteTxsAndReadersNoBusyNoDuplicates(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	createItems(t, s)
	ctx := context.Background()
	const writers, perWriter, readers = 8, 25, 4

	stop := make(chan struct{})
	var rwg, wwg sync.WaitGroup
	errCh := make(chan error, writers+readers)
	for range readers {
		rwg.Add(1)
		go func() {
			defer rwg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				var n int
				if err := s.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM items").Scan(&n); err != nil {
					errCh <- fmt.Errorf("并发读: %w", err)
					return
				}
			}
		}()
	}
	for range writers {
		wwg.Add(1)
		go func() {
			defer wwg.Done()
			for range perWriter {
				err := s.WithWriteTx(ctx, func(tx *WriteTx) error {
					var max int
					if err := tx.QueryRowContext(ctx, "SELECT COALESCE(MAX(n), 0) FROM items").Scan(&max); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, "INSERT INTO items (n) VALUES (?)", max+1)
					return err
				})
				if err != nil {
					errCh <- fmt.Errorf("并发写: %w", err)
					return
				}
			}
		}()
	}
	wwg.Wait()
	close(stop)
	rwg.Wait()
	close(errCh)
	for err := range errCh {
		t.Error(err)
	}

	var count, distinct, max int
	if err := s.DB().QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT n), MAX(n) FROM items").Scan(&count, &distinct, &max); err != nil {
		t.Fatal(err)
	}
	if want := writers * perWriter; count != want || distinct != want || max != want {
		t.Errorf("count=%d distinct=%d max=%d，期望都是 %d（无重复、无丢失）", count, distinct, max, want)
	}
}

func TestWithWriteTxHonorsContextWhileWaiting(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := s.WithWriteTx(ctx, func(*WriteTx) error { return errors.New("ctx 已取消，不应进入 fn") })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v，期望 context.Canceled", err)
	}
	execW(t, s, "SELECT 1")
}

func TestWithWriteTxRollsBackWhenContextEndsBeforeCommit(t *testing.T) {
	s, _ := openStore(t, options{migrations: emptyMigrations()})
	createItems(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	err := s.WithWriteTx(ctx, func(tx *WriteTx) error {
		if _, err := tx.ExecContext(context.Background(), "INSERT INTO items (n) VALUES (1)"); err != nil {
			return err
		}
		cancel() // fn 返回 nil 之后、提交之前 ctx 结束：宁可回滚也不提交
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v，期望 context.Canceled", err)
	}
	if got := countRows(t, s.DB(), "items"); got != 0 {
		t.Errorf("应回滚，实际有 %d 行", got)
	}
}
