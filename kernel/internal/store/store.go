// Package store 是 DuoHelm 内核的本地持久化底座：数据目录、SQLite（WAL，纯 Go 驱动
// modernc.org/sqlite，禁止 CGO）、写事务入口 [Store.WithWriteTx] / [Market.WithWriteTx] 与自研的最小迁移器。
// 它不含任何业务表：审计、配置、调度等包各自带自己的迁移文件（编号见 migrations/README.md）。
//
// # 两个库文件
//
// 数据目录里有两个相互独立的 SQLite 文件：主库 duohelm.db（[Open] 打开，配置、审计等）与行情库
// marketdata.db（[Store.OpenMarket] 打开，数据量大、写入频繁的行情数据）。两者有各自的读写连接池、
// 写事务信号量与迁移目录（migrations/ 与 marketmigrations/，编号互不相关），PRAGMA、连接数上限与
// 版本检查相同，共用同一把单实例锁。
//
// # 用法约定
//
//   - [Store.DB] / [Market.DB] 只用于读：它的每个连接都带 PRAGMA query_only=ON，写入会被 SQLite 拒绝。
//     任何写入都必须经 WithWriteTx；本包不提供普通的 WithTx（DEFERRED 事务里先读后写，
//     在 WAL 读快照上算出重复序号或升级写锁时返回 SQLITE_BUSY，正是要避免的问题）。
//   - 下游需要“在调用方事务里写”的接口一律以 *[WriteTx] 为参数，而不是裸 *sql.Tx。
//   - 两个库的写事务各自独立，没有跨库原子性。不得在一个库的写事务里再开另一个库的写事务
//     （相反的嵌套顺序会死锁），也不得在任一库的写事务里调用 [Store.Close] 或 [Store.OpenMarket]。
//   - 加锁顺序固定为：Store 的互斥锁（只用于打开行情库与关闭）→ 单个库的关闭锁 → 该库的写信号量。
//
// # 实现选择
//
//   - 每个连接都设置 journal_mode=WAL、foreign_keys=ON、busy_timeout=5000、synchronous=FULL
//     （审计与交易数据优先持久性）：经 DSN 的 _pragma 参数实现，连接池里每个新连接都会重新执行；
//     [Open] 还会在写连接上读回这四项并核对，读不回或不一致即打开失败（未知不等于成功）。
//   - 写入走独立的写连接池（最多 1 个连接），读走另一个池（只读、可多连接），WAL 下读写互不阻塞。
//     写事务在进程内经信号量串行（可随 ctx 取消地等待），并在开始时显式执行 BEGIN IMMEDIATE 取得
//     SQLite 写锁；事务不用 database/sql 的 Tx，而是固定一个 *sql.Conn 手动 BEGIN / COMMIT / ROLLBACK，
//     这样 COMMIT 或 ROLLBACK 失败时能把连接整个丢弃，不会把还开着事务的连接放回池里。
//
// # 已知限制
//
//   - Windows 上 os.Chmod 与 umask 不设置 NTFS DACL，改用 DACL 表达“仅本人可访问”：新建数据目录时一步设置受保护的
//     私有 DACL（当前用户与 SYSTEM 完全控制，子对象继承），已存在的目录只校验实际生效的 DACL（只允许当前用户、SYSTEM 与
//     Administrators，且不是符号链接 / 目录联接），过宽返回 [ErrDataDir]，不自动修改；判定口径见 internal/winacl 的包注释。
//     因此 Windows 上预先存在、继承了其他账户 ACE 的数据目录会被拒绝，需按错误信息里的 icacls 指引收紧。
//   - 数据目录路径不得含 '?'（驱动按第一个 '?' 切分 DSN）。
//
// # 单实例锁
//
// [Open] 在数据目录校验通过后、打开数据库之前，在 <数据目录>/duohelm.lock 上取排他、非阻塞的操作系统文件锁
// （POSIX 用 flock，Windows 用 LockFileEx），[Store.Close] 在行情库与主库都关闭之后释放。取不到锁立即返回 [ErrLocked]，
// 不等待；同一进程里第二次 Open 同一目录同样被拒。进程退出（含被强杀）时锁由操作系统自动释放，
// 锁文件本身保留在目录里，不参与“是否被占用”的判断。取锁遇到的其他错误（如文件系统不支持文件锁）
// 表示状态未知，原样报错，不会退化为“不加锁继续打开”。
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // 注册 "sqlite" 驱动；全仓只有本包可以导入它。
)

// DBFileName 是主库文件在数据目录下的固定文件名。
const DBFileName = "duohelm.db"

// readMaxConns 是读连接池的连接数上限，避免高并发读取时无限打开文件句柄。
const readMaxConns = 8

var (
	// ErrClosed 表示 [Store] 已经 [Store.Close]。
	ErrClosed = errors.New("store: 已关闭")
	// ErrDataDir 表示数据目录不安全或无法使用（相对路径、符号链接、权限过宽、属主不符等）。
	ErrDataDir = errors.New("store: 数据目录不可用")
)

// Store 是已打开并完成迁移的主库，并持有数据目录的单实例锁与（可选的）行情库。方法可被多个 goroutine 并发调用。
type Store struct {
	*database // 主库 <dataDir>/duohelm.db

	// lock 是数据目录的单实例锁：Open 成功起持有，Close 在全部库都关闭之后才释放。
	lock *dirLock
	// dataDir 与 opt（已补默认值）供 OpenMarket 用同一套参数打开行情库。
	dataDir string
	opt     options

	// mu 串行化 OpenMarket 与 Close，防止关闭过程中又打开行情库；读写路径（DB、WithWriteTx）不取它。
	mu       sync.Mutex
	market   *Market // mu 保护
	done     bool    // mu 保护：Close 已执行完
	closeErr error   // mu 保护：Close 的结果
}

// database 是一个已打开并完成迁移的 SQLite 文件：主库与行情库各一个。
type database struct {
	rdb *sql.DB // 只读池
	wdb *sql.DB // 写连接池（默认 1 个连接）
	sem chan struct{}

	closeMu sync.Mutex
	closed  atomic.Bool
	closeEr error
}

// options 只供测试注入：默认值即生产行为。
type options struct {
	migrations  fs.FS            // 默认内嵌的 migrations 目录
	writerConns int              // 写池连接数，默认 1
	busyTimeout int              // 毫秒，默认 5000；<0 表示 0
	now         func() time.Time // 记录 applied_at_ns，默认 time.Now
	getuid      func() int       // 数据目录属主校验用，默认当前 uid
}

func (o options) withDefaults() options {
	if o.migrations == nil {
		o.migrations = builtinMigrations()
	}
	if o.writerConns <= 0 {
		o.writerConns = 1
	}
	if o.busyTimeout == 0 {
		o.busyTimeout = 5000
	} else if o.busyTimeout < 0 {
		o.busyTimeout = 0
	}
	if o.now == nil {
		o.now = time.Now
	}
	if o.getuid == nil {
		o.getuid = currentUID
	}
	return o
}

// Open 初始化数据目录（不存在则创建；POSIX 上权限必须是 0700、Windows 上 DACL 必须仅本人可访问，更宽即报错，不自动修改），
// 打开 <dataDir>/duohelm.db 并按版本顺序应用全部未应用的迁移。dataDir 必须是绝对路径。
// 同一数据目录同一时刻只允许一个 Store：取不到单实例锁返回 [ErrLocked]（见包文档“单实例锁”）。
// 失败时已打开的句柄与锁都会释放。
func Open(ctx context.Context, dataDir string) (*Store, error) {
	return open(ctx, dataDir, options{})
}

func open(ctx context.Context, dataDir string, opt options) (*Store, error) {
	opt = opt.withDefaults()
	if err := prepareDataDir(dataDir, opt.getuid()); err != nil {
		return nil, err
	}
	// 必须先拿到单实例锁，再碰数据库文件：另一个进程持有时，本进程不得创建 -wal / -shm 或执行迁移。
	lock, err := acquireDirLock(filepath.Clean(dataDir))
	if err != nil {
		return nil, err
	}
	db, err := openDatabase(ctx, filepath.Join(dataDir, DBFileName), opt.migrations, opt)
	if err != nil {
		return nil, errors.Join(err, lock.release())
	}
	return &Store{database: db, lock: lock, dataDir: dataDir, opt: opt}, nil
}

// openDatabase 打开 dbPath 处的库：建两个连接池 → 核对 PRAGMA → 应用 migrations → 检查读连接。
// 任一步失败都关闭自己已打开的句柄。opt 必须已补默认值；迁移集只取参数 migrations，不取 opt.migrations。
// 它不校验数据目录、不取锁：调用方必须已持有单实例锁。
func openDatabase(ctx context.Context, dbPath string, migrations fs.FS, opt options) (*database, error) {
	wdb, err := sql.Open("sqlite", dsn(dbPath, opt, false))
	if err != nil {
		return nil, fmt.Errorf("store: 打开写连接池: %w", err)
	}
	wdb.SetMaxOpenConns(opt.writerConns)
	rdb, err := sql.Open("sqlite", dsn(dbPath, opt, true))
	if err != nil {
		return nil, errors.Join(fmt.Errorf("store: 打开读连接池: %w", err), wdb.Close())
	}
	rdb.SetMaxOpenConns(readMaxConns)

	d := &database{rdb: rdb, wdb: wdb, sem: make(chan struct{}, 1)}
	fail := func(err error) (*database, error) {
		return nil, errors.Join(err, d.close())
	}
	if err := d.verifyPragmas(ctx, opt.busyTimeout); err != nil {
		return fail(err)
	}
	if err := d.migrate(ctx, migrations, opt.now); err != nil {
		return fail(err)
	}
	if err := rdb.PingContext(ctx); err != nil {
		return fail(fmt.Errorf("store: 打开读连接: %w", err))
	}
	return d, nil
}

// dsn 为每个连接生成相同的 PRAGMA 设置。驱动在每个新连接上按 busy_timeout 优先、其余按字典序执行 _pragma。
func dsn(dbPath string, opt options, readOnly bool) string {
	q := url.Values{}
	q.Add("_pragma", fmt.Sprintf("busy_timeout(%d)", opt.busyTimeout))
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "synchronous(FULL)")
	if readOnly {
		q.Add("_pragma", "query_only(1)")
	}
	return dbPath + "?" + q.Encode()
}

// DB 返回主库的只读连接池。任何写入都必须经 [Store.WithWriteTx]；对它写入会因 query_only 被拒绝。
func (s *Store) DB() *sql.DB { return s.rdb }

// Close 依次关闭行情库（若已打开）、主库，再释放单实例锁，可重复调用（返回同一结果）。
// 它会等待两个库正在执行的写事务结束（不得在任一库 WithWriteTx 的 fn 里调用）。
// 某一步出错不跳过后面的步骤，错误合并返回。
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.done {
		return s.closeErr
	}
	var marketErr error
	if s.market != nil {
		if err := s.market.close(); err != nil {
			marketErr = fmt.Errorf("store: 关闭行情库 %s: %w", MarketDBFileName, err)
		}
	}
	mainErr := s.close() // 嵌入的主库句柄
	// 先关数据库再放锁：锁释放之后另一个进程才可能开始使用这些数据库文件。
	s.closeErr = errors.Join(marketErr, mainErr, s.lock.release())
	s.done = true
	return s.closeErr
}

// close 等在途写事务结束后关闭两个连接池，可重复调用。
func (d *database) close() error {
	d.closeMu.Lock()
	defer d.closeMu.Unlock()
	if d.closed.Load() {
		return d.closeEr
	}
	d.sem <- struct{}{} // 等在途写事务结束，并阻止之后的写事务（它们会在拿到信号量后看到 closed）
	defer func() { <-d.sem }()
	d.closed.Store(true)
	d.closeEr = errors.Join(d.wdb.Close(), d.rdb.Close())
	return d.closeEr
}

// verifyPragmas 在写连接上读回四项 PRAGMA 并与期望核对（synchronous=FULL 读回 2）。
func (d *database) verifyPragmas(ctx context.Context, busyTimeout int) error {
	want := []struct{ name, val string }{
		{"journal_mode", "wal"},
		{"foreign_keys", "1"},
		{"busy_timeout", strconv.Itoa(busyTimeout)},
		{"synchronous", "2"},
	}
	return d.withWriteTx(ctx, func(tx *WriteTx) error {
		for _, p := range want {
			var got string
			if err := tx.QueryRowContext(ctx, "PRAGMA "+p.name).Scan(&got); err != nil {
				return fmt.Errorf("store: 读回 PRAGMA %s: %w", p.name, err)
			}
			if !strings.EqualFold(got, p.val) {
				return fmt.Errorf("store: PRAGMA %s 读回 %q，期望 %q", p.name, got, p.val)
			}
		}
		return nil
	})
}
