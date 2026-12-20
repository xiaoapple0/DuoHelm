// Package pluginipc 是内核与插件之间的本机通信传输层与一次性会话 Token 鉴权。
// 传输方案取自探针 P1（probes/p1-local-ipc/README.md）经 Maintainer 确认的结论：三平台统一使用回环 TCP
// （127.0.0.1 随机端口 + 会话 Token + 就绪文件交换端口）；UDS 是已实测的备选传输，本包同样实现并测试，
// 由调用方经 [Transport] 选择。本包是纯 Go（无 CGO）。
//
// # 通信角色与对称构件
//
// M1 只落地方向 1（内核 → 插件）：插件是 gRPC Server，内核是 gRPC Client。后续“插件 → 内核平台服务（PluginHost）”
// 采用独立的本机 gRPC 服务端点（内核经环境变量注入地址并复用同一会话 Token），而不是在单条双向流上自造 RPC 复用层。
// 因此监听、端点校验与 Token 鉴权拦截器都被做成 Client / Server 对称可复用的构件，本包不含任何业务服务，也不实现 PluginHost：
//
//   - 监听：[Listen]；服务端：[NewServer]（装好服务端校验器）；
//   - 客户端：[Dial]（受控拨号 + 客户端拦截器）；
//   - 端点校验：[ValidateEndpoint]；
//   - 内核侧一次启动会话（私有目录 + Token + 环境变量 + 就绪文件 + 建连）：[Session]。
//
// # 环境变量注入契约
//
// 内核启动插件时经 [Session.Env] 注入下列四个变量（变量名以 DUOHELM_ 开头，与 internal/testsandbox 的环境清理兼容）：
//
//   - DUOHELM_PLUGIN_TRANSPORT：“uds”或“tcp”；
//   - DUOHELM_PLUGIN_ENDPOINT：UDS 时为内核在私有目录（POSIX 0700 / Windows 受保护 DACL）里分配的短路径 socket，TCP 时为 127.0.0.1:0；
//   - DUOHELM_READY_FILE：私有目录里尚不存在的就绪文件路径。插件绑定监听完成后先在同目录写临时文件
//     （POSIX 权限 0600；Windows 上靠私有目录受保护 DACL 的继承获得同样的隔离，另有会话 Token），再原子重命名
//     （os.replace）到该路径，内核因此不会读到半截或空文件；
//   - DUOHELM_SESSION_TOKEN：crypto/rand 生成的 32 字节（256-bit）随机 Token（Base64URL 无填充），每次启动轮换，
//     严禁写入任何日志或错误信息（见 [Token]）。
//
// # 解释器环境变量
//
// 拉起插件的 Python 解释器进程时，内核 supervisor 与网关 host 统一经 [InterpreterEnv] 设置 PYTHONUNBUFFERED=1、PYTHONUTF8=1 与
// PYTHONDONTWRITEBYTECODE=1（禁写 __pycache__：安装目录可保持只读，macOS .app 的代码签名封印不被运行期写入破坏）。
//
// # 安全边界与已知限制
//
//   - 内核读取就绪文件后先严格校验端点（UDS 必须严格等于内核分配的路径；TCP 必须严格是 127.0.0.1:<1..65535>），
//     校验失败在拨号前返回 [ErrInvalidEndpoint]，不会发送任何数据（包括 Token）。
//   - gRPC target 一律是 passthrough:/// 前缀，避免 grpc.NewClient 默认触发 dns resolver；拨号一律经 internal/netguard。
//   - 回环 TCP 端口同机任何进程都能连接，鉴权完全依赖会话 Token；服务端只能绑定 127.0.0.1。
//     浏览器经 DNS rebinding 访问 localhost 端口的场景未实测，未带有效 Token 的请求在拦截器处被拒绝，不会进入业务逻辑。
//   - 传输是明文（insecure）：不提供机密性与对端身份认证，只靠 Token 做访问控制；跨机通道（mTLS 等）不在本包范围。
//   - 私有目录的访问控制：POSIX 上校验权限恰为 0700 且属主是当前用户；Windows 没有 POSIX 权限位，改为创建时一步设置受保护的
//     DACL（当前用户与 SYSTEM 完全控制、对子对象可继承，UDS 文件与就绪文件靠继承获得隔离），并校验实际生效的 DACL 只允许当前用户、
//     SYSTEM 与 Administrators（见 internal/winacl）。两个平台都没有 SO_PEERCRED 之类的对端身份校验，端点之后的访问控制靠会话 Token。
//   - 服务端被强杀后 socket 与就绪文件会残留，内核必须调用 [Session.Close] 删除整个私有目录，不能依赖服务端清理。
//   - 本包不依赖 proctree 与 supervisor（等待就绪时用调用方传入的“进程已退出”通道解耦）。
package pluginipc

import (
	"errors"
	"fmt"
)

// 注入给插件进程的环境变量名。
const (
	EnvTransport    = "DUOHELM_PLUGIN_TRANSPORT"
	EnvEndpoint     = "DUOHELM_PLUGIN_ENDPOINT"
	EnvReadyFile    = "DUOHELM_READY_FILE"
	EnvSessionToken = "DUOHELM_SESSION_TOKEN"
)

// Transport 是本机传输方式。
type Transport string

const (
	TransportUDS Transport = "uds"
	TransportTCP Transport = "tcp"
)

// TCPListenEndpoint 是 TCP 传输下注入给插件的监听端点：只绑回环，端口由 OS 分配，实际端口经就绪文件交回。
const TCPListenEndpoint = "127.0.0.1:0"

// MaxUDSPathLen 是 UDS 路径长度的安全上限：sun_path 在 macOS 上限 104 字节、Linux 与 Windows 上限 108 字节，预留余量。
const MaxUDSPathLen = 96

var (
	// ErrInvalidEndpoint 表示端点不满足严格校验（非回环、格式异常、与内核分配的路径不符、路径过长等）。
	// 它在拨号前返回，与 netguard.ErrNotLoopback（拨号层的第二道防线）区分。
	ErrInvalidEndpoint = errors.New("pluginipc: 端点不合法")
	// ErrInvalidReadyFile 表示就绪文件不是普通文件、为空、过大或内容异常。
	ErrInvalidReadyFile = errors.New("pluginipc: 就绪文件不合法")
	// ErrPluginExited 表示等待就绪文件期间，调用方通知插件进程已退出且没有留下就绪文件。
	ErrPluginExited = errors.New("pluginipc: 插件进程在就绪前已退出")
	// ErrSocketPathTooLong 表示所有候选目录下的 UDS socket 路径都超过 [MaxUDSPathLen]。
	ErrSocketPathTooLong = errors.New("pluginipc: UDS socket 路径超过安全长度上限")
	// ErrUnsafeDir 表示私有目录不满足“非符号链接 / 目录联接、仅本人可访问”（POSIX 上权限恰为 0700 且属主为当前用户；Windows 上实际生效的 DACL 只允许当前用户、SYSTEM 与 Administrators）。
	ErrUnsafeDir = errors.New("pluginipc: 私有目录不安全")
	// ErrInvalidToken 表示会话 Token 为空或格式不符。
	ErrInvalidToken = errors.New("pluginipc: 会话 Token 无效")
)

// ParseTransport 解析传输名；未知取值是错误，不会回退到某个默认值。
func ParseTransport(s string) (Transport, error) {
	switch t := Transport(s); t {
	case TransportUDS, TransportTCP:
		return t, nil
	}
	return "", fmt.Errorf("pluginipc: 未知传输 %q（只支持 %q 与 %q）", s, TransportUDS, TransportTCP)
}

// network 是 net 包与 netguard 使用的网络名。
func (t Transport) network() (string, error) {
	switch t {
	case TransportTCP:
		return "tcp", nil
	case TransportUDS:
		return "unix", nil
	}
	return "", fmt.Errorf("pluginipc: 未知传输 %q", string(t))
}
