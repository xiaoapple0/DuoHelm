// Package audit 是 DuoHelm 内核的只追加审计日志：SQLite 里的 audit_log 表，每条记录带上一条的哈希，
// 构成哈希链。本包负责表结构约定、字段校验、payload 脱敏、哈希定义、追加写入（M2.4a），
// 以及链校验 [Log.Verify] 与链尾锚点 [Log.Head]（M2.4b）。
//
// # 字段约定
//
//   - actor：非空、不超过 256 字节、合法 UTF-8 且不含控制字符，如 kernel、user、plugin:<插件 id>。
//   - action：点分小写标识（每段以小写 ASCII 字母开头，其后只含小写字母、数字与下划线），不超过 256 字节，
//     如 kernel.start、config.change、scheduler.task.upsert。
//   - payload：调用方传入 map[string]any，经固定三步处理——规范化（json.Marshal 后以 UseNumber 解码，
//     保住超过 2^53 的 int64）、在副本上递归脱敏（键名不区分大小写包含 secret / token / password /
//     passphrase / credential / private_key 的值替换为 "[REDACTED]"，不改调用方的 map）、再次序列化
//     （键排序，保证确定性，不超过 64 KiB）。非敏感字段不要起含上述子串的键名，否则会被替换。
//
// # 哈希链
//
// 第一条记录的 prev_hash 是 32 个零字节，之后每条的 prev_hash 等于上一条的 hash；
//
//	hash = SHA-256( "duohelm.audit.v1" ‖ 0x00 ‖ u64be(seq) ‖ i64be(ts_ns)
//	                ‖ u32be(len(actor)) ‖ actor ‖ u32be(len(action)) ‖ action
//	                ‖ u32be(len(payload)) ‖ payload ‖ prev_hash )
//
// 校验时使用数据库里存储的 payload 原始字节，不重新序列化。固定向量测试锁定该定义。
//
// # 校验与链尾锚点
//
// [Log.Verify] 在读池的一个快照里从头流式校验整条链，对每一行按固定顺序检查：seq 是否等于期望值（从 1 起严格 +1）、
// 各列是否是预期的存储类型、prev_hash 是否等于上一行的 hash（第一行为 32 个零字节）、hash 是否等于用该行原始字节重算的结果。
// 遇到第一个问题即停止，返回 [*VerifyError]（errors.Is(err, [ErrChainInvalid]) 为真），带该行的 seq 与原因
// （[ReasonSeqGap]、[ReasonMalformedRow]、[ReasonPrevHashMismatch]、[ReasonHashMismatch]）；顺序固定，所以同一种篡改总是报告同一个原因。
// 读取失败或 ctx 取消返回普通错误，绝不当作“校验通过”；出错时返回的 [VerifyResult] 为零值，不得当作锚点使用。
// 校验通过时返回记录数与链尾 (seq, hash)。ts_ns 不做单调性检查（时钟可以回拨）。
//
// [Log.Head] 只读取链尾 (seq, hash)，不校验整条链（开销与链长无关）；空链返回 (0, 32 个零字节)，即创世锚点。
// 需要“已校验”的锚点时用 Verify 返回的链尾，Head 用于廉价地读取当前链尾以便外部保存或比对。
//
// # 并发与事务
//
// 写入只经 [store.Store.WithWriteTx]（进程内串行 + 开始即取 SQLite 写锁），seq 与 prev_hash 在该写事务内
// 读取链尾后计算，所以并发 [Log.Append] / [Log.AppendTx] 不会产生重复 seq 或 SQLITE_BUSY，本包不另设锁。
// [Log.AppendTx] 在调用方的写事务里写入：业务写入与审计同事务提交，外层回滚则审计一并回滚、不留记录。
// 它返回的 [Record] 只有在外层事务提交后才算已落库。
//
// # 时间
//
// 时间只经可注入的 [Clock] 读取（guard_test.go 机械检查本包不直接使用系统时间）；ts_ns 是 Unix 纳秒（UTC），
// 在写事务内、取得写锁之后读取，因此序号递增时时间戳不会倒退（前提是时钟本身不倒退）。
//
// # 已知限制
//
//   - audit_log 上的触发器拒绝 UPDATE、DELETE 与对已存在 seq 的 INSERT（后者堵住 INSERT OR REPLACE：
//     SQLite 默认不为它隐式删除旧行触发 DELETE 触发器），但这只是纵深防御：它不能防止直接改写数据库文件，
//     也不拦截 DROP TRIGGER / DROP TABLE；直接改写单行内容会被 Verify 发现（下一条所述的“整段后缀一致重算”除外）。写入口只有 [store.Store.WithWriteTx]，
//     本包之外不应写 audit_log。
//   - 只靠库内哈希链无法发现“末尾若干条被整体删除”：删除后剩下的前缀仍是一条合法的链，Verify 照常通过，
//     只有把此前保存的链尾锚点（[Log.Head] 的 seq 与 hash）与当前链尾比对才能发现。哈希不含密钥，所以能改写数据库文件的人
//     从某行起把其后的整段后缀一致地重算，库内同样发现不了，也要靠外部锚点比对。M2 只提供 Head，锚点的导出与保存属后续里程碑。
//   - 本包不依赖 config、secrets、scheduler、eventbus 与插件运行时层。
package audit

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

const (
	// MaxActorBytes 是 actor 的字节数上限。
	MaxActorBytes = 256
	// MaxActionBytes 是 action 的字节数上限。
	MaxActionBytes = 256
)

var (
	// ErrInvalidEntry 表示 [Entry] 的某个字段不合规（actor、action 或无法序列化的 payload）；写入没有发生。
	ErrInvalidEntry = errors.New("audit: 非法的审计条目")
	// ErrPayloadTooLarge 表示规范化后的 payload 超过 [MaxPayloadBytes]；它同时满足 errors.Is(err, ErrInvalidEntry)。
	ErrPayloadTooLarge = fmt.Errorf("%w: payload 过大", ErrInvalidEntry)
	// ErrCorruptTail 表示读取到的链尾记录本身不可信（hash 长度不是 32 字节等）：未知不等于空，拒绝在其后追加。
	ErrCorruptTail = errors.New("audit: 链尾记录损坏")
)

// Entry 是调用方提交的一条审计条目；seq、时间戳与哈希由 [Log] 填写。
type Entry struct {
	Actor   string
	Action  string
	Payload map[string]any
}

// Record 是已写入的一条审计记录，字段与 audit_log 的列一一对应。
type Record struct {
	Seq      int64
	TsNs     int64
	Actor    string
	Action   string
	Payload  []byte // 规范化、脱敏后的 JSON 字节，原样参与哈希
	PrevHash []byte // 32 字节
	Hash     []byte // 32 字节
}

// Log 是审计日志的写入句柄。零值不可用，用 [New] 构造；可被多个 goroutine 并发使用。
type Log struct {
	st    *store.Store
	clock Clock

	// verifyRowHook 仅供测试：Verify 每读到一行（校验该行之前）调用一次，用来在流式读取中途注入 ctx 取消等事件。
	verifyRowHook func(seq int64)
}

// New 构造绑定到 st 的 Log。clock 为 nil 时使用 [SystemClock]；st 为 nil 属编程错误，panic。
// 表由 store 的迁移 0010_audit.sql 创建，st 必须由 [store.Open] 打开。
func New(st *store.Store, clock Clock) *Log {
	if st == nil {
		panic("audit: New 的 store 不能为空")
	}
	if clock == nil {
		clock = SystemClock
	}
	return &Log{st: st, clock: clock}
}

// prepared 是通过校验、已规范化的条目。
type prepared struct {
	actor, action string
	payload       []byte
}

func prepare(e Entry) (prepared, error) {
	if err := validateActor(e.Actor); err != nil {
		return prepared{}, err
	}
	if err := validateAction(e.Action); err != nil {
		return prepared{}, err
	}
	payload, err := canonicalPayload(e.Payload)
	if err != nil {
		return prepared{}, err
	}
	return prepared{actor: e.Actor, action: e.Action, payload: payload}, nil
}

// Append 经 [store.Store.WithWriteTx] 开自己的写事务写入一条记录。返回错误时没有记录落库。
func (l *Log) Append(ctx context.Context, e Entry) (Record, error) {
	p, err := prepare(e)
	if err != nil {
		return Record{}, err
	}
	var rec Record
	if err := l.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		var err error
		rec, err = l.appendPrepared(ctx, tx, p)
		return err
	}); err != nil {
		return Record{}, err
	}
	return rec, nil
}

// AppendTx 在调用方的写事务里写入一条记录（供“业务写入与审计同事务提交”使用）；tx 只能由
// [store.Store.WithWriteTx] 提供。外层事务回滚时该记录一并回滚，不留痕迹也不破坏链；
// 返回的 [Record] 只有在外层事务提交后才算已落库。
func (l *Log) AppendTx(ctx context.Context, tx *store.WriteTx, e Entry) (Record, error) {
	if tx == nil {
		return Record{}, errors.New("audit: AppendTx 的 tx 不能为空")
	}
	p, err := prepare(e)
	if err != nil {
		return Record{}, err
	}
	return l.appendPrepared(ctx, tx, p)
}

// appendPrepared 在写事务内读取链尾、计算 seq / prev_hash / hash 并插入。
func (l *Log) appendPrepared(ctx context.Context, tx *store.WriteTx, p prepared) (Record, error) {
	seq, prev, err := readTail(ctx, tx)
	if err != nil {
		return Record{}, err
	}
	now := l.clock.Now()
	tsNs := now.UnixNano()
	if !now.Equal(time.Unix(0, tsNs)) {
		return Record{}, errors.New("audit: 时钟时间超出纳秒时间戳可表示的范围")
	}
	seq++
	hash := computeHash(seq, tsNs, p.actor, p.action, p.payload, prev)
	rec := Record{
		Seq: seq, TsNs: tsNs, Actor: p.actor, Action: p.action,
		Payload: p.payload, PrevHash: prev, Hash: hash[:],
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO audit_log (seq, ts_ns, actor, action, payload, prev_hash, hash) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		rec.Seq, rec.TsNs, rec.Actor, rec.Action, rec.Payload, rec.PrevHash, rec.Hash); err != nil {
		return Record{}, fmt.Errorf("audit: 写入 audit_log: %w", err)
	}
	return rec, nil
}

// rowQuerier 由 *sql.DB（读池，供 Head）与 *store.WriteTx（写事务，供追加）共同满足，
// 使两处读取链尾使用同一个口径。
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// readTail 读取链尾：没有记录时返回 (0, 32 个零字节)。读取失败或链尾不可信都是错误，
// 绝不当作“空链”。
func readTail(ctx context.Context, q rowQuerier) (int64, []byte, error) {
	var seq int64
	var hash []byte
	err := q.QueryRowContext(ctx, `SELECT seq, hash FROM audit_log ORDER BY seq DESC LIMIT 1`).Scan(&seq, &hash)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, make([]byte, HashSize), nil
	}
	if err != nil {
		return 0, nil, fmt.Errorf("audit: 读取链尾: %w", err)
	}
	if seq < 1 || len(hash) != HashSize {
		return 0, nil, fmt.Errorf("%w: seq=%d，hash 长度 %d", ErrCorruptTail, seq, len(hash))
	}
	return seq, hash, nil
}

func validateActor(s string) error {
	if s == "" {
		return fmt.Errorf("%w: actor 不能为空", ErrInvalidEntry)
	}
	if len(s) > MaxActorBytes {
		return fmt.Errorf("%w: actor %d 字节，超过上限 %d", ErrInvalidEntry, len(s), MaxActorBytes)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: actor 不是合法 UTF-8", ErrInvalidEntry)
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) {
			return fmt.Errorf("%w: actor 含控制字符", ErrInvalidEntry)
		}
	}
	return nil
}

// validateAction 要求点分小写标识：用 '.' 分隔的非空段，每段以小写 ASCII 字母开头，其后只含小写字母、数字与下划线。
func validateAction(s string) error {
	if s == "" {
		return fmt.Errorf("%w: action 不能为空", ErrInvalidEntry)
	}
	if len(s) > MaxActionBytes {
		return fmt.Errorf("%w: action %d 字节，超过上限 %d", ErrInvalidEntry, len(s), MaxActionBytes)
	}
	segStart := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '.':
			if segStart {
				return fmt.Errorf("%w: action 含空段", ErrInvalidEntry)
			}
			segStart = true
		case c >= 'a' && c <= 'z':
			segStart = false
		case (c >= '0' && c <= '9') || c == '_':
			if segStart {
				return fmt.Errorf("%w: action 的段必须以小写字母开头", ErrInvalidEntry)
			}
		default:
			return fmt.Errorf("%w: action 只能含小写字母、数字、下划线与 '.'", ErrInvalidEntry)
		}
	}
	if segStart {
		return fmt.Errorf("%w: action 不能以 '.' 结尾", ErrInvalidEntry)
	}
	return nil
}
