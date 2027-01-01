package store

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// 整目录嵌入（而不是 migrations/*.sql：目录里没有匹配文件时 go:embed 会编译失败）。
// 以 . 或 _ 开头的文件不会被嵌入；迁移器只会加载其中的 NNNN_<名称>.sql，README.md 等被忽略。
//
//go:embed migrations
var embeddedMigrations embed.FS

// 行情库 marketdata.db 的迁移目录：编号与主库互不相关。
//
//go:embed marketmigrations
var embeddedMarketMigrations embed.FS

var (
	// ErrInvalidMigration 表示迁移集本身不合规（文件名不合规、版本重复、内容为空等）。
	ErrInvalidMigration = errors.New("store: 迁移集不合规")
	// ErrSchemaTooNew 表示数据库里存在本二进制不认识的更高版本（被更新版本的内核迁移过）；Fail-Closed，不做降级。
	ErrSchemaTooNew = errors.New("store: 数据库版本高于本程序已知的迁移")
	// ErrMigrationConflict 表示数据库已应用的迁移与本程序的迁移集不一致（未知的较低版本，或同版本名称不同）。
	ErrMigrationConflict = errors.New("store: 数据库已应用的迁移与本程序不一致")
)

// 版本 0001–9999；名称只允许小写字母、数字与下划线。
var migrationNameRe = regexp.MustCompile(`^([0-9]{4})_([a-z0-9_]+)\.sql$`)

type migration struct {
	version int
	name    string
	sql     string
}

func (m migration) String() string { return fmt.Sprintf("%04d_%s", m.version, m.name) }

func builtinMigrations() fs.FS { return subDir(embeddedMigrations, "migrations") }

func builtinMarketMigrations() fs.FS { return subDir(embeddedMarketMigrations, "marketmigrations") }

func subDir(fsys fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic(err) // 嵌入目录由编译器保证存在
	}
	return sub
}

// loadMigrations 读取迁移集：只处理扩展名为 .sql（不区分大小写）的条目，其余忽略；
// 但凡是 .sql 条目，文件名必须严格匹配 NNNN_<名称>.sql、不得是目录、版本不得重复且不得为 0000、内容不得为空，
// 否则一律报错（不会因为拼错扩展名大小写之类被静默忽略）。结果按版本升序，版本不要求连续。
func loadMigrations(fsys fs.FS) ([]migration, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("%w: 读取迁移目录: %w", ErrInvalidMigration, err)
	}
	var out []migration
	seen := map[int]string{}
	for _, e := range entries {
		name := e.Name()
		if !strings.EqualFold(path.Ext(name), ".sql") {
			continue
		}
		m := migrationNameRe.FindStringSubmatch(name)
		if m == nil || e.IsDir() {
			return nil, fmt.Errorf("%w: %q 不符合 NNNN_<名称>.sql（四位数字、小写字母数字下划线、普通文件）", ErrInvalidMigration, name)
		}
		version, _ := strconv.Atoi(m[1])
		if version == 0 {
			return nil, fmt.Errorf("%w: %q 的版本号不能是 0000", ErrInvalidMigration, name)
		}
		if prev, dup := seen[version]; dup {
			return nil, fmt.Errorf("%w: 版本 %04d 重复（%s 与 %s）", ErrInvalidMigration, version, prev, name)
		}
		seen[version] = name
		body, err := fs.ReadFile(fsys, name)
		if err != nil {
			return nil, fmt.Errorf("%w: 读取 %s: %w", ErrInvalidMigration, name, err)
		}
		if strings.TrimSpace(string(body)) == "" {
			return nil, fmt.Errorf("%w: %s 内容为空", ErrInvalidMigration, name)
		}
		out = append(out, migration{version: version, name: m[2], sql: string(body)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].version < out[j].version })
	return out, nil
}

// migrate 应用全部未应用的迁移：先在一个写事务里创建 schema_migrations 并读出已应用版本，
// 做完一致性校验（高版本 / 未知版本 / 名称不符一律拒绝，此时尚未应用任何迁移），
// 再按版本升序逐个应用，每个迁移一个写事务；失败即回滚该迁移并返回，不继续后续迁移。
// 低于已应用最高版本但尚未应用的迁移（编号预先分配、合入顺序不一定递增）同样会被应用。
func (d *database) migrate(ctx context.Context, fsys fs.FS, now func() time.Time) error {
	migs, err := loadMigrations(fsys)
	if err != nil {
		return err
	}
	known := make(map[int]migration, len(migs))
	for _, m := range migs {
		known[m.version] = m
	}

	var applied map[int]string
	err = d.withWriteTx(ctx, func(tx *WriteTx) error {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	name TEXT NOT NULL,
	applied_at_ns INTEGER NOT NULL
)`); err != nil {
			return fmt.Errorf("创建 schema_migrations: %w", err)
		}
		var err error
		applied, err = readApplied(ctx, tx)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: 读取迁移状态: %w", err)
	}

	maxKnown := 0
	if len(migs) > 0 {
		maxKnown = migs[len(migs)-1].version
	}
	versions := make([]int, 0, len(applied))
	for v := range applied {
		versions = append(versions, v)
	}
	sort.Ints(versions)
	for _, v := range versions {
		m, ok := known[v]
		switch {
		case !ok && v > maxKnown:
			return fmt.Errorf("%w: 数据库已应用版本 %04d_%s，本程序最高只认识 %04d；拒绝打开（不做降级），请使用更新版本的 duohelm", ErrSchemaTooNew, v, applied[v], maxKnown)
		case !ok:
			return fmt.Errorf("%w: 数据库已应用版本 %04d_%s，本程序的迁移集里没有它", ErrMigrationConflict, v, applied[v])
		case m.name != applied[v]:
			return fmt.Errorf("%w: 版本 %04d 在数据库里叫 %q，本程序里叫 %q（已合入的迁移禁止修改或改名）", ErrMigrationConflict, v, applied[v], m.name)
		}
	}

	for _, m := range migs {
		if _, done := applied[m.version]; done {
			continue
		}
		err := d.withWriteTx(ctx, func(tx *WriteTx) error {
			if _, err := tx.ExecContext(ctx, m.sql); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at_ns) VALUES (?, ?, ?)`,
				m.version, m.name, now().UnixNano())
			return err
		})
		if err != nil {
			return fmt.Errorf("store: 应用迁移 %s 失败（该迁移已回滚）: %w", m, err)
		}
	}
	return nil
}

func readApplied(ctx context.Context, tx *WriteTx) (map[int]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT version, name FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	applied := map[int]string{}
	for rows.Next() {
		var v int
		var name string
		if err := rows.Scan(&v, &name); err != nil {
			return nil, err
		}
		applied[v] = name
	}
	return applied, rows.Err()
}
