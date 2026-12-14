package proxy

import (
	"encoding/json"
	"net/http"
)

// proxyError 是代理自己产生的错误（不是内核的响应）。它的字段都是固定文案：绝不带 Token、数据目录路径或底层错误文本。
type proxyError struct {
	status int
	code   string // Connect 错误码
	msg    string
}

func (e *proxyError) Error() string { return e.msg }

var (
	errNotAPIPath     = &proxyError{http.StatusNotFound, "not_found", "只代理 /api/ 下的请求"}
	errBadPath        = &proxyError{http.StatusBadRequest, "invalid_argument", "请求路径不合法"}
	errUpgrade        = &proxyError{http.StatusBadRequest, "invalid_argument", "不支持协议升级"}
	errBodyTooLarge   = &proxyError{http.StatusRequestEntityTooLarge, "resource_exhausted", "请求体过大"}
	errBodyUnreadable = &proxyError{http.StatusBadRequest, "invalid_argument", "请求体读取失败"}
	errNoTarget       = &proxyError{http.StatusServiceUnavailable, "unavailable", "内核未连接"}
	errBadTarget      = &proxyError{http.StatusInternalServerError, "internal", "代理目标不合规，已拒绝转发"}
	errUpstreamDown   = &proxyError{http.StatusBadGateway, "unavailable", "内核不可用"}
	errRecoveryFailed = &proxyError{http.StatusBadGateway, "unavailable", "内核不可用，自动恢复未成功"}
	errRetryStream    = &proxyError{http.StatusBadGateway, "unavailable", "内核已恢复，请重新发起请求"}
)

// writeError 写出 Connect 风格的 JSON 错误（{"code": ..., "message": ...}）。
func writeError(w http.ResponseWriter, e *proxyError) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(e.status)
	_ = json.NewEncoder(w).Encode(struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}{e.code, e.msg})
}
