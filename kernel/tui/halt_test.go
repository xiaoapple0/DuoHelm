package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
)

// haltedAPITest 返回已处于急停状态的 Model。
func haltedAPITest(t *testing.T) (*fakeAPI, Model) {
	t.Helper()
	api := &fakeAPI{snap: Snapshot{Status: status("v1", true), Plugins: threePlugins()}}
	return api, loaded(t, api, 100, 0)
}

func keyType(s string) tea.KeyMsg {
	switch s {
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEsc}
	case "space":
		return tea.KeyMsg{Type: tea.KeySpace}
	}
	panic("未知按键 " + s)
}

// TestHaltIsImmediate H 立即急停：没有确认步骤，一次按键就发出请求；成功后状态栏高亮并显示固定文字。
func TestHaltIsImmediate(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, cmd := send(m, key("H"))
	if cmd == nil || m.confirm {
		t.Fatalf("H 应立即发出请求且不进入确认态：cmd=%v confirm=%v", cmd != nil, m.confirm)
	}
	if !strings.Contains(m.View(), "正在急停") {
		t.Errorf("进行中的提示缺失:\n%s", m.View())
	}
	if len(api.halts) != 0 {
		t.Fatal("命令执行前不应调用 API")
	}
	msgs := runCmd(cmd)
	if len(api.halts) != 1 || api.halts[0] != "halt" {
		t.Fatalf("API 调用 = %v，期望 [halt]", api.halts)
	}
	m, c2 := send(m, msgs...)
	v := m.View()
	if !strings.Contains(lineWith(t, v, "内核 v1", "刷新"), haltedText) || !strings.Contains(v, "已急停") || m.noticeErr {
		t.Errorf("急停成功后:\n%s", v)
	}
	if len(snapshots(c2)) != 1 {
		t.Error("急停返回后应重取快照核对")
	}
}

func TestHaltFailureKeepsStateAndSaysWhy(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.haltErr = errors.New("internal: 写审计失败")
	m, cmd := send(m, key("H"))
	m, _ = send(m, runCmd(cmd)...)
	v := m.View()
	if !strings.Contains(v, "急停失败: internal: 写审计失败") || strings.Contains(v, haltedText) || !m.noticeErr {
		t.Errorf("急停失败应提示原因且不改状态:\n%s", v)
	}
}

// TestHaltContractMismatchIsNotReportedAsSuccess 内核返回“未急停”的急停响应与契约矛盾：不能向用户报告成功。
func TestHaltContractMismatchIsNotReportedAsSuccess(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	api.haltState = &kernelv1.HaltState{Halted: false}
	m, cmd := send(m, key("H"))
	m, _ = send(m, runCmd(cmd)...)
	v := m.View()
	if !strings.Contains(v, "与操作不符") || strings.Contains(v, haltedText) || !m.noticeErr {
		t.Errorf("契约不符应报错而不是成功:\n%s", v)
	}
	// 空响应（缺少 halt）同样视为不符。
	api2, m2 := newLoaded(t)
	m2.api = &nilStateAPI{api2}
	m2, cmd = send(m2, key("H"))
	m2, _ = send(m2, runCmd(cmd)...)
	if !strings.Contains(m2.View(), "与操作不符") {
		t.Errorf("缺少状态的响应应报错:\n%s", m2.View())
	}
}

// nilStateAPI 的 Halt / Resume 成功但不带状态（服务端 bug 或新旧版本不一致）。
type nilStateAPI struct{ *fakeAPI }

func (nilStateAPI) Halt(_ context.Context, _ string) (*kernelv1.HaltState, error) { return nil, nil }

func TestHaltNotBlockedByRunningPluginOp(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, op := send(m, key("x")) // 停用插件可能要等 30 秒
	if op == nil || !m.opBusy {
		t.Fatal("前提：插件操作进行中")
	}
	m, cmd := send(m, key("H"))
	if cmd == nil {
		t.Fatal("插件操作进行中也必须能急停")
	}
	runCmd(cmd)
	if len(api.halts) != 1 {
		t.Errorf("急停应发出，调用 %v", api.halts)
	}
}

func TestResumeRequiresConfirmation(t *testing.T) {
	testsandbox.New(t)
	api, m := haltedAPITest(t)
	m, cmd := send(m, key("R"))
	if cmd != nil || !m.confirm {
		t.Fatalf("R 只进入确认态，不发请求：cmd=%v confirm=%v", cmd != nil, m.confirm)
	}
	v := m.View()
	if !strings.Contains(v, "确认解除急停？按 y 确认") || !strings.Contains(v, "y 确认解除急停") {
		t.Errorf("确认提示与快捷键栏:\n%s", v)
	}
	if !strings.Contains(v, haltedText) {
		t.Error("确认期间状态栏仍应显示急停")
	}
	if len(api.halts) != 0 {
		t.Fatal("确认之前不得调用 Resume")
	}
	m, cmd = send(m, key("y"))
	if cmd == nil || m.confirm || !strings.Contains(m.View(), "正在解除急停") {
		t.Fatalf("y 应发出解除请求：cmd=%v\n%s", cmd != nil, m.View())
	}
	msgs := runCmd(cmd)
	if len(api.halts) != 1 || api.halts[0] != "resume" {
		t.Fatalf("API 调用 = %v，期望 [resume]", api.halts)
	}
	m, _ = send(m, msgs...)
	v = m.View()
	if strings.Contains(v, haltedText) || !strings.Contains(v, "未急停") || !strings.Contains(v, "已解除急停") {
		t.Errorf("解除成功后:\n%s", v)
	}
}

// TestResumeCancelledByAnyOtherKey 只有小写 y 确认；其余任何键（含 Y、Enter、Esc、q、H、R）都取消且不发请求，Ctrl+C 仍退出。
func TestResumeCancelledByAnyOtherKey(t *testing.T) {
	testsandbox.New(t)
	others := map[string]tea.KeyMsg{"n": key("n"), "Y": key("Y"), "q": key("q"), "H": key("H"), "R": key("R"), "enter": keyType("enter"), "esc": keyType("esc"), "space": keyType("space")}
	for name, k := range others {
		t.Run(name, func(t *testing.T) {
			api, m := haltedAPITest(t)
			m, _ = send(m, key("R"))
			m, cmd := send(m, k)
			if cmd != nil || m.confirm || len(api.halts) != 0 {
				t.Fatalf("按 %s 应取消确认且不发请求：cmd=%v confirm=%v halts=%v", name, cmd != nil, m.confirm, api.halts)
			}
			if !strings.Contains(m.View(), "已取消，未解除急停") || !strings.Contains(m.View(), haltedText) {
				t.Errorf("取消后:\n%s", m.View())
			}
			// 取消后再按 y 没有任何效果。
			if _, cmd := send(m, key("y")); cmd != nil {
				t.Error("取消之后单独的 y 不应发请求")
			}
		})
	}
	t.Run("ctrl+c 退出", func(t *testing.T) {
		_, m := haltedAPITest(t)
		m, _ = send(m, key("R"))
		_, cmd := send(m, key("ctrl+c"))
		if cmd == nil {
			t.Fatal("确认态下 Ctrl+C 仍应退出")
		}
	})
}

func TestStrayYDoesNothing(t *testing.T) {
	testsandbox.New(t)
	api, m := haltedAPITest(t)
	m, cmd := send(m, key("y"))
	if cmd != nil || len(api.halts) != 0 {
		t.Errorf("没有按 R 时 y 不应解除急停：%v", api.halts)
	}
	_ = m
}

func TestResumeRefusedWhenNotApplicable(t *testing.T) {
	testsandbox.New(t)
	t.Run("当前未急停", func(t *testing.T) {
		api, m := newLoaded(t)
		m, cmd := send(m, key("R"))
		if cmd != nil || m.confirm || len(api.halts) != 0 || !strings.Contains(m.View(), "当前未急停，无需解除") {
			t.Errorf("cmd=%v confirm=%v\n%s", cmd != nil, m.confirm, m.View())
		}
	})
	t.Run("未连接", func(t *testing.T) {
		api, m := haltedAPITest(t)
		m, _ = send(m, watchEndMsg{link: m.link})
		m, cmd := send(m, key("R"))
		if cmd != nil || m.confirm || len(api.halts) != 0 || !strings.Contains(m.View(), "未连接，无法解除急停") {
			t.Errorf("断线时不应进入确认:\n%s", m.View())
		}
	})
	t.Run("急停状态未知", func(t *testing.T) {
		m := newModel(&fakeAPI{})
		m, cmd := send(m, key("R"))
		if cmd != nil || m.confirm {
			t.Error("没有任何状态来源时不应进入确认")
		}
	})
	t.Run("急停请求还没返回", func(t *testing.T) {
		api, m := haltedAPITest(t)
		m, _ = send(m, key("H"))
		m, cmd := send(m, key("R"))
		if cmd != nil || m.confirm || !strings.Contains(m.View(), "急停请求尚未完成") || len(api.halts) != 0 {
			t.Errorf("请求未返回时不应进入确认:\n%s", m.View())
		}
	})
}

// TestResumeConfirmInvalidatedByStateChange 等待确认期间状态变了：别的客户端已解除 → 确认自动取消；断线 → 确认作废，y 不发请求。
func TestResumeConfirmInvalidatedByStateChange(t *testing.T) {
	testsandbox.New(t)
	t.Run("别的客户端先解除", func(t *testing.T) {
		api, m := haltedAPITest(t)
		m, _ = send(m, key("R"))
		ev := haltEvent(false, "")
		ev.link = m.link
		m, _ = send(m, ev)
		if m.confirm {
			t.Fatal("急停已被解除，确认应自动取消")
		}
		if _, cmd := send(m, key("y")); cmd != nil || len(api.halts) != 0 {
			t.Error("确认取消后 y 不应发请求")
		}
	})
	t.Run("断线", func(t *testing.T) {
		api, m := haltedAPITest(t)
		m, _ = send(m, key("R"))
		m, _ = send(m, watchEndMsg{link: m.link})
		if m.confirm {
			t.Fatal("断线应作废确认")
		}
		if _, cmd := send(m, key("y")); cmd != nil || len(api.halts) != 0 {
			t.Error("断线后 y 不应发请求")
		}
	})
}

func TestResumeFailureKeepsHalted(t *testing.T) {
	testsandbox.New(t)
	api, m := haltedAPITest(t)
	api.haltErr = errors.New("unavailable: 连接被重置")
	m, _ = send(m, key("R"))
	m, cmd := send(m, key("y"))
	m, _ = send(m, runCmd(cmd)...)
	v := m.View()
	if !strings.Contains(v, "解除急停失败: unavailable: 连接被重置") || !strings.Contains(v, haltedText) {
		t.Errorf("解除失败应保持急停并说明原因:\n%s", v)
	}
	// 契约不符：Resume 返回仍是急停。
	api2, m2 := haltedAPITest(t)
	api2.haltState = &kernelv1.HaltState{Halted: true}
	m2, _ = send(m2, key("R"))
	m2, cmd = send(m2, key("y"))
	m2, _ = send(m2, runCmd(cmd)...)
	if !strings.Contains(m2.View(), "与操作不符") || !strings.Contains(m2.View(), haltedText) {
		t.Errorf("契约不符:\n%s", m2.View())
	}
}

// TestOutOfOrderHaltResults 先后两次请求的结果乱序返回：状态与提示只跟随最近一次请求，早到的旧结果不能覆盖它。
func TestOutOfOrderHaltResults(t *testing.T) {
	testsandbox.New(t)
	_, m := newLoaded(t)
	m, _ = send(m, key("H")) // seq 1
	m, _ = send(m, key("H")) // seq 2
	m, _ = send(m, haltMsg{seq: 2, state: &kernelv1.HaltState{Halted: true, Reason: "新"}})
	m, _ = send(m, haltMsg{seq: 1, err: errors.New("超时")}) // 旧请求晚到的失败
	v := m.View()
	if !strings.Contains(v, haltedText) || strings.Contains(v, "急停失败") || !strings.Contains(v, "已急停") {
		t.Errorf("旧请求的结果不应覆盖最近一次:\n%s", v)
	}
}

// TestHaltedKeysWorkEverywhere H / R 在任务面板里同样可用。
func TestHaltedKeysWorkInTaskPanel(t *testing.T) {
	testsandbox.New(t)
	api, m := newLoaded(t)
	m, _ = send(m, key("t"))
	_, cmd := send(m, key("H"))
	runCmd(cmd)
	if len(api.halts) != 1 {
		t.Errorf("任务面板里 H 应急停: %v", api.halts)
	}
}
