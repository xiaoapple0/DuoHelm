package main

import (
	"io"
	"log/slog"
	"testing"
)

type fakeWindows struct {
	created, raised, hidden int
	last                    *managedWindow
}

func (f *fakeWindows) ctl(mode string) *windowCtl {
	return &windowCtl{
		closeMode: mode,
		log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		create: func() (*managedWindow, error) {
			f.created++
			f.last = &managedWindow{raise: func() { f.raised++ }, hide: func() { f.hidden++ }}
			return f.last, nil
		},
	}
}

func TestWindowCtlShowIgnoredUntilEnabled(t *testing.T) {
	f := &fakeWindows{}
	c := f.ctl(closeDestroy)
	c.Show() // 第二实例转交早于外壳就绪
	if f.created != 0 {
		t.Fatal("Enable 之前不应创建窗口")
	}
	c.Enable()
	c.Show()
	c.Show()
	if f.created != 1 || f.raised != 1 {
		t.Errorf("created=%d raised=%d，want 1/1：已有窗口应只前置不重建", f.created, f.raised)
	}
}

func TestWindowCtlDestroyThenRecreate(t *testing.T) {
	f := &fakeWindows{}
	c := f.ctl(closeDestroy)
	c.Enable()
	c.Show()
	first := f.last
	if c.closing(first) {
		t.Fatal("destroy 模式必须放行关窗，窗口才会连同 WebView 被销毁")
	}
	c.Show() // 点托盘 / 第二实例转交
	if f.created != 2 || f.last == first {
		t.Errorf("销毁后应重建窗口: created=%d", f.created)
	}
	// 已销毁窗口迟到的关闭钩子不得清掉新窗口的登记。
	c.closing(first)
	c.Show()
	if f.created != 2 {
		t.Errorf("旧窗口的迟到钩子破坏了新窗口登记: created=%d", f.created)
	}
}

func TestWindowCtlHideMode(t *testing.T) {
	f := &fakeWindows{}
	c := f.ctl(closeHide)
	c.Enable()
	c.Show()
	if !c.closing(f.last) || f.hidden != 1 {
		t.Fatalf("hide 模式应取消关闭并隐藏: hidden=%d", f.hidden)
	}
	c.Show()
	if f.created != 1 || f.raised != 1 {
		t.Errorf("hide 模式唤醒应复用窗口: created=%d raised=%d", f.created, f.raised)
	}
}

func TestWindowCtlQuitLetsEveryCloseThrough(t *testing.T) {
	for _, mode := range []string{closeDestroy, closeHide} {
		f := &fakeWindows{}
		c := f.ctl(mode)
		c.Enable()
		c.Show()
		c.BeginQuit()
		if c.closing(f.last) || f.hidden != 0 {
			t.Errorf("%s：退出时 WindowClosing 必须放行，否则 app.Quit 被自己的钩子拦住", mode)
		}
		c.Show()
		if f.created != 1 {
			t.Errorf("%s：退出开始后不得再创建窗口", mode)
		}
	}
}
