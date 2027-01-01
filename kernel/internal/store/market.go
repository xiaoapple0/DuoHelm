package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
)

// MarketDBFileName 是行情库文件在数据目录下的固定文件名。
const MarketDBFileName = "marketdata.db"

var errMarketOpened = errors.New("行情库已经打开")

// Market 是已打开并完成迁移的行情库，只能由 [Store.OpenMarket] 得到，随 [Store.Close] 关闭。
// 它没有公开的关闭方法，避免出现单实例锁已释放而行情库还开着的情况。方法可被多个 goroutine 并发调用。
//
// 它与 [Store] 是两个类型：以 *Store 为参数的构造函数（审计、配置等）收不下行情库。
type Market struct {
	*database
}

// DB 返回行情库的只读连接池。任何写入都必须经 [Market.WithWriteTx]；对它写入会因 query_only 被拒绝。
func (m *Market) DB() *sql.DB { return m.rdb }

// WithWriteTx 是行情库唯一的写入口，契约与 [Store.WithWriteTx] 相同，写事务与主库互不阻塞。
//
// 两个库没有跨库原子性：fn 里不得开主库的写事务，也不得调用 [Store.Close] 或 [Store.OpenMarket]。
// 不得把这里得到的 [WriteTx] 传给 audit.AppendTx 等主库接口——类型相同，编译器挡不住，
// 运行时会因行情库没有对应的表而失败；需要审计时在行情事务结束后另开主库事务。
func (m *Market) WithWriteTx(ctx context.Context, fn func(*WriteTx) error) error {
	return m.withWriteTx(ctx, fn)
}

// OpenMarket 打开 <dataDir>/marketdata.db 并按版本顺序应用全部未应用的行情迁移（marketmigrations/）。
// 数据目录的校验与单实例锁由 [Open] 完成，这里不再取锁。每个 Store 只能成功打开一次。
//
// 失败时行情库已打开的句柄全部关闭，主库与单实例锁不受影响，解决原因后可以再次调用；
// 版本过高、迁移改名或缺失、文件损坏都只返回错误，不删除、不重建原文件。
// 错误都带 marketdata.db，且能用 errors.Is 识别 [ErrClosed]、[ErrSchemaTooNew]、[ErrMigrationConflict] 等哨兵。
//
// 不得在任一库 WithWriteTx 的 fn 里调用。
func (s *Store) OpenMarket(ctx context.Context) (*Market, error) {
	return s.openMarket(ctx, builtinMarketMigrations())
}

// openMarket 供测试注入行情库的迁移集；options.migrations 只属于主库，这里不使用。
func (s *Store) openMarket(ctx context.Context, migrations fs.FS) (*Market, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fail := func(err error) (*Market, error) {
		return nil, fmt.Errorf("store: 打开行情库 %s: %w", MarketDBFileName, err)
	}
	if s.done {
		return fail(ErrClosed)
	}
	if s.market != nil {
		return fail(errMarketOpened)
	}
	db, err := openDatabase(ctx, filepath.Join(s.dataDir, MarketDBFileName), migrations, s.opt)
	if err != nil {
		return fail(err)
	}
	s.market = &Market{database: db}
	return s.market, nil
}
