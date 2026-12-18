package halt

import (
	"context"
	"testing"
	"time"
)

// 附加审计字段并入 kernel.halt / kernel.resume 的 payload；与控制器自己给出的 client、reason 同名的键被丢弃。
func TestAuditExtraMergedIntoPayload(t *testing.T) {
	e := newEnv(t)
	ctx := WithAuditExtra(context.Background(), map[string]any{
		"device_id": "dev-1", "role": "readonly", "remote_addr": "192.0.2.7",
		"client": "伪造", "reason": "伪造",
	})
	if _, err := e.c.Halt(ctx, "user", "web", "手机急停"); err != nil {
		t.Fatal(err)
	}
	e.clk.Advance(time.Second)
	// 内层追加：同名键以内层为准，且不改动外层 ctx。
	inner := WithAuditExtra(ctx, map[string]any{"role": "admin", "reauth_method": "code"})
	if _, err := e.c.Resume(inner, "user", "web", ""); err != nil {
		t.Fatal(err)
	}
	got := e.auditRows(t)
	want := []auditRow{
		{"user", "kernel.halt", `{"client":"web","device_id":"dev-1","reason":"手机急停","remote_addr":"192.0.2.7","role":"readonly"}`},
		{"user", "kernel.resume", `{"client":"web","device_id":"dev-1","reason":"","reauth_method":"code","remote_addr":"192.0.2.7","role":"admin"}`},
	}
	if len(got) != len(want) {
		t.Fatalf("审计 %d 条 %+v，want %d 条", len(got), got, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("审计[%d] = %+v，want %+v", i, got[i], want[i])
		}
	}
	if s := e.c.State(); s.Halted || s.ByClient != "web" {
		t.Errorf("附加字段不得改变状态: %+v", s)
	}
	e.mustVerify(t, 2)
}

// 没有附加字段时 payload 与此前逐字节一致（TestAuditEntries 已覆盖）；空 extra 不改变 ctx；
// 幂等空操作不写审计，附加字段随之不生效。
func TestAuditExtraEmptyAndIdempotent(t *testing.T) {
	base := context.Background()
	if WithAuditExtra(base, nil) != base {
		t.Error("空 extra 应原样返回 ctx")
	}
	e := newEnv(t)
	ctx := WithAuditExtra(base, map[string]any{"device_id": "dev-1"})
	if _, err := e.c.Halt(ctx, "user", "web", "r"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.c.Halt(WithAuditExtra(base, map[string]any{"device_id": "dev-2"}), "user", "web", "r2"); err != nil {
		t.Fatal(err)
	}
	got := e.auditRows(t)
	if len(got) != 1 || got[0].Payload != `{"client":"web","device_id":"dev-1","reason":"r"}` {
		t.Errorf("审计 = %+v，期望只有首次急停一条且不含 dev-2", got)
	}
}

// 调用方之后修改传入的 map 不影响已注入的附加字段。
func TestAuditExtraIsCopied(t *testing.T) {
	e := newEnv(t)
	in := map[string]any{"device_id": "dev-1"}
	ctx := WithAuditExtra(context.Background(), in)
	in["device_id"] = "被改写"
	if _, err := e.c.Halt(ctx, "user", "web", ""); err != nil {
		t.Fatal(err)
	}
	if got := e.auditRows(t); len(got) != 1 || got[0].Payload != `{"client":"web","device_id":"dev-1","reason":""}` {
		t.Errorf("审计 = %+v", got)
	}
}
