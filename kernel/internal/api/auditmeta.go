package api

import (
	"context"
	"maps"
)

// auditMetaKey 是 context 里审计元数据的键。
type auditMetaKey struct{}

// WithAuditMeta 返回携带审计元数据的 context：之后由本包写出的审计（插件操作经 [AuditWriter.Record] 的 payload），
// 以及经 context 透传给 [HaltController]、[GatewayController] 适配器的写操作，都可以读到它（[AuditMetaFrom]）。
// 它让包外的前置层（如远程网页管理的安全中间件）把 device_id、role、remote_addr 这类字段送进审计，而不必导入本包的内部实现。
//
// 语义：
//   - 对 ctx 里已有的元数据做合并，同名键以本次传入的为准（更靠近请求处理的一层覆盖外层）；
//   - meta 被浅拷贝，调用方之后修改原 map 不影响已注入的值；值应当是字符串、数字、布尔这类不可变的标量，会经 JSON 进入审计链；
//   - 合并进 payload 时**服务端字段优先**：元数据里与服务端字段（name、plugin_id、client、reason 等）同名的键被丢弃，
//     调用方不能借元数据改写服务端自己给出的字段；
//   - meta 为空时原样返回 ctx。
//
// 元数据不是认证凭据：它只是审计里的附加记录，不得放入口令、Token、Cookie 等敏感值。
func WithAuditMeta(ctx context.Context, meta map[string]any) context.Context {
	if len(meta) == 0 {
		return ctx
	}
	merged := make(map[string]any, len(meta))
	maps.Copy(merged, AuditMetaFrom(ctx))
	maps.Copy(merged, meta)
	return context.WithValue(ctx, auditMetaKey{}, merged)
}

// AuditMetaFrom 返回 ctx 里审计元数据的副本；没有则返回 nil。修改返回值不影响 ctx。
// 需要把元数据透传给别的审计写入点的适配器（如 kernel/cmd/duohelm 的 haltAdapter）用它读取。
func AuditMetaFrom(ctx context.Context) map[string]any {
	m, _ := ctx.Value(auditMetaKey{}).(map[string]any)
	if m == nil {
		return nil
	}
	return maps.Clone(m)
}

// mergeAuditMeta 把 ctx 里的审计元数据并入服务端给出的 payload，返回新 map；键冲突以 payload（服务端字段）为准。
// ctx 没有元数据时原样返回 payload，保持无元数据时的审计内容与此前逐字节一致。
func mergeAuditMeta(ctx context.Context, payload map[string]any) map[string]any {
	meta, _ := ctx.Value(auditMetaKey{}).(map[string]any)
	if len(meta) == 0 {
		return payload
	}
	out := make(map[string]any, len(meta)+len(payload))
	maps.Copy(out, meta)
	maps.Copy(out, payload) // 服务端字段最后写入，覆盖同名元数据
	return out
}

// WithClient 返回标注了客户端类型的 context，供不经过 [Server] 的 Host / Origin / Bearer 校验、而是由包外前置层鉴权的调用方
// （如远程网页管理固定标注 [ClientWeb]）使用；ClientFrom 随后返回它，写操作的审计与急停的 by_client 都用它。
// client 经 [ParseClient] 规整，不认识的值记为 [ClientUnknown]。
func WithClient(ctx context.Context, client string) context.Context {
	return context.WithValue(ctx, clientKey{}, ParseClient(client))
}
