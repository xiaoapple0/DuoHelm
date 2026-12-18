package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"time"
)

// errImpostorAccepted 表示冒名服务端的握手成功了：客户端接受了不该接受的证书。
var errImpostorAccepted = errors.New("握手成功（客户端接受了冒名证书）")

// impostorRejected 起一个出示陌生证书的 TLS 服务端，让假内核按真实服务端指纹去连：
// 要求客户端的调用失败，并且服务端观察到握手被客户端中止（而不是被客户端接受）。
func (p *probe) impostorRejected(k *fakeKernel) bool {
	_, cert, err := newKernelCert()
	if err != nil {
		p.impostorDetail = "生成冒名证书: " + err.Error()
		return false
	}
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert,
	})
	if err != nil {
		p.impostorDetail = "监听: " + err.Error()
		return false
	}
	defer func() { _ = ln.Close() }()
	handshake := make(chan error, 8)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				tc, ok := c.(*tls.Conn)
				if !ok {
					handshake <- fmt.Errorf("不是 TLS 连接")
					return
				}
				if err := tc.Handshake(); err != nil {
					handshake <- err
					return
				}
				// 握手成功意味着客户端接受了冒名证书；再读一次看客户端是否发了应用数据。
				buf := make([]byte, 1)
				_, rerr := tc.Read(buf)
				handshake <- fmt.Errorf("%w: read=%v", errImpostorAccepted, rerr)
			}()
		}
	}()
	cfg, err := pinnedConfig(k.cert, k.serverFP)
	if err != nil {
		p.impostorDetail = "构造配置: " + err.Error()
		return false
	}
	callErr := statusCall(net.JoinHostPort("127.0.0.1", portOf(ln.Addr())), cfg)
	select {
	case herr := <-handshake:
		rejected := callErr != nil && !errors.Is(herr, errImpostorAccepted)
		p.impostorDetail = fmt.Sprintf("client err=%s | 服务端观察到: %s", errText(callErr), errText(herr))
		return rejected
	case <-time.After(10 * time.Second):
		p.impostorDetail = fmt.Sprintf("client err=%s | 服务端 10s 内没有观察到握手结果", errText(callErr))
		return false
	}
}

func portOf(a net.Addr) string {
	_, port, _ := net.SplitHostPort(a.String())
	return port
}
