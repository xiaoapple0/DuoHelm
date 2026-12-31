package main

import (
	"fmt"
	"math/rand/v2"
	"net"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// 本文件是测试取回环端口的统一入口。
//
// 不用端口 0 取号：监听 :0 拿到的是系统动态端口段里的端口，关闭后到 daemon 监听之前，别的进程监听 :0 或发起出站连接
// 都从同一段分配，可能把它抢走。所以固定从 20000–31999 取号：Linux 默认动态段从 32768 开始，Windows 与 macOS 从 49152
// 开始，系统默认不会把这段自动分给其他进程。
//
// 残余窗口：其他进程显式使用同一端口，或系统动态段被改到与本范围重叠时，仍可能被抢占。另外，试监听未必能发现已占用的
// 端口：Windows 上别的进程监听 0.0.0.0:P 时，127.0.0.1:P 仍能监听成功，所以试监听前先拨号一次；拨号超时内没有应答的
// 监听者仍会漏过。
//
// probes/p10-remote-web/phases.go 的 freePort 是同一规则的另一份实现（探针是独立模块，不能导入根模块），
// 改这里要同步改那边。

const (
	freePortMin  = 20000
	freePortMax  = 31999
	freePortSpan = freePortMax - freePortMin + 1
)

// portCursor 在进程内递增取候选；起点随机，降低多个 worktree 同时跑测试时撞号的概率。
var portCursor atomic.Uint64

func init() { portCursor.Store(rand.Uint64N(freePortSpan)) }

// portAnswers 报告 addr 上是否已有监听者应答。是变量，以便测试确定性地构造“能连通但也能监听”。
var portAnswers = func(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

// listenFree 在 host 的固定端口范围内找一个空闲端口，返回仍在监听的监听器。
func listenFree(host string) (net.Listener, error) {
	// host 不在本机时在这里立即报错：不必试满整个范围，也不会向它拨号。
	check, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return nil, err
	}
	_ = check.Close()
	var lastErr error
	for range freePortSpan { // 最多试完整个范围一轮：Windows 可能有成片的保留端口
		addr := net.JoinHostPort(host, strconv.Itoa(freePortMin+int(portCursor.Add(1)%freePortSpan)))
		if portAnswers(addr) {
			lastErr = fmt.Errorf("%s 上已有监听", addr)
			continue
		}
		ln, err := net.Listen("tcp", addr)
		if err == nil {
			return ln, nil
		}
		lastErr = err
	}
	return nil, fmt.Errorf("%s 的 %d–%d 端口全部不可用，最后一次: %w", host, freePortMin, freePortMax, lastErr)
}

// listenLoopback 返回一个仍在监听的回环监听器，关闭由调用方负责。
func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	ln, err := listenFree("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// freePort 返回一个当前空闲的回环端口（先监听再关闭；残余窗口见文件开头）。
func freePort(t *testing.T) int {
	t.Helper()
	ln := listenLoopback(t)
	port := ln.Addr().(*net.TCPAddr).Port
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return port
}

func stubPortAnswers(t *testing.T, f func(addr string) bool) {
	t.Helper()
	old := portAnswers
	portAnswers = f
	t.Cleanup(func() { portAnswers = old })
}

func TestFreePortRangeAndUnique(t *testing.T) {
	seen := map[int]bool{}
	for range 100 {
		p := freePort(t)
		if p < 20000 || p > 31999 { // 字面量：锁定范围本身，不跟着常量走
			t.Fatalf("freePort = %d，应在 20000–31999 内", p)
		}
		if seen[p] {
			t.Fatalf("freePort 重复返回 %d", p)
		}
		seen[p] = true
	}
}

// 拨号检查桩成“无人应答”，单独验证试监听会跳过被占用的端口。
func TestFreePortSkipsBusy(t *testing.T) {
	stubPortAnswers(t, func(string) bool { return false })
	busy := listenLoopback(t)
	defer func() { _ = busy.Close() }()
	held := busy.Addr().(*net.TCPAddr).Port
	portCursor.Add(^uint64(0)) // 退回一格：下一个候选正是被占住的端口
	if p := freePort(t); p == held {
		t.Fatalf("freePort 返回了被占住的端口 %d", p)
	}
}

// 能连通的候选即使可以监听也要跳过（别的进程监听通配地址时会这样）。
func TestFreePortSkipsAnswering(t *testing.T) {
	first := freePort(t)
	next := loopAddr(freePortMin + (first-freePortMin+1)%freePortSpan)
	stubPortAnswers(t, func(addr string) bool { return addr == next })
	if p := freePort(t); loopAddr(p) == next {
		t.Fatalf("freePort 返回了已有监听者应答的 %s", next)
	}
}

func TestPortAnswers(t *testing.T) {
	ln := listenLoopback(t)
	defer func() { _ = ln.Close() }()
	addr := ln.Addr().String()
	eventually(t, 10*time.Second, "正在监听的端口有应答", func() bool { return portAnswers(addr) })
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	refused(t, addr)
	if portAnswers(addr) {
		t.Errorf("%s 已关闭，不应报告有应答", addr)
	}
}

// TEST-NET-3 的地址本机没有：立即返回错误，而不是拨号或试满整个范围。
func TestListenFreeReportsError(t *testing.T) {
	dials := 0
	stubPortAnswers(t, func(string) bool { dials++; return false })
	ln, err := listenFree("203.0.113.77")
	if err == nil {
		_ = ln.Close()
		t.Fatal("在本机没有的地址上监听应失败")
	}
	if dials != 0 {
		t.Errorf("地址不在本机时不应拨号，实际 %d 次", dials)
	}
}
