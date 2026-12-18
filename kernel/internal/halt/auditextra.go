package halt

import (
	"context"
	"maps"
)

// auditExtraKey 是 context 里附加审计字段的键。
type auditExtraKey struct{}

// WithAuditExtra 返回携带附加审计字段的 context：之后用它调用 [Controller.Halt] / [Controller.Resume] 写出的
// kernel.halt / kernel.resume 审计，payload 在 {"client", "reason"} 之外并入这些字段（如远程网页管理的 device_id、role、remote_addr）。
//
// 键与 client、reason 同名的附加字段被丢弃：这两个键由控制器自己给出，调用方不能借附加字段改写它们。
// extra 被浅拷贝，调用方之后修改原 map 不影响已注入的值；值应当是字符串、数字、布尔这类不可变的标量，不得放入口令、Token 等敏感值。
// 附加字段只影响审计 payload，不改变 halt_state、事件与幂等语义（幂等空操作不写审计，附加字段随之不生效）。
// extra 为空时原样返回 ctx；对 ctx 里已有的附加字段做合并，同名键以本次传入的为准。
func WithAuditExtra(ctx context.Context, extra map[string]any) context.Context {
	if len(extra) == 0 {
		return ctx
	}
	merged := make(map[string]any, len(extra))
	prev, _ := ctx.Value(auditExtraKey{}).(map[string]any)
	maps.Copy(merged, prev)
	maps.Copy(merged, extra)
	return context.WithValue(ctx, auditExtraKey{}, merged)
}

// auditPayload 构造审计 payload：附加字段在先，client 与 reason 最后写入，所以同名键以控制器给出的为准。
func auditPayload(ctx context.Context, client, reason string) map[string]any {
	extra, _ := ctx.Value(auditExtraKey{}).(map[string]any)
	out := make(map[string]any, len(extra)+2)
	maps.Copy(out, extra)
	out["client"], out["reason"] = client, reason
	return out
}
