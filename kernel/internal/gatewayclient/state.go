package gatewayclient

import "errors"

// State 是一个已配对网关在内核侧的连接状态。四个状态互斥，且只有 [StateOnline] 允许经本客户端转发调用（Fail-Closed）。
type State string

const (
	// StateLocked：密钥库不可用（daemon 以 --secrets-backend none 启动，或密钥库处于锁定态），读不到客户端私钥，
	// 不连接网关。密钥库经 [Manager.Unlock] 解锁后转为 [StateOffline] 并自动尝试连接。
	StateLocked State = "locked"
	// StateOffline：没有可用连接（尚未连接、连接失败、被取消或已关闭）。拒绝转发。
	StateOffline State = "offline"
	// StateReconciling：mTLS 连接已建立、网关身份已核对，但尚未完成状态核对与急停同步（SyncSafetyState）。仍拒绝转发。
	// 建连成功后停在这一状态，由常驻会话在心跳流建立并完成同步（SyncSafetyState 被确认）后切到 [StateOnline]（见 session.go）。
	StateReconciling State = "reconciling"
	// StateOnline：已连接且完成状态核对与急停同步，允许转发。
	StateOnline State = "online"
)

// Valid 报告 s 是否是上面四个状态之一。
func (s State) Valid() bool {
	switch s {
	case StateLocked, StateOffline, StateReconciling, StateOnline:
		return true
	}
	return false
}

// ErrGatewayOffline 表示网关当前不是 [StateOnline]：经 [Client.Conn] 取连接一律返回满足 errors.Is(err, ErrGatewayOffline) 的错误，
// 调用方据此拒绝转发而不是排队等待（断线即 Fail-Closed）。locked 态的错误同时满足 errors.Is(err, [ErrSecretsUnavailable])。
var ErrGatewayOffline = errors.New("gatewayclient: 网关不在线，拒绝转发")
