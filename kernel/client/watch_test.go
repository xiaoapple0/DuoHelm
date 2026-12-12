package client

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 看门狗：按时收到消息（含心跳）不触发；超过 90 秒没有任何消息触发 ErrStreamIdle。
func TestWatchdogHeartbeatKeepsStreamAlive(t *testing.T) {
	clock := newFakeClock()
	c, fk := dialFake(t, false, Options{Clock: clock})
	s := c.Watch(context.Background(), nil)
	defer func() { _ = s.Close() }()
	clock.waitTimers(t, 1, 1)

	// 60 秒时收到一条心跳：到期时刻顺延到 60+90 秒。
	clock.Advance(60 * time.Second)
	fk.events <- heartbeatEvent(1)
	if !s.Receive() {
		t.Fatalf("Receive = false: %v", s.Err())
	}
	// 越过最初的到期时刻（90 秒）：看门狗复核后发现有新消息，重新计时而不是取消流。
	clock.Advance(60 * time.Second)
	clock.waitTimers(t, 2, 1)
	fk.events <- heartbeatEvent(2)
	if !s.Receive() {
		t.Fatalf("按时收到过心跳，流不应被取消: %v", s.Err())
	}
	if errors.Is(s.Err(), ErrStreamIdle) {
		t.Fatal("按时收到心跳不应触发 ErrStreamIdle")
	}

	// 之后 90 秒没有任何消息：触发。
	clock.waitTimers(t, 2, 1)
	clock.Advance(StreamIdleTimeout)
	if s.Receive() {
		t.Fatal("空闲超时后流应结束")
	}
	if err := s.Err(); !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("Err = %v，期望 ErrStreamIdle", err)
	}
}

func TestWatchdogIdleFromStart(t *testing.T) {
	clock := newFakeClock()
	c, _ := dialFake(t, false, Options{Clock: clock})
	s := c.Watch(context.Background(), nil)
	defer func() { _ = s.Close() }()
	clock.waitTimers(t, 1, 1)
	clock.Advance(StreamIdleTimeout - time.Second)
	// 89 秒时不触发：定时器仍活跃。
	if _, active := clock.counts(); active != 1 {
		t.Fatalf("89 秒时定时器应仍活跃，活跃数 %d", active)
	}
	clock.Advance(time.Second)
	if s.Receive() {
		t.Fatal("90 秒无消息后流应结束")
	}
	if err := s.Err(); !errors.Is(err, ErrStreamIdle) {
		t.Fatalf("Err = %v，期望 ErrStreamIdle", err)
	}
}

// 调用方取消不是空闲；Close 停止看门狗（不留活跃定时器）且可重复调用。
func TestWatchCancelAndClose(t *testing.T) {
	clock := newFakeClock()
	c, _ := dialFake(t, false, Options{Clock: clock})
	ctx, cancel := context.WithCancel(context.Background())
	s := c.Watch(ctx, nil)
	clock.waitTimers(t, 1, 1)
	cancel()
	if s.Receive() {
		t.Fatal("取消后流应结束")
	}
	if err := s.Err(); err == nil || errors.Is(err, ErrStreamIdle) {
		t.Fatalf("调用方取消的 Err = %v，期望非 nil 且不是 ErrStreamIdle", err)
	}
	_ = s.Close()
	_ = s.Close()
	if _, active := clock.counts(); active != 0 {
		t.Errorf("Close 后不应留下活跃定时器，活跃数 %d", active)
	}
}

// 内核不可达时 Watch 的错误按“未运行”分类。
func TestWatchRefusedIsNotRunning(t *testing.T) {
	fk := startFakeKernel(t, false)
	dir := t.TempDir()
	writeState(t, dir, fk.srv.Listener.Addr().String())
	c, err := Dial(context.Background(), Options{DataDir: dir, ClientType: TypeTUI})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fk.srv.Close()
	s := c.Watch(context.Background(), nil)
	defer func() { _ = s.Close() }()
	if s.Receive() {
		t.Fatal("不应收到消息")
	}
	err = s.Err()
	if !errors.Is(err, ErrNotRunning) {
		t.Fatalf("err = %v，期望 ErrNotRunning", err)
	}
}
