package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
)

// errZeroWriteTx 表示使用了不是由 [Store.WithWriteTx] 构造的 [WriteTx]。
var errZeroWriteTx = errors.New("store: WriteTx 必须由 WithWriteTx 提供")

// WriteTx 是一个已取得 SQLite 写锁的事务。它只能由 [Store.WithWriteTx] 或 [Market.WithWriteTx] 构造（字段不导出），
// 且只在 fn 执行期间有效：fn 返回后连接已归还，再使用会得到 sql.ErrConnDone。
// fn 返回前必须关闭自己打开的 *sql.Rows。
type WriteTx struct {
	conn *sql.Conn
}

// ExecContext 在事务内执行写语句。
func (t *WriteTx) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	if t == nil || t.conn == nil {
		return nil, errZeroWriteTx
	}
	return t.conn.ExecContext(ctx, query, args...)
}

// QueryContext 在事务内查询（读到的是写事务自己的最新视图）。
func (t *WriteTx) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if t == nil || t.conn == nil {
		return nil, errZeroWriteTx
	}
	return t.conn.QueryContext(ctx, query, args...)
}

// QueryRowContext 在事务内查询单行。
func (t *WriteTx) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if t == nil || t.conn == nil {
		panic(errZeroWriteTx)
	}
	return t.conn.QueryRowContext(ctx, query, args...)
}

// WithWriteTx 是主库唯一的写入口：
//
//   - 同一 Store 的写事务在进程内串行（信号量，等待期间尊重 ctx 取消）；
//   - 事务在开始时就取得 SQLite 写锁（BEGIN IMMEDIATE），之后的读写都在写锁之下，
//     不会因“读后升级写锁”返回 SQLITE_BUSY，也不会在 WAL 读快照上算出重复的序号；
//   - fn 返回 nil 才提交；fn 返回错误或 panic 都回滚（panic 回滚后继续向上抛）。
//
// 不可重入：在 fn 里再调用 WithWriteTx 会等待自己（ctx 取消时才返回），调用 [Store.Close] 会一直死锁。
// fn 里也不得开行情库的写事务或调用 [Store.OpenMarket]（见包文档“用法约定”）。
func (s *Store) WithWriteTx(ctx context.Context, fn func(*WriteTx) error) error {
	return s.withWriteTx(ctx, fn)
}

// withWriteTx 是两个库共用的写事务实现，契约见 [Store.WithWriteTx]。
func (d *database) withWriteTx(ctx context.Context, fn func(*WriteTx) error) (err error) {
	if fn == nil {
		return errors.New("store: WithWriteTx 的 fn 不能为空")
	}
	select {
	case d.sem <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("store: 等待写事务: %w", ctx.Err())
	}
	defer func() { <-d.sem }()
	if d.closed.Load() {
		return ErrClosed
	}

	conn, err := d.wdb.Conn(ctx)
	if err != nil {
		return fmt.Errorf("store: 取得写连接: %w", err)
	}
	// 之后连接都经 finish 归还：必须保证它不带着未结束的事务回到池里。
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		discard(conn) // 不确定事务是否已开始（如 ctx 在执行中被取消），连接整个丢弃
		return fmt.Errorf("store: 开始写事务: %w", err)
	}

	committed := false
	defer func() {
		if !committed {
			// fn 出错、panic 或 COMMIT 失败：回滚。回滚不受 ctx 取消影响；panic 路径吞掉回滚错误，原 panic 继续向上抛。
			if rbErr := rollback(context.WithoutCancel(ctx), conn); rbErr != nil && err != nil {
				err = errors.Join(err, rbErr)
			}
		}
		_ = conn.Close() // 归还连接；回滚失败时 rollback 已把它标记为坏连接
	}()

	if err = fn(&WriteTx{conn: conn}); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return fmt.Errorf("store: 提交前 ctx 已结束，事务回滚: %w", err)
	}
	// 提交一旦开始就不能被 ctx 取消打断，否则无法判断 COMMIT 是否已生效。
	if _, err = conn.ExecContext(context.WithoutCancel(ctx), "COMMIT"); err != nil {
		return fmt.Errorf("store: 提交写事务: %w", err)
	}
	committed = true
	return nil
}

// rollback 回滚事务；回滚失败（连接状态未知）时把连接标记为坏连接，database/sql 会丢弃它，
// 不会让还开着事务的连接回到池里。
func rollback(ctx context.Context, conn *sql.Conn) error {
	if _, err := conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		discard(conn)
		return fmt.Errorf("store: 回滚写事务: %w", err)
	}
	return nil
}

// discard 让 database/sql 关闭并丢弃这个连接而不是放回池里。
func discard(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}
