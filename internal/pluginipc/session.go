package pluginipc

import (
	"context"
	"fmt"
	"strings"

	"google.golang.org/grpc"
)

// envNames 是本包注入的全部变量名。
var envNames = []string{EnvTransport, EnvEndpoint, EnvReadyFile, EnvSessionToken}

// Session 是内核侧“一次插件启动”的本机通信会话：私有目录、一次性 Token、注入的环境变量与就绪文件。
// 每次（重）启动都应创建新的 Session，Token 因此每次轮换；进程退出后必须 [Session.Close]。
// 它持有的 Token 是 [Token] 类型，用 fmt 打印 Session 不会泄露明文。
type Session struct {
	transport Transport
	dir       *PrivateDir
	token     Token
	endpoint  string // 注入给插件的端点：UDS 为分配的 socket 路径，TCP 为 127.0.0.1:0
}

// NewSession 在 runtimeDir 下（UDS 路径过长时按 [NewPrivateDir] 回退）创建私有目录并生成新的会话 Token。
func NewSession(t Transport, runtimeDir string) (*Session, error) {
	tok, err := NewToken()
	if err != nil {
		return nil, err
	}
	dir, err := NewPrivateDir(runtimeDir, t)
	if err != nil {
		return nil, err
	}
	s := &Session{transport: t, dir: dir, token: tok, endpoint: TCPListenEndpoint}
	if t == TransportUDS {
		s.endpoint = dir.SocketPath()
	}
	return s, nil
}

// Transport 返回传输方式。
func (s *Session) Transport() Transport { return s.transport }

// Dir 返回私有目录。
func (s *Session) Dir() *PrivateDir { return s.dir }

// Token 返回会话 Token（仅用于需要把同一 Token 交给 PluginHost 端点的场景；它自身不会被打印出明文）。
func (s *Session) Token() Token { return s.token }

// Env 返回启动插件进程要用的环境变量：base 里已有的同名变量（不区分大小写——Windows 的环境变量名不区分大小写，
// 重复项取哪一个是歧义的）先被剔除，再追加本会话的四个变量。含 Token，调用方不得把结果写入日志。
func (s *Session) Env(base []string) []string {
	out := make([]string, 0, len(base)+len(envNames))
	for _, kv := range base {
		name, _, _ := strings.Cut(kv, "=")
		if !isSessionEnvName(name) {
			out = append(out, kv)
		}
	}
	return append(out,
		EnvTransport+"="+string(s.transport),
		EnvEndpoint+"="+s.endpoint,
		EnvReadyFile+"="+s.dir.ReadyFilePath(),
		EnvSessionToken+"="+s.token.Reveal(),
	)
}

func isSessionEnvName(name string) bool {
	for _, n := range envNames {
		if strings.EqualFold(name, n) {
			return true
		}
	}
	return false
}

// WaitReady 等待就绪文件并返回已通过 [ValidateEndpoint] 校验的端点；校验失败返回 [ErrInvalidEndpoint]。
func (s *Session) WaitReady(ctx context.Context, w ReadyWait) (string, error) {
	ep, err := WaitReadyFile(ctx, s.dir.ReadyFilePath(), w)
	if err != nil {
		return "", err
	}
	if err := ValidateEndpoint(s.transport, ep, s.endpoint); err != nil {
		return "", err
	}
	return ep, nil
}

// Dial 等待就绪文件、校验端点后建连（见 [Dial]）。任何校验失败都发生在拨号之前。
func (s *Session) Dial(ctx context.Context, w ReadyWait) (*grpc.ClientConn, error) {
	ep, err := s.WaitReady(ctx, w)
	if err != nil {
		return nil, err
	}
	conn, err := Dial(DialConfig{Transport: s.transport, Endpoint: ep, AllocatedPath: s.endpoint, Token: s.token})
	if err != nil {
		return nil, fmt.Errorf("pluginipc: 建连: %w", err)
	}
	return conn, nil
}

// Close 删除私有目录（socket 与就绪文件一并清除），可重复调用。
func (s *Session) Close() error { return s.dir.Close() }
