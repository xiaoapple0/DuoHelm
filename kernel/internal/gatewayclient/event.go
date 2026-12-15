package gatewayclient

// TopicGatewayState 是网关连接状态每次变化后在事件总线上发布的 Topic，Payload 是按值的 [StateEvent]。
// 与总线上所有事件一样至多一次、不保证送达（缓冲区满时丢弃）：需要可靠的状态请读 [Client.State] / [Manager.States]。
const TopicGatewayState = "gateway.state"

// StateEvent 描述一个网关的一次状态变化。只在状态真正变化时发布（offline → offline 不发布）。
type StateEvent struct {
	GatewayID string
	State     State // 变化后的状态
	Previous  State // 变化前的状态
	// Reason 是变化原因的简短说明（心跳超时、流断开、网关进入失联保护、对账失败、已关闭等），供日志与诊断显示。
	// 不含配对码、私钥或证书内容。
	Reason string
}
