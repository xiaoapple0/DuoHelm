package main

import (
	"errors"
	"net"
	"sync"
	"time"
)

// proxy 是进程内的 TCP 代理：把 127.0.0.1 上的监听端口转发到目标地址，并模拟网络。
//
//   - 延迟：每个方向各延迟 rtt/2，所以一次往返恰好多出 rtt（数据按到达顺序排队，到点才写出，不降低吞吐）；
//   - 彻底断网（[proxy.Cut]）：立刻关闭全部已建立的连接，之后新到的连接被接受后立即关闭，直到 [proxy.Restore]。
//     只切断网络，不碰两端进程。
//
// 代理只是探针的测试设施：它自己拨号目标地址（探针不是产品代码，不经 netguard / egress）。
type proxy struct {
	ln     net.Listener
	target string
	half   time.Duration // 单方向延迟

	mu     sync.Mutex
	cut    bool
	conns  map[net.Conn]struct{}
	closed bool

	wg sync.WaitGroup
}

// newProxy 在 127.0.0.1:0 上开始监听并转发到 target，rtt 是模拟的额外往返时延（0 表示不加延迟）。
func newProxy(target string, rtt time.Duration) (*proxy, error) {
	if rtt < 0 {
		return nil, errors.New("rtt 不能为负数")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &proxy{ln: ln, target: target, half: rtt / 2, conns: map[net.Conn]struct{}{}}
	p.wg.Add(1)
	go p.acceptLoop()
	return p, nil
}

// Addr 返回代理的监听地址（host:port）。
func (p *proxy) Addr() string { return p.ln.Addr().String() }

// Cut 模拟网络彻底断开：关闭全部已建立的连接，并在 Restore 之前关闭一切新连接。
func (p *proxy) Cut() {
	p.mu.Lock()
	p.cut = true
	conns := p.snapshotLocked()
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// Restore 模拟网络恢复：之后新到的连接正常转发。
func (p *proxy) Restore() {
	p.mu.Lock()
	p.cut = false
	p.mu.Unlock()
}

// Close 停止监听、关闭全部连接并等待所有转发协程退出。
func (p *proxy) Close() {
	p.mu.Lock()
	p.closed = true
	conns := p.snapshotLocked()
	p.mu.Unlock()
	_ = p.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}

func (p *proxy) snapshotLocked() []net.Conn {
	out := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		out = append(out, c)
	}
	return out
}

// track 登记一条连接；代理已关闭或处于断网状态时返回 false（调用方应关闭连接）。
func (p *proxy) track(cs ...net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed || p.cut {
		return false
	}
	for _, c := range cs {
		p.conns[c] = struct{}{}
	}
	return true
}

func (p *proxy) untrack(cs ...net.Conn) {
	p.mu.Lock()
	for _, c := range cs {
		delete(p.conns, c)
	}
	p.mu.Unlock()
}

func (p *proxy) acceptLoop() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return // 监听器已关闭
		}
		p.wg.Add(1)
		go p.serve(c)
	}
}

func (p *proxy) serve(client net.Conn) {
	defer p.wg.Done()
	defer func() { _ = client.Close() }()
	// 先登记再拨号：断网判定与登记在同一把锁里，Cut 之后到达的连接一定被拒绝，Cut 之前登记的一定被 Cut 关闭。
	if !p.track(client) {
		return
	}
	defer p.untrack(client)
	server, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		return
	}
	defer func() { _ = server.Close() }()
	if !p.track(server) {
		return
	}
	defer p.untrack(server)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); pump(server, client, p.half) }()
	go func() { defer wg.Done(); pump(client, server, p.half) }()
	wg.Wait()
}

type chunk struct {
	data []byte
	at   time.Time
}

// pump 把 src 读到的数据延迟 delay 后写入 dst，任一端出错或关闭时关闭两端并返回。
func pump(dst, src net.Conn, delay time.Duration) {
	queue := make(chan chunk, 4096)
	go func() {
		defer close(queue)
		buf := make([]byte, 32*1024)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				queue <- chunk{data: append([]byte(nil), buf[:n]...), at: time.Now().Add(delay)}
			}
			if err != nil {
				return
			}
		}
	}()
	for c := range queue {
		if wait := time.Until(c.at); wait > 0 {
			time.Sleep(wait)
		}
		if _, err := dst.Write(c.data); err != nil {
			break
		}
	}
	// 读端结束或写端失败：关闭两端，让另一个方向的 pump 也退出。
	_ = dst.Close()
	_ = src.Close()
	for range queue { //nolint:revive // 排空，让读协程不会阻塞在满队列上
	}
}
