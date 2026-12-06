package main

// Python 服务端子进程的启动、就绪等待与停止。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

func isNotExist(err error) bool { return errors.Is(err, fs.ErrNotExist) }

// newToken 生成 32 字节随机会话 Token（Base64URL）。Token 只经环境变量交给子进程，绝不打印。
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// lockedBuffer 是并发安全的输出缓冲：exec 的拷贝协程写，主流程读。
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// serverProc 是一个运行中的 Python 服务端。
type serverProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *lockedBuffer
	stderr *lockedBuffer
	done   chan struct{} // 进程退出后关闭
	waitEr error         // done 关闭后可读
}

type serverConfig struct {
	python     string
	script     string
	transport  string
	endpoint   string
	readyFile  string
	token      string
	skipUnlink bool
}

// startServer 启动 Python 服务端。子进程环境继承当前环境（Windows 的 grpcio 需要 SYSTEMROOT 等变量），
// 但清除已有的 DUOHELM_ 变量，再注入本次会话的配置。
func startServer(cfg serverConfig) (*serverProc, error) {
	cmd := exec.Command(cfg.python, cfg.script)
	env := make([]string, 0, len(os.Environ())+6)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(strings.ToUpper(kv), "DUOHELM_") && !strings.HasPrefix(kv, "P1_") {
			env = append(env, kv)
		}
	}
	env = append(env,
		"DUOHELM_PLUGIN_TRANSPORT="+cfg.transport,
		"DUOHELM_PLUGIN_ENDPOINT="+cfg.endpoint,
		"DUOHELM_READY_FILE="+cfg.readyFile,
		"DUOHELM_SESSION_TOKEN="+cfg.token,
		"PYTHONDONTWRITEBYTECODE=1",
		"PYTHONUTF8=1",
	)
	if cfg.skipUnlink {
		env = append(env, "P1_SKIP_UNLINK=1")
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	s := &serverProc{cmd: cmd, stdin: stdin, stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, done: make(chan struct{})}
	cmd.Stdout, cmd.Stderr = s.stdout, s.stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("启动 %s 失败：%w", cfg.python, err)
	}
	go func() {
		s.waitEr = cmd.Wait()
		close(s.done)
	}()
	return s, nil
}

// errUnsupported 表示服务端明确报告“该传输在本平台不可用”（退出码 3 与 P1-UNSUPPORTED 标记）。
type errUnsupported struct{ reason string }

func (e *errUnsupported) Error() string { return e.reason }

// waitReady 轮询就绪文件，返回其中的端点。进程在就绪前退出时：带 P1-UNSUPPORTED 标记算“不支持”，其余算失败。
// Windows 上就绪文件可能因共享冲突短暂读失败，轮询自然重试。
func (s *serverProc) waitReady(ctx context.Context, readyFile string) (string, error) {
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if b, err := os.ReadFile(readyFile); err == nil && len(b) > 0 {
			return strings.TrimSpace(string(b)), nil
		}
		select {
		case <-s.done:
			// 进程已退出，再读一次就绪文件，避免“写完即退出”的竞态。
			if b, err := os.ReadFile(readyFile); err == nil && len(b) > 0 {
				return strings.TrimSpace(string(b)), nil
			}
			if msg := s.stderr.String(); strings.Contains(msg, "P1-UNSUPPORTED:") {
				i := strings.Index(msg, "P1-UNSUPPORTED:")
				return "", &errUnsupported{strings.TrimSpace(msg[i+len("P1-UNSUPPORTED:"):])}
			}
			return "", fmt.Errorf("服务端在就绪前退出（%v）；stderr：%s", s.waitEr, tail(s.stderr.String()))
		case <-ctx.Done():
			return "", fmt.Errorf("等待就绪文件超时：%w；stderr：%s", ctx.Err(), tail(s.stderr.String()))
		case <-tick.C:
		}
	}
}

// stop 通过关闭 stdin 请求优雅退出并等待；超时则强杀并返回错误。
func (s *serverProc) stop(timeout time.Duration) error {
	_ = s.stdin.Close()
	select {
	case <-s.done:
		if s.waitEr != nil {
			return fmt.Errorf("服务端退出码非 0：%v；stderr：%s", s.waitEr, tail(s.stderr.String()))
		}
		return nil
	case <-time.After(timeout):
		s.kill()
		return fmt.Errorf("服务端在 %v 内未优雅退出，已强杀", timeout)
	}
}

// kill 强杀并等待回收；可重复调用。
func (s *serverProc) kill() {
	select {
	case <-s.done:
		return
	default:
	}
	_ = s.cmd.Process.Kill()
	<-s.done
}

// envLine 返回服务端打印的 P1-ENV JSON（没有则为空）。
func (s *serverProc) envLine() string {
	for _, l := range strings.Split(s.stdout.String(), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(l), "P1-ENV "); ok {
			return rest
		}
	}
	return ""
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 600 {
		return "…" + s[len(s)-600:]
	}
	return s
}
