package shellcore

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/probes/p7-desktop-shell/internal/apistate"
)

// Probe 会把 Token 发出去，所以入口必须先校验状态：地址不是 127.0.0.1 时直接拒绝，不得发起任何连接。
func TestProbeRefusesNonLoopbackState(t *testing.T) {
	st := apistate.State{Addr: "127.0.0.1:1", Token: strings.Repeat("ab", 32), PID: 1, Epoch: 1}
	st.Addr = "10.255.255.1:9" // 不可路由地址：若真的发起连接，会一直等到超时
	start := time.Now()
	_, err := Probe(context.Background(), st)
	if err == nil || !strings.Contains(err.Error(), "拒绝发送 Token") {
		t.Fatalf("应在发送前拒绝非回环状态，实际 err=%v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("拒绝应当立即返回，实际耗时 %v（疑似发起了连接）", d)
	}
}
