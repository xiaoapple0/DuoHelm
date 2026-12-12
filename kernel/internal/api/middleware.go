package api

import (
	"context"
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
)

// 客户端类型。只有前四个是认识的值，缺失或其他值记为 [ClientUnknown]。
const (
	ClientCLI     = "cli"
	ClientTUI     = "tui"
	ClientDesktop = "desktop"
	ClientWeb     = "web"
	// ClientUnknown 是缺失或不认识的 DuoHelm-Client 头对应的客户端类型。
	ClientUnknown = "unknown"

	// ClientHeader 是客户端自报类型的请求头。
	ClientHeader = "DuoHelm-Client"
)

// ParseClient 把 DuoHelm-Client 头的取值规整为客户端类型：只接受 cli、tui、desktop、web（精确匹配），其他一律是 unknown。
// 它不拒绝请求，只影响审计里记录的 client 字段；客户端自报的类型不是安全边界。
func ParseClient(header string) string {
	switch header {
	case ClientCLI, ClientTUI, ClientDesktop, ClientWeb:
		return header
	}
	return ClientUnknown
}

type clientKey struct{}

// ClientFrom 返回请求 context 里的客户端类型；没有经过鉴权中间件的 context 返回 unknown。
func ClientFrom(ctx context.Context) string {
	if c, ok := ctx.Value(clientKey{}).(string); ok {
		return c
	}
	return ClientUnknown
}

// guard 是最外层的 HTTP 中间件，对所有路径与方法（含流）统一生效。顺序固定：Host → Origin → Bearer 鉴权。
func (s *Server) guard(next http.Handler) http.Handler {
	errWriter := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 防 DNS 重绑定：Host 只能是 127.0.0.1 / localhost / [::1] 加实际监听端口。r.Host 在 HTTP/2 下是 :authority。
		if !s.hosts[strings.ToLower(r.Host)] {
			s.log.Warn("控制 API 拒绝请求：Host 不在允许范围", "remote", r.RemoteAddr, "host", r.Host)
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		// 浏览器跨源请求一定带 Origin；CLI / TUI 不发送它。头存在（即使值为空）就拒绝。
		if _, present := r.Header["Origin"]; present {
			s.log.Warn("控制 API 拒绝请求：带有 Origin 头", "remote", r.RemoteAddr)
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if !s.authorized(r) {
			s.log.Warn("控制 API 鉴权失败", "remote", r.RemoteAddr, "path", r.URL.Path)
			err := connect.NewError(connect.CodeUnauthenticated, errors.New("缺少或无效的会话 Token"))
			if errWriter.IsSupported(r) {
				if werr := errWriter.Write(w, r, err); werr != nil {
					s.log.Warn("写鉴权失败响应出错", "err", werr)
				}
			} else {
				http.Error(w, "unauthenticated", http.StatusUnauthorized)
			}
			return
		}
		ctx := context.WithValue(r.Context(), clientKey{}, ParseClient(r.Header.Get(ClientHeader)))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// authorized 检查 Authorization: Bearer <token>：恰好一个头，方案不区分大小写，Token 经常量时间比较。
func (s *Server) authorized(r *http.Request) bool {
	vals := r.Header.Values("Authorization")
	if len(vals) != 1 {
		return false
	}
	const prefix = "bearer "
	v := vals[0]
	if len(v) <= len(prefix) || !strings.EqualFold(v[:len(prefix)], prefix) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(v[len(prefix):]), []byte(s.state.Token)) == 1
}
