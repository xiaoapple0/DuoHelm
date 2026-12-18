package main

import (
	"io"
	"net"
	"testing"
	"time"
)

// echoServer 在回环上启动一个回显服务器，返回地址；测试结束时关闭。
func echoServer(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { defer func() { _ = c.Close() }(); _, _ = io.Copy(c, c) }()
		}
	}()
	t.Cleanup(func() { _ = ln.Close(); <-done })
	return ln.Addr().String()
}

// roundTrip 经 addr 发 1 字节并等回显，返回耗时。
func roundTrip(t *testing.T, c net.Conn) time.Duration {
	t.Helper()
	start := time.Now()
	if _, err := c.Write([]byte{'x'}); err != nil {
		t.Fatalf("写: %v", err)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 1)
	if _, err := io.ReadFull(c, buf); err != nil {
		t.Fatalf("读: %v", err)
	}
	return time.Since(start)
}

func TestProxyAddsRoundTripDelay(t *testing.T) {
	target := echoServer(t)
	p, err := newProxy(target, 100*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if rtt := roundTrip(t, c); rtt < 100*time.Millisecond {
		t.Errorf("往返 %v，应至少多出 100ms 的模拟延迟", rtt)
	}
}

func TestProxyNoDelayIsFast(t *testing.T) {
	target := echoServer(t)
	p, err := newProxy(target, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if rtt := roundTrip(t, c); rtt > 2*time.Second {
		t.Errorf("无延迟往返 %v 过长", rtt)
	}
}

func TestProxyPreservesOrderAndLargeData(t *testing.T) {
	target := echoServer(t)
	p, err := newProxy(target, 20*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	want := make([]byte, 300*1024)
	for i := range want {
		want[i] = byte(i * 7)
	}
	go func() { _, _ = c.Write(want) }()
	got := make([]byte, len(want))
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatal(err)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("第 %d 字节不一致：数据乱序或丢失", i)
		}
	}
}

func TestProxyCutClosesLiveConnectionsAndRefusesNewOnes(t *testing.T) {
	target := echoServer(t)
	p, err := newProxy(target, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	roundTrip(t, c) // 先确认已建立并能转发

	p.Cut()

	// 已建立的连接必须被关闭：读到 EOF / 错误，而不是超时。
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.Read(make([]byte, 1)); err == nil {
		t.Fatal("断网后已建立的连接仍可读到数据")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("断网后已建立的连接没有被关闭（读超时）")
	}

	// 断网期间新连接即使被接受也立即被关闭，不能转发任何数据。
	c2, err := net.Dial("tcp", p.Addr())
	if err == nil {
		defer func() { _ = c2.Close() }()
		_, _ = c2.Write([]byte{'y'})
		_ = c2.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, rerr := c2.Read(make([]byte, 1))
		if n != 0 || rerr == nil {
			t.Fatalf("断网期间新连接转发了数据：n=%d err=%v", n, rerr)
		}
		if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
			t.Fatal("断网期间新连接没有被关闭（读超时）")
		}
	}

	// 恢复后新连接正常转发。
	p.Restore()
	c3, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c3.Close() }()
	roundTrip(t, c3)
}

func TestProxyCloseWaitsForGoroutines(t *testing.T) {
	target := echoServer(t)
	p, err := newProxy(target, 10*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	roundTrip(t, c)
	done := make(chan struct{})
	go func() { p.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 没有在 5 秒内返回（转发协程泄漏）")
	}
}

func TestNewProxyRejectsNegativeRTT(t *testing.T) {
	if _, err := newProxy("127.0.0.1:1", -time.Second); err == nil {
		t.Fatal("负的 rtt 应被拒绝")
	}
}
