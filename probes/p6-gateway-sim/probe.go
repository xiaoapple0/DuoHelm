package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// config 是探针的运行参数。
type config struct {
	repo      string        // 根模块目录
	duohelm   string        // duohelm 二进制；空则按 repo 构建
	gateway   string        // duohelm-gateway 二进制；空则按 repo 构建
	pluginDir string        // 被网关托管的 sim-echo 插件目录（须已 uv sync --frozen）
	workDir   string        // 工作目录；空则新建临时目录
	keep      bool          // 结束时保留工作目录
	latency   time.Duration // 模拟的额外往返时延
}

// probe 是一次探针运行的全部状态。
type probe struct {
	cfg  config
	rep  *report
	work string
	env  []string

	kernel *kernelProc
	gwA    *gateway // 与真实 duohelm daemon 配对，经代理 proxyA
	gwB    *gateway // 与假内核配对（场景 2、3、4、5），经代理 proxyB
	gwC    *gateway // 与假内核配对（场景 6），直连
	proxyA *proxy
	proxyB *proxy

	kB, kC  *fakeKernel    // 已与 gwB / gwC 配对的假内核
	sessB   *kernelSession // 场景 3 起经 proxyB 连到 gwB 的会话
	outage  outageState    // 场景 4 留给场景 5 的状态
	simPIDs map[int64]bool // sim-echo 在 Echo 响应里上报的 pid

	impostorDetail string // 场景 2.5 的说明

	mu       sync.Mutex
	tracked  []procInfo // 进程快照里记下的“应当在结束时消失”的进程
	sessions []*kernelSession
}

// 场景 4 与 5 之间传递的状态。
type outageState struct {
	backlog  chan backlogResult // 断网期间排队的积压请求的结果
	nBacklog int
	before   gwStatus // 积压请求发出前 gwB 的状态（拒收计数基线）
}

type backlogResult struct {
	err error
}

func (p *probe) ctx() context.Context { return context.Background() }

// track 记录进程，结束时必须消失。
func (p *probe) track(ps ...procInfo) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, n := range ps {
		dup := false
		for _, t := range p.tracked {
			if t.PID == n.PID && t.Cmd == n.Cmd {
				dup = true
				break
			}
		}
		if !dup {
			p.tracked = append(p.tracked, n)
		}
	}
}

// trackTree 记下 root 及其全部后代（先快照再过滤）。
func (p *probe) trackTree(name string, root int) (int, error) {
	all, err := takeSnapshot()
	if err != nil {
		return 0, fmt.Errorf("进程快照: %w", err)
	}
	var self []procInfo
	for _, pi := range all {
		if pi.PID == root {
			self = append(self, pi)
		}
	}
	desc := descendants(all, root)
	p.track(self...)
	p.track(desc...)
	return len(desc), nil
}

func (p *probe) addSession(s *kernelSession) *kernelSession {
	p.mu.Lock()
	p.sessions = append(p.sessions, s)
	p.mu.Unlock()
	return s
}

// startGateway 拉起一个真实 duohelm-gateway（托管真实 sim-echo），等到插件 ACTIVE。
func (p *probe) startGateway(name string) (*gateway, error) {
	g := &gateway{name: name, dataDir: filepath.Join(p.work, name+"-data"), bin: p.cfg.gateway, env: p.env}
	pr, err := startProc(name, filepath.Join(p.work, name+".log"), p.env, p.cfg.gateway,
		"--data-dir", g.dataDir, "serve", "--listen", "127.0.0.1:0", "--plugin-dir", p.cfg.pluginDir)
	if err != nil {
		return nil, err
	}
	g.proc = pr
	_, ok, last := waitFor(readyTimeout, func() (bool, string, error) {
		if pr.exited() {
			return false, "", fmt.Errorf("网关在就绪前退出: %v\n%s", pr.waitErr, pr.logTail(2000))
		}
		st, err := g.status()
		if err != nil {
			return false, "", err
		}
		g.status0 = st
		return st.pluginActive() && st.ListenAddr != "", fmt.Sprintf("plugins=%+v", st.Plugins), nil
	})
	if !ok {
		return nil, fmt.Errorf("网关 %s 在 %v 内没有就绪（%s）\n%s", name, readyTimeout, last, pr.logTail(2000))
	}
	if _, err := p.trackTree(name, pr.pid()); err != nil {
		return nil, err
	}
	return g, nil
}

// startDaemon 拉起真实 duohelm daemon（文件密钥库 + 口令文件），等到控制 API 就绪。
func (p *probe) startDaemon() error {
	kdir := filepath.Join(p.work, "kernel-data")
	plugins := filepath.Join(p.work, "kernel-plugins")
	pwDir := filepath.Join(p.work, "pw")
	if err := os.Mkdir(plugins, 0o755); err != nil {
		return err
	}
	if err := mkPrivateDir(pwDir); err != nil {
		return fmt.Errorf("创建口令目录: %w", err)
	}
	pw := filepath.Join(pwDir, "passphrase")
	if err := os.WriteFile(pw, []byte("p6 probe passphrase\n"), 0o600); err != nil {
		return err
	}
	pr, err := startProc("daemon", filepath.Join(p.work, "daemon.log"), p.env, p.cfg.duohelm,
		"daemon", "--plugins-dir", plugins, "--data-dir", kdir, "--secrets-backend", "file", "--secrets-passphrase-file", pw)
	if err != nil {
		return err
	}
	p.kernel = &kernelProc{bin: p.cfg.duohelm, dataDir: kdir, env: p.env, proc: pr}
	_, ok, last := waitFor(readyTimeout, func() (bool, string, error) {
		if pr.exited() {
			return false, "", fmt.Errorf("daemon 在就绪前退出: %v\n%s", pr.waitErr, pr.logTail(2000))
		}
		_, stderr, code, err := p.kernel.cli("status")
		return code == 0, fmt.Sprintf("exit=%d %s", code, strings.TrimSpace(stderr)), err
	})
	if !ok {
		return fmt.Errorf("daemon 在 %v 内没有就绪（%s）\n%s", readyTimeout, last, pr.logTail(2000))
	}
	_, err = p.trackTree("daemon", pr.pid())
	return err
}

// setup 构建 / 校验二进制并拉起全部角色。
func (p *probe) setup() error {
	p.env = isolatedEnv(p.work)
	if err := os.MkdirAll(filepath.Join(p.work, "bin"), 0o755); err != nil {
		return err
	}
	if p.cfg.duohelm == "" || p.cfg.gateway == "" {
		d, g, err := buildBinaries(p.cfg.repo, filepath.Join(p.work, "bin"))
		if err != nil {
			return err
		}
		if p.cfg.duohelm == "" {
			p.cfg.duohelm = d
		}
		if p.cfg.gateway == "" {
			p.cfg.gateway = g
		}
	}
	var err error
	if p.gwA, err = p.startGateway("gwA"); err != nil {
		return err
	}
	if p.gwB, err = p.startGateway("gwB"); err != nil {
		return err
	}
	if p.gwC, err = p.startGateway("gwC"); err != nil {
		return err
	}
	if p.proxyA, err = newProxy(p.gwA.status0.ListenAddr, p.cfg.latency); err != nil {
		return err
	}
	if p.proxyB, err = newProxy(p.gwB.status0.ListenAddr, p.cfg.latency); err != nil {
		return err
	}
	return p.startDaemon()
}

// teardownSessions 关闭假内核会话与代理（场景 7 之前调用）。
func (p *probe) teardownSessions() {
	p.mu.Lock()
	ss := p.sessions
	p.sessions = nil
	p.mu.Unlock()
	for _, s := range ss {
		s.close()
	}
	for _, px := range []*proxy{p.proxyA, p.proxyB} {
		if px != nil {
			px.Close()
		}
	}
}

// failureLogs 返回各进程日志末尾，供失败时诊断。
func (p *probe) failureLogs() string {
	var b strings.Builder
	add := func(pr *proc) {
		if pr != nil {
			fmt.Fprintf(&b, "=== %s（%s）===\n%s\n", pr.name, pr.logPath, pr.logTail(3000))
		}
	}
	for _, g := range []*gateway{p.gwA, p.gwB, p.gwC} {
		if g != nil {
			add(g.proc)
		}
	}
	if p.kernel != nil {
		add(p.kernel.proc)
	}
	return b.String()
}
