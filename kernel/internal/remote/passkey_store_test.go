package remote

import (
	"errors"
	"testing"
)

var webOrigin = Origin{Actor: "user", Client: "web", RemoteAddr: "203.0.113.7"}

func TestSignCountOK(t *testing.T) {
	cases := []struct {
		stored int64
		got    uint32
		want   bool
	}{
		{0, 0, true}, {0, 1, true}, {5, 6, true}, {5, 5, false}, {5, 4, false}, {5, 0, false},
		{4294967294, 4294967295, true}, {4294967295, 4294967295, false},
		{-1, 0, false}, {-1, 1, false},
	}
	for _, c := range cases {
		if got := SignCountOK(c.stored, c.got); got != c.want {
			t.Errorf("SignCountOK(%d, %d) = %v，期望 %v", c.stored, c.got, got, c.want)
		}
	}
}

func TestAdvancePasskeySignCount(t *testing.T) {
	e := newEnv(t)
	admin := e.pair(t, "a", RoleAdmin, 1)
	e.passkey(t, admin.DeviceID, "cred-1")

	if err := e.s.AdvancePasskeySignCount(ctx(), webOrigin, "cred-1", 0); err != nil {
		t.Fatalf("0 → 0 应放行：%v", err)
	}
	e.lastRecord(t, 2) // pair + passkey_register，放行不写审计
	if err := e.s.AdvancePasskeySignCount(ctx(), webOrigin, "cred-1", 9); err != nil {
		t.Fatal(err)
	}
	if pk, _ := e.s.GetPasskey(ctx(), "cred-1"); pk.SignCount != 9 {
		t.Fatalf("sign_count = %d", pk.SignCount)
	}
	if err := e.s.AdvancePasskeySignCount(ctx(), webOrigin, "cred-1", 9); !errors.Is(err, ErrSignCountRegression) {
		t.Fatalf("相等应被拒：%v", err)
	}
	r := e.lastRecord(t, 3)
	p := payloadOf(t, r)
	if r.Action != ActionSecurity || p["reason"] != ReasonSignCountRegression || p["stored"] != float64(9) || p["received"] != float64(9) {
		t.Fatalf("回退审计 = %s %s", r.Action, r.Payload)
	}
	if pk, _ := e.s.GetPasskey(ctx(), "cred-1"); pk.SignCount != 9 {
		t.Fatalf("回退被拒后 sign_count 不应变：%d", pk.SignCount)
	}
}

func TestAdvancePasskeySignCountErrors(t *testing.T) {
	e := newEnv(t)
	admin := e.pair(t, "a", RoleAdmin, 1)
	e.passkey(t, admin.DeviceID, "cred-1")
	if err := e.s.AdvancePasskeySignCount(ctx(), webOrigin, "nope", 1); !errors.Is(err, ErrPasskeyNotFound) {
		t.Errorf("不存在 = %v", err)
	}
	if err := e.s.AdvancePasskeySignCount(ctx(), webOrigin, "bad id", 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("非法 cred_id = %v", err)
	}
	if err := e.s.AdvancePasskeySignCount(ctx(), Origin{}, "cred-1", 1); !errors.Is(err, ErrInvalid) {
		t.Errorf("非法 Origin = %v", err)
	}
	// 设备被吊销但 Passkey 行未失效（例如被外部改库）：仍然拒绝。
	if err := e.exec(t, `UPDATE remote_devices SET revoked_at_ns = ? WHERE device_id = ?`, startNs+1, admin.DeviceID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.AdvancePasskeySignCount(ctx(), webOrigin, "cred-1", 1); !errors.Is(err, ErrDeviceRevoked) {
		t.Errorf("设备已吊销 = %v", err)
	}
	if pk, _ := e.s.GetPasskey(ctx(), "cred-1"); pk.SignCount != 0 {
		t.Errorf("被拒后不应写库：%d", pk.SignCount)
	}
}

func TestRecordSecurity(t *testing.T) {
	e := newEnv(t)
	if err := e.s.RecordSecurity(ctx(), webOrigin, ReasonAssertionRejected, map[string]any{"device_id": devA, "reason": "伪造", "client": "cli"}); err != nil {
		t.Fatal(err)
	}
	r := e.lastRecord(t, 1)
	p := payloadOf(t, r)
	if r.Action != ActionSecurity || p["reason"] != ReasonAssertionRejected || p["client"] != "web" || p["remote_addr"] != "203.0.113.7" || p["device_id"] != devA {
		t.Fatalf("审计 = %s %s", r.Action, r.Payload)
	}
	if err := e.s.RecordSecurity(ctx(), webOrigin, "任意原因", nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("未知原因应被拒：%v", err)
	}
	if err := e.s.RecordSecurity(ctx(), Origin{}, ReasonAssertionRejected, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("非法 Origin 应被拒：%v", err)
	}
	e.lastRecord(t, 1)
}
