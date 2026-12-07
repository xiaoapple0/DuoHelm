package supervisor

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// 双管道不死锁 + Token 脱敏：模拟插件先向 stderr 再向 stdout 各写约 800KB（远超管道缓冲）。
// 若内核串行消费（先读完 stdout 再读 stderr，或任一管道停止消费），插件会卡在写上，永远写不完。
func TestChattyPluginDoesNotDeadlockAndTokenIsRedacted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		lineMax int // 0 取默认 64KB
	}{
		{"默认行长上限", 0},
		{"小行长上限（每行都被截断）", 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, "")
			o := f.opts(modeChatty)
			o.LogLineMax = tc.lineMax
			s := f.newSupervisor(o)
			mustStart(t, s)
			f.waitState(s, StateActive)

			// 插件写完全部输出才会落这个标记：能出现就证明两个管道都被持续消费、插件没有被卡住。
			deadline := time.Now().Add(60 * time.Second)
			for f.readMarker("chatty-done-1") == "" {
				if time.Now().After(deadline) {
					t.Fatalf("插件 60s 内没能写完输出：内核没有并发消费 stdout / stderr（死锁）\n状态：%+v", s.Status())
				}
				time.Sleep(20 * time.Millisecond)
			}
			token := f.waitMarker("token-1")
			if err := s.Stop(); err != nil { // Stop 返回时读取协程已排空管道
				t.Fatalf("Stop: %v", err)
			}

			for _, stream := range []string{"stdout", "stderr"} {
				lines := f.logs.pluginLines(stream)
				var numbered int
				var sawDone, sawRedacted bool
				for _, r := range lines {
					if strings.HasPrefix(r.Line, fmt.Sprintf("%s line ", stream)) {
						numbered++
					}
					sawDone = sawDone || strings.Contains(r.Line, chattyDone)
					sawRedacted = sawRedacted || strings.Contains(r.Line, "[REDACTED]")
					if r.PluginID != testPluginID {
						t.Fatalf("%s 的日志缺少 plugin_id：%+v", stream, r)
					}
				}
				if numbered != chattyLines {
					t.Errorf("%s 转发的编号行 = %d，期望 %d（不得丢行）", stream, numbered, chattyLines)
				}
				if !sawDone {
					t.Errorf("%s 缺少结尾标记行：尾部输出丢失", stream)
				}
				if !sawRedacted {
					t.Errorf("%s 含 Token 的那一行应被替换成 [REDACTED]", stream)
				}
				if tc.lineMax > 0 {
					for _, r := range lines {
						if len(r.Line) > tc.lineMax+len("…[已截断]") {
							t.Fatalf("%s 有行超过上限 %d：%d 字节", stream, tc.lineMax, len(r.Line))
						}
					}
				}
			}
			if tc.lineMax > 0 {
				var truncated int
				for _, r := range f.logs.pluginLines("stdout") {
					if r.Truncated {
						truncated++
					}
				}
				if truncated == 0 {
					t.Error("小行长上限下应有被标记 truncated 的行")
				}
			}

			// 整份日志（含状态日志）都不得出现 Token 明文，也不得出现它的任何较长前缀。
			all := f.logs.String()
			if strings.Contains(all, token) {
				t.Fatal("日志里出现了会话 Token 明文")
			}
			if strings.Contains(all, token[:10]) {
				t.Fatalf("日志里出现了 Token 的前 10 个字符")
			}
		})
	}
}
