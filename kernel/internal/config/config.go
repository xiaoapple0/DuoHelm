// Package config 是 DuoHelm 内核的配置存储：SQLite 里的 config_kv 表（迁移 0020_config.sql），
// 按命名空间（namespace）与键（key）保存 JSON 值，每次变更与一条审计记录在同一个写事务里提交（M2.5）。
//
// # 严禁存放密钥
//
// 配置存储不是密钥库：值以明文保存在 duohelm.db 里，也会出现在备份与数据库文件拷贝中。
// 密钥、口令、令牌、私钥等敏感值一律走 secrets（M2.6），不得写入这里。
// 审计记录只含值的 SHA-256 摘要而不含原值，是为了让误存进来的敏感配置至少不会再被复制进审计日志，
// 这是兜底而不是许可；本包无法也不尝试识别值是否敏感。
//
// # 命名约定
//
//   - namespace：字面量 "kernel"，或经 [manifest.ValidatePluginID] 校验的插件 id。"kernel" 不满足插件 id 的格式
//     （至少两段），所以两类命名空间不会冲突。
//   - key：经 [manifest.ValidateIdentifier] 校验（与清单 permissions.config 的单项口径一致）。
//     本包不复制这两处格式的正则，格式以 manifest 为唯一真相源。
//   - value：必须是合法 JSON（[encoding/json.Valid]，不接受空串），不超过 [MaxValueBytes]（64 KiB）。
//     按调用方给出的原始字节原样保存与返回，不重新格式化；"null" 与标量也是合法值。
//
// # 接口与错误
//
// [Store.Get] 读不到返回 [ErrNotFound]；[Store.Delete] 删除不存在的键同样返回 [ErrNotFound]
// （没有发生任何变更，所以也不写审计）；参数不合规返回满足 errors.Is(err, [ErrInvalid]) 的错误，没有发生任何读写。
// [Store.List] 返回命名空间下的全部条目，按 key 的字节序排序；没有条目时返回空切片。
// 读取失败一律是错误，绝不当作“不存在”或“空”。
//
// # 同事务审计
//
// [Store.Set] 与 [Store.Delete] 在同一个 store.WithWriteTx 里：读取旧值 → 写 config_kv → 调用 audit.AppendTx，
// 任一步失败（含审计失败）整个事务回滚，配置与审计都不落库。审计记录 action 固定为 "config.change"，
// payload 只含：
//
//	namespace, key, op ("set" | "delete"), old_sha256, new_sha256
//
// 两个摘要是值原始字节的 SHA-256 小写十六进制；没有旧值（首次 Set）时 old_sha256 为 null，delete 时 new_sha256 为 null。
// 对相同的值再次 Set 同样写审计（op 仍为 set，两个摘要相同），updated_at_ns 也会更新。
// actor 由调用方传入，按审计日志的字段约定校验（如 kernel、plugin:<插件 id>）；非法 actor 会使整个操作失败且不落库。
//
// # 并发与时间
//
// 写入只经 [store.Store.WithWriteTx]（进程内串行 + 开始即取写锁），本包不另设锁；读取走只读池。
// updated_at_ns 经可注入的 [audit.Clock] 在写事务内读取（nil 时使用 [audit.SystemClock]），本包不直接读系统时间。
//
// # 已知限制
//
//   - 本包不识别敏感值，也不限制 key 的数量；单个值 ≤ 64 KiB。
//   - 值里的 JSON 只做语法校验，不校验语义，也不做模式（schema）检查。
//   - 本包不依赖 secrets、scheduler、eventbus 与插件运行时层。
package config

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// KernelNamespace 是内核自己的配置命名空间。
	KernelNamespace = "kernel"
	// MaxValueBytes 是单个配置值的字节数上限（64 KiB）。
	MaxValueBytes = 64 << 10
	// AuditAction 是配置变更写入审计日志的 action。
	AuditAction = "config.change"
)

var (
	// ErrNotFound 表示 Get / Delete 的目标键不存在。
	ErrNotFound = errors.New("config: 配置项不存在")
	// ErrInvalid 表示 namespace、key 或 value 不合规；没有发生任何读写。
	ErrInvalid = errors.New("config: 非法的配置参数")
)

// Item 是 [Store.List] 返回的一个配置项。
type Item struct {
	Key         string
	Value       json.RawMessage
	UpdatedAtNs int64
}

// Store 是配置存储句柄。零值不可用，用 [New] 构造；可被多个 goroutine 并发使用。
type Store struct {
	st    *store.Store
	log   *audit.Log
	clock audit.Clock
}

// New 构造绑定到 st 与审计日志 log 的 Store。clock 为 nil 时使用 [audit.SystemClock]；
// st 或 log 为 nil 属编程错误，panic。表由 store 的迁移 0020_config.sql 创建，st 必须由 [store.Open] 打开，
// log 必须绑定到同一个 st（审计与配置才在同一个事务里提交）。
func New(st *store.Store, log *audit.Log, clock audit.Clock) *Store {
	if st == nil {
		panic("config: New 的 store 不能为空")
	}
	if log == nil {
		panic("config: New 的 audit.Log 不能为空")
	}
	if clock == nil {
		clock = audit.SystemClock
	}
	return &Store{st: st, log: log, clock: clock}
}

func validateNamespace(ns string) error {
	if ns == KernelNamespace {
		return nil
	}
	if err := manifest.ValidatePluginID(ns); err != nil {
		return fmt.Errorf("%w: namespace 须为 %q 或合法插件 id: %v", ErrInvalid, KernelNamespace, err)
	}
	return nil
}

func validateKey(key string) error {
	if err := manifest.ValidateIdentifier(key); err != nil {
		return fmt.Errorf("%w: key: %v", ErrInvalid, err)
	}
	return nil
}

// validateValue 的错误文案不回显值本身（值可能是误存的敏感配置）。
func validateValue(v json.RawMessage) error {
	if len(v) > MaxValueBytes {
		return fmt.Errorf("%w: value %d 字节，超过上限 %d", ErrInvalid, len(v), MaxValueBytes)
	}
	if !json.Valid(v) {
		return fmt.Errorf("%w: value 不是合法 JSON", ErrInvalid)
	}
	return nil
}

// Get 返回 namespace / key 对应的 JSON 值；不存在返回 [ErrNotFound]。
func (s *Store) Get(ctx context.Context, namespace, key string) (json.RawMessage, error) {
	if err := validateNamespace(namespace); err != nil {
		return nil, err
	}
	if err := validateKey(key); err != nil {
		return nil, err
	}
	var v []byte
	err := s.st.DB().QueryRowContext(ctx,
		`SELECT value FROM config_kv WHERE namespace = ? AND key = ?`, namespace, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("config: 读取: %w", err)
	}
	return json.RawMessage(v), nil
}

// List 返回命名空间下的全部配置项，按 key 的字节序排序；没有条目时返回空切片。
func (s *Store) List(ctx context.Context, namespace string) ([]Item, error) {
	if err := validateNamespace(namespace); err != nil {
		return nil, err
	}
	rows, err := s.st.DB().QueryContext(ctx,
		`SELECT key, value, updated_at_ns FROM config_kv WHERE namespace = ? ORDER BY key`, namespace)
	if err != nil {
		return nil, fmt.Errorf("config: 列出: %w", err)
	}
	defer func() { _ = rows.Close() }()
	items := []Item{}
	for rows.Next() {
		var it Item
		var v []byte
		if err := rows.Scan(&it.Key, &v, &it.UpdatedAtNs); err != nil {
			return nil, fmt.Errorf("config: 读取行: %w", err)
		}
		it.Value = json.RawMessage(v)
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("config: 列出: %w", err)
	}
	return items, nil
}

// Set 写入（新建或覆盖）一个配置项，并在同一个写事务里追加一条 config.change 审计；
// 任一步失败两者都不落库。actor 按审计日志的字段约定校验。
func (s *Store) Set(ctx context.Context, actor, namespace, key string, value json.RawMessage) error {
	if err := validateNamespace(namespace); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	if err := validateValue(value); err != nil {
		return err
	}
	newSum := sha256Hex(value)
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		old, found, err := readOld(ctx, tx, namespace, key)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO config_kv (namespace, key, value, updated_at_ns) VALUES (?, ?, ?, ?)
			 ON CONFLICT (namespace, key) DO UPDATE SET value = excluded.value, updated_at_ns = excluded.updated_at_ns`,
			namespace, key, []byte(value), s.clock.Now().UnixNano()); err != nil {
			return fmt.Errorf("config: 写入: %w", err)
		}
		return s.appendAudit(ctx, tx, actor, namespace, key, "set", optionalSum(old, found), newSum)
	})
}

// Delete 删除一个配置项，并在同一个写事务里追加一条 config.change 审计；目标不存在返回 [ErrNotFound]
// （没有变更，不写审计）。任一步失败两者都不落库。
func (s *Store) Delete(ctx context.Context, actor, namespace, key string) error {
	if err := validateNamespace(namespace); err != nil {
		return err
	}
	if err := validateKey(key); err != nil {
		return err
	}
	return s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		old, found, err := readOld(ctx, tx, namespace, key)
		if err != nil {
			return err
		}
		if !found {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM config_kv WHERE namespace = ? AND key = ?`, namespace, key); err != nil {
			return fmt.Errorf("config: 删除: %w", err)
		}
		return s.appendAudit(ctx, tx, actor, namespace, key, "delete", optionalSum(old, found), nil)
	})
}

// readOld 在写事务内读取当前值（写事务已持有写锁，读到的就是将被覆盖的值）。
func readOld(ctx context.Context, tx *store.WriteTx, namespace, key string) (old []byte, found bool, err error) {
	err = tx.QueryRowContext(ctx,
		`SELECT value FROM config_kv WHERE namespace = ? AND key = ?`, namespace, key).Scan(&old)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("config: 读取旧值: %w", err)
	}
	return old, true, nil
}

// appendAudit 追加 config.change 审计；oldSum / newSum 为 nil 时写 null（没有旧值 / 已删除）。
func (s *Store) appendAudit(ctx context.Context, tx *store.WriteTx, actor, namespace, key, op string, oldSum, newSum any) error {
	if _, err := s.log.AppendTx(ctx, tx, audit.Entry{
		Actor:  actor,
		Action: AuditAction,
		Payload: map[string]any{
			"namespace":  namespace,
			"key":        key,
			"op":         op,
			"old_sha256": oldSum,
			"new_sha256": newSum,
		},
	}); err != nil {
		return fmt.Errorf("config: 写审计: %w", err)
	}
	return nil
}

func optionalSum(v []byte, found bool) any {
	if !found {
		return nil
	}
	return sha256Hex(v)
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
