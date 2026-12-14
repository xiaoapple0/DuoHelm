package admin

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"

	"connectrpc.com/connect"
)

// guard 是最外层的 HTTP 中间件，对所有路径与方法统一生效。顺序固定：Host → Origin → Bearer 鉴权。
// 日志里只记录远端地址、Host 与路径，不记录任何请求头的值（Authorization 里是 Token）。
func (s *Server) guard(next http.Handler) http.Handler {
	errWriter := connect.NewErrorWriter()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 防 DNS 重绑定：Host 只能是 127.0.0.1 / localhost / [::1] 加实际监听端口。r.Host 在 HTTP/2 下是 :authority。
		if !s.hosts[strings.ToLower(r.Host)] {
			s.log.Warn("网关管理服务拒绝请求：Host 不在允许范围", "remote", r.RemoteAddr, "host", r.Host)
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		// 浏览器跨源请求一定带 Origin；CLI 不发送它。头存在（即使值为空）就拒绝。
		if _, present := r.Header["Origin"]; present {
			s.log.Warn("网关管理服务拒绝请求：带有 Origin 头", "remote", r.RemoteAddr)
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		if !s.authorized(r) {
			s.log.Warn("网关管理服务鉴权失败", "remote", r.RemoteAddr, "path", r.URL.Path)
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
		next.ServeHTTP(w, r)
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
