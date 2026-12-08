package audit

import (
	"bytes"
	"context"
	"errors"
	"fmt"
)

// VerifyReason 是链校验发现的第一个问题的原因。取值稳定，可用于程序判别。
type VerifyReason string

const (
	// ReasonSeqGap：该行的 seq 不等于期望值（缺行、多行、被改写的 seq，或链不是从 1 开始）。
	ReasonSeqGap VerifyReason = "seq_gap"
	// ReasonMalformedRow：该行的某列不是预期的存储类型（例如 ts_ns 被改成文本、列为 NULL），无法按哈希定义校验。
	ReasonMalformedRow VerifyReason = "malformed_row"
	// ReasonPrevHashMismatch：该行的 prev_hash 不等于上一行的 hash（第一行应为 32 个零字节）。
	ReasonPrevHashMismatch VerifyReason = "prev_hash_mismatch"
	// ReasonHashMismatch：该行存储的 hash 与用该行的 seq、ts_ns、actor、action、payload（原始字节）与 prev_hash 重算的结果不符。
	ReasonHashMismatch VerifyReason = "hash_mismatch"
)

// ErrChainInvalid 是所有 [*VerifyError] 满足的哨兵：errors.Is(err, ErrChainInvalid) 表示链校验发现了问题；
// 需要具体的 seq 与原因时用 errors.As 取 [*VerifyError]。
var ErrChainInvalid = errors.New("audit: 审计链校验失败")

// VerifyError 描述 [Log.Verify] 发现的第一个问题。
type VerifyError struct {
	// Seq 是出错那一行存储的 seq。ReasonSeqGap 时它是第一个“不在期望位置上”的行的 seq（缺行时是缺口之后的那一行），
	// 缺失的位置由 ExpectedSeq 给出。
	Seq int64
	// ExpectedSeq 是该位置上本应出现的 seq；除 ReasonSeqGap 外与 Seq 相同。
	ExpectedSeq int64
	Reason      VerifyReason
}

// Error 只含 seq 与原因，不回显任何列的值。
func (e *VerifyError) Error() string {
	switch e.Reason {
	case ReasonSeqGap:
		return fmt.Sprintf("%v: seq=%d（期望 %d），原因 %s", ErrChainInvalid, e.Seq, e.ExpectedSeq, e.Reason)
	default:
		return fmt.Sprintf("%v: seq=%d，原因 %s", ErrChainInvalid, e.Seq, e.Reason)
	}
}

// Is 使 errors.Is(err, ErrChainInvalid) 对任何 [*VerifyError] 成立。
func (e *VerifyError) Is(target error) bool { return target == ErrChainInvalid }

// VerifyResult 是 [Log.Verify] 校验通过时的结果。出错时 Verify 返回零值，调用方不得把它当作锚点。
type VerifyResult struct {
	// Records 是已校验的记录数；通过时等于 HeadSeq。
	Records int64
	// HeadSeq 与 HeadHash 是链尾；空链为 (0, 32 个零字节)。
	HeadSeq  int64
	HeadHash []byte
}

// Head 返回当前链尾 (seq, hash)，用于外部保存与比对的锚点；空链返回 (0, 32 个零字节)。
// 它只读链尾，不校验整条链；链尾记录不可信（seq < 1 或 hash 不是 32 字节）时返回 [ErrCorruptTail]，
// 读取失败返回错误，绝不当作空链。
func (l *Log) Head(ctx context.Context) (int64, []byte, error) {
	return readTail(ctx, l.st.DB())
}

// Verify 从头校验整条链，规则与错误语义见包注释。它在读池的一个快照里流式读取：并发写入不会让它看到半条链，
// 也不会阻塞写者；校验通过的结果对应读取开始时已提交的内容。
func (l *Log) Verify(ctx context.Context) (VerifyResult, error) {
	rows, err := l.st.DB().QueryContext(ctx,
		`SELECT seq, ts_ns, actor, action, payload, prev_hash, hash FROM audit_log ORDER BY seq`)
	if err != nil {
		return VerifyResult{}, fmt.Errorf("audit: 读取 audit_log: %w", err)
	}
	defer func() { _ = rows.Close() }()

	prev := make([]byte, HashSize)
	var n int64
	for rows.Next() {
		var seq int64
		// 其余列扫进 any 再自行判型：被改写成别的存储类型的列要报 ReasonMalformedRow，而不是让 Scan 失败后丢失 seq。
		var ts, actor, action, payload, prevHash, hash any
		if err := rows.Scan(&seq, &ts, &actor, &action, &payload, &prevHash, &hash); err != nil {
			return VerifyResult{}, fmt.Errorf("audit: 读取 audit_log 记录: %w", err)
		}
		if l.verifyRowHook != nil {
			l.verifyRowHook(seq)
		}
		want := n + 1
		fail := func(r VerifyReason) (VerifyResult, error) {
			return VerifyResult{}, &VerifyError{Seq: seq, ExpectedSeq: want, Reason: r}
		}
		// 检查顺序固定：seq 在前（缺行会同时让下一行的 prev_hash 对不上）、prev_hash 在 hash 之前
		// （改 prev_hash 也会让该行 hash 不符），这样每种篡改都报告最贴近根因的原因。
		if seq != want {
			return fail(ReasonSeqGap)
		}
		tsNs, ok0 := ts.(int64)
		actorB, ok1 := textOrBlob(actor)
		actionB, ok2 := textOrBlob(action)
		payloadB, ok3 := textOrBlob(payload)
		prevB, ok4 := textOrBlob(prevHash)
		hashB, ok5 := textOrBlob(hash)
		if !ok0 || !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return fail(ReasonMalformedRow)
		}
		if !bytes.Equal(prevB, prev) {
			return fail(ReasonPrevHashMismatch)
		}
		sum := computeHash(seq, tsNs, string(actorB), string(actionB), payloadB, prevB)
		if !bytes.Equal(hashB, sum[:]) {
			return fail(ReasonHashMismatch)
		}
		prev = hashB
		n = seq
	}
	// Next 在读取中途出错或 ctx 被取消时同样返回 false：必须检查，否则会拿着部分计数报“通过”。
	// 先看 ctx：取消时驱动可能返回自己的“被中断”错误而不是 ctx 的错误，统一报告为 ctx 错误，不依赖驱动的时序。
	if err := ctx.Err(); err != nil {
		return VerifyResult{}, fmt.Errorf("audit: 校验被中断: %w", err)
	}
	if err := rows.Err(); err != nil {
		return VerifyResult{}, fmt.Errorf("audit: 读取 audit_log: %w", err)
	}
	return VerifyResult{Records: n, HeadSeq: n, HeadHash: prev}, nil
}

// textOrBlob 把驱动返回的 TEXT（string）或 BLOB（[]byte）列取成字节；其他类型（含 NULL）返回 false。
// 同样的字节无论以 TEXT 还是 BLOB 存储，哈希输入都相同，所以两者都接受。
func textOrBlob(v any) ([]byte, bool) {
	switch x := v.(type) {
	case []byte:
		return x, true
	case string:
		return []byte(x), true
	}
	return nil, false
}
