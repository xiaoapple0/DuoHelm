// Package runver 记录内核“上次运行的版本”，并在 daemon 启动时发现版本变化后补写 kernel.updated 审计（Issue #87 P8.2c）。
//
// # 为什么在 daemon 里写
//
// 更新由 CLI（duohelm update apply）发起，而 CLI 不持有数据库、不得导入 audit（archtest R1）。内核运行中时，CLI 经控制 API 的
// Shutdown 带上 update_to_version 与 artifact_sha256，由旧版本 daemon 写 kernel.shutdown 审计；内核没有运行时 CLI 没有任何审计可写。
// 两种情况下“更新确实发生了”都由新版本 daemon 在下次启动时凭版本变化确认：本包把上次启动的版本存进 kernel_run_version
// （迁移 0070_run_version.sql），启动时比较，不同就在同一个写事务里更新这一行并写一条 kernel.updated 审计，payload 为
// {from_version, to_version}。
//
// # 语义（Fail-Closed）
//
//   - 表里没有行：首次记录，写入当前版本，不写审计（没有“从哪个版本”可言）；
//   - 版本相同：什么也不写（重启不产生审计）；
//   - 版本不同（升级、降级与 dev 构建切换都算）：同一个写事务里更新并写 kernel.updated，审计失败则整个事务回滚，下次启动重试；
//   - 行不合法（类型不符、id 不是 1、版本为空或含控制字符 / 超长）：返回 [ErrCorrupt]，拒绝启动，绝不当作“没有记录”。
//
// # 已知边界
//
//   - 本包只确认“版本变了”，不确认“是 duohelm update 导致的”：手工替换二进制同样会写 kernel.updated；追溯请对照前一条 kernel.shutdown
//     审计里的 update_to_version 与 artifact_sha256；
//   - 由不记录版本的旧版本升级到第一个带本包的版本时，表里没有行，那一次升级不产生 kernel.updated（之后的升级都会）；
//   - 版本串取自 -ldflags 注入的 version 变量，由发布方保证它是真实版本；本包只校验长度与控制字符。
package runver

import (
	"context"
	"errors"
	"fmt"
	"unicode"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// ActionUpdated 是版本变化后写入审计的 action。
	ActionUpdated = "kernel.updated"
	// MaxVersionBytes 是版本串的字节数上限，与控制 API 的 update_to_version 同口径。
	MaxVersionBytes = 64
)

var (
	// ErrInvalidVersion 表示传入的版本串不合规；没有发生任何读写。
	ErrInvalidVersion = errors.New("runver: 版本串不合规")
	// ErrCorrupt 表示 kernel_run_version 里的行不合法：上次版本未知，拒绝当作“没有记录”（Fail-Closed）。
	ErrCorrupt = errors.New("runver: kernel_run_version 的行不合法")
)

// Result 描述一次 [Record] 做了什么。
type Result struct {
	// Previous 是上次记录的版本；首次记录时为空。
	Previous string
	// Recorded 为 true 表示这是首次记录（表里原先没有行），没有写审计。
	Recorded bool
	// Changed 为 true 表示版本与上次不同，已更新记录并写入 kernel.updated 审计。
	Changed bool
}

func validateVersion(v string) error {
	if v == "" || len(v) > MaxVersionBytes || !utf8.ValidString(v) {
		return fmt.Errorf("%w: 长度必须在 1..%d 字节之间且是合法 UTF-8", ErrInvalidVersion, MaxVersionBytes)
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: 含控制字符", ErrInvalidVersion)
		}
	}
	return nil
}

// Record 比较 version 与上次记录的版本并按包注释的语义更新。actor 是 kernel.updated 审计的操作者（daemon 传内核自己）。
// 全部读写在同一个写事务里，失败时记录与审计都不落库。
func Record(ctx context.Context, st *store.Store, log *audit.Log, actor, version string) (Result, error) {
	if st == nil || log == nil {
		return Result{}, errors.New("runver: Record 的 store 与 audit.Log 不能为空")
	}
	if err := validateVersion(version); err != nil {
		return Result{}, err
	}
	var res Result
	err := st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		res = Result{}
		prev, found, err := load(ctx, tx)
		if err != nil {
			return err
		}
		switch {
		case !found:
			res.Recorded = true
			if _, err := tx.ExecContext(ctx, `INSERT INTO kernel_run_version (id, version) VALUES (1, ?)`, version); err != nil {
				return fmt.Errorf("runver: 写入 kernel_run_version: %w", err)
			}
		case prev == version:
			res.Previous = prev
		default:
			res.Previous, res.Changed = prev, true
			if _, err := tx.ExecContext(ctx, `UPDATE kernel_run_version SET version = ? WHERE id = 1`, version); err != nil {
				return fmt.Errorf("runver: 更新 kernel_run_version: %w", err)
			}
			if _, err := log.AppendTx(ctx, tx, audit.Entry{
				Actor: actor, Action: ActionUpdated,
				Payload: map[string]any{"from_version": prev, "to_version": version},
			}); err != nil {
				return fmt.Errorf("runver: 写 %s 审计: %w", ActionUpdated, err)
			}
		}
		return nil
	})
	if err != nil {
		return Result{}, err
	}
	return res, nil
}

// load 在写事务里读出上次记录的版本。列类型在 SQLite 里是弱类型，所以按动态类型严格检查，而不是依赖 Scan 的宽松转换。
func load(ctx context.Context, tx *store.WriteTx) (version string, found bool, err error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, version FROM kernel_run_version`)
	if err != nil {
		return "", false, fmt.Errorf("runver: 读取 kernel_run_version: %w", err)
	}
	defer func() { _ = rows.Close() }()
	n := 0
	for rows.Next() {
		var id, v any
		if err := rows.Scan(&id, &v); err != nil {
			return "", false, fmt.Errorf("runver: 读取 kernel_run_version: %w", err)
		}
		n++
		i, ok1 := id.(int64)
		s, ok2 := v.(string)
		if !ok1 || !ok2 {
			return "", false, fmt.Errorf("%w: 列类型不符", ErrCorrupt)
		}
		if i != 1 {
			return "", false, fmt.Errorf("%w: id = %d，只允许 1", ErrCorrupt, i)
		}
		if err := validateVersion(s); err != nil {
			return "", false, fmt.Errorf("%w: %v", ErrCorrupt, err)
		}
		version = s
	}
	if err := rows.Err(); err != nil {
		return "", false, fmt.Errorf("runver: 读取 kernel_run_version: %w", err)
	}
	if n > 1 {
		return "", false, fmt.Errorf("%w: 有 %d 行，至多允许 1 行", ErrCorrupt, n)
	}
	return version, n == 1, nil
}
