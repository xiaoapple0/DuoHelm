package remote

import (
	"context"
	"errors"
	"fmt"

	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
)

// ActionSecurity 是安全事件审计的 action（Passkey 断言被拒、sign_count 回退等）；payload 的 reason 区分具体原因。
// 它与 [ActionAuthLockout] 一起构成供未来通知模块订阅的 remote.security 事件面。
const ActionSecurity = "remote.security"

// remote.security 审计 payload 里 reason 的取值。
const (
	ReasonSignCountRegression = "sign_count_regression" // 断言的 sign_count 没有严格大于存储值（疑似克隆的认证器或重放）
	ReasonAssertionRejected   = "passkey_assertion_rejected"
	ReasonRegistrationFailed  = "passkey_registration_rejected"
	ReasonChallengeInvalid    = "passkey_challenge_invalid"
	// 远程解锁密钥库（R3a-1）：高危操作的安全事件。payload 只含 device_id 与 role、二次验证路径，绝不含口令。
	ReasonSecretsUnlocked     = "secrets_unlocked"
	ReasonSecretsUnlockFailed = "secrets_unlock_failed" // 口令错误等未能解锁（同时计入来源限速）
)

// ErrSignCountRegression 表示断言的 sign_count 不满足规则（存储值非 0 时必须严格递增）。
var ErrSignCountRegression = errors.New("remote: Passkey 的 sign_count 回退，拒绝本次断言")

// SignCountOK 是 sign_count 规则的纯函数形式：存储值与收到值都为 0（同步型 Passkey 如 iCloud 钥匙串、Google 密码管理器
// 始终返回 0）放行；否则收到值必须严格大于存储值；存储值为负不可能由本库写出，按不可信拒绝（fail-closed）。
func SignCountOK(stored int64, got uint32) bool {
	if stored < 0 {
		return false
	}
	if stored == 0 && got == 0 {
		return true
	}
	return int64(got) > stored
}

// AdvancePasskeySignCount 在一个写事务里读出 Passkey 的存储 sign_count，按 [SignCountOK] 判定，通过且收到值更大时把它更新为收到值
// （读取、判定与更新在同一写事务内，并发的两次相同断言至多一次成功，重放被拒）。
//
// 回退时同一事务写一条 remote.security 审计（reason = sign_count_regression，含 device_id、cred_id、stored 与 received），提交后返回
// [ErrSignCountRegression]。Passkey 不存在返回 [ErrPasskeyNotFound]，Passkey 或其所属设备已吊销返回 [ErrPasskeyRevoked] / [ErrDeviceRevoked]，
// 此时不写库。
func (s *Store) AdvancePasskeySignCount(ctx context.Context, o Origin, credID string, got uint32) error {
	if err := validateOrigin(o); err != nil {
		return err
	}
	if err := validateCredID(credID); err != nil {
		return err
	}
	regressed := false
	err := s.st.WithWriteTx(ctx, func(tx *store.WriteTx) error {
		rows, err := tx.QueryContext(ctx, passkeySelect+` WHERE cred_id = ?`, credID)
		if err != nil {
			return fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
		}
		if !rows.Next() {
			_ = rows.Close()
			if err := rows.Err(); err != nil {
				return fmt.Errorf("remote: 读取 remote_passkeys: %w", err)
			}
			return ErrPasskeyNotFound
		}
		pk, err := scanPasskey(rows)
		_ = rows.Close()
		if err != nil {
			return err
		}
		if pk.Revoked() {
			return ErrPasskeyRevoked
		}
		d, found, err := loadDevice(ctx, tx, pk.DeviceID)
		if err != nil {
			return err
		}
		switch {
		case !found:
			return corrupt("Passkey %s 的设备 %s 不存在", pk.CredID, pk.DeviceID)
		case d.Revoked():
			return ErrDeviceRevoked
		}
		if !SignCountOK(pk.SignCount, got) {
			regressed = true
			return s.appendAudit(ctx, tx, o, ActionSecurity, map[string]any{
				"reason": ReasonSignCountRegression, "device_id": pk.DeviceID, "cred_id": pk.CredID,
				"stored": pk.SignCount, "received": int64(got),
			})
		}
		if int64(got) == pk.SignCount { // 两者都为 0：同步型 Passkey，无需写库
			return nil
		}
		// WHERE 带上读到的旧值与未失效条件：即便有别的写入穿插，也不会把计数改小或改写已失效的行。
		res, err := tx.ExecContext(ctx,
			`UPDATE remote_passkeys SET sign_count = ? WHERE cred_id = ? AND sign_count = ? AND revoked_at_ns IS NULL`,
			int64(got), pk.CredID, pk.SignCount)
		if err != nil {
			return fmt.Errorf("remote: 写入 remote_passkeys: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return fmt.Errorf("remote: 更新 sign_count 影响了 %d 行（错误 %v）", n, err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if regressed {
		return ErrSignCountRegression
	}
	return nil
}

// RecordSecurity 写一条 remote.security 审计。reason 必须是本文件列出的 Reason* 之一；fields 是附加字段（调用方保证不含令牌、
// 签名与公钥，键名不含 audit 会脱敏的子串），与 reason / client / remote_addr 同名时以后者为准。它不属于某个状态变更的事务，所以直接写；
// 失败由调用方记日志，不改变拒绝的结论。
func (s *Store) RecordSecurity(ctx context.Context, o Origin, reason string, fields map[string]any) error {
	if err := validateOrigin(o); err != nil {
		return err
	}
	switch reason {
	case ReasonSignCountRegression, ReasonAssertionRejected, ReasonRegistrationFailed, ReasonChallengeInvalid, ReasonSecretsUnlocked, ReasonSecretsUnlockFailed:
	default:
		return fmt.Errorf("%w: 未知的安全事件原因 %q", ErrInvalid, reason)
	}
	payload := make(map[string]any, len(fields)+3)
	for k, v := range fields {
		payload[k] = v
	}
	payload["reason"] = reason
	payload["client"] = o.Client
	if o.RemoteAddr != "" {
		payload["remote_addr"] = o.RemoteAddr
	}
	if _, err := s.log.Append(ctx, audit.Entry{Actor: o.Actor, Action: ActionSecurity, Payload: payload}); err != nil {
		return fmt.Errorf("remote: 写审计: %w", err)
	}
	return nil
}
