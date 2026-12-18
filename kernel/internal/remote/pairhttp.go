package remote

import (
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// pairPage 是配对确认页：只展示设备名与角色，按钮 POST 到当前地址（form 没有 action，令牌因此不出现在页面正文里）。
var pairPage = template.Must(template.New("pair").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>DuoHelm 设备配对</title>
<style>body{font:16px system-ui,sans-serif;max-width:28em;margin:3em auto;padding:0 1em}button{font:inherit;padding:.5em 1.2em}</style>
</head><body>
<h1>配对此浏览器</h1>
<p>设备名：<strong>{{.Name}}</strong><br>角色：<strong>{{.Role}}</strong></p>
<p>只在这是你刚刚在本机生成的配对链接时才继续。确认后此链接立即作废，本浏览器成为该角色的已配对设备。</p>
<form method="post"><button type="submit">确认配对</button></form>
</body></html>
`))

const messagePage = `<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>DuoHelm</title></head><body><p>%s</p></body></html>
`

// PairHandler 返回配对页处理器，应挂在 [PairPathPrefix]（"/pair/"）上，路径固定为 /pair/<token>：
//
//   - GET / HEAD：只渲染确认页，绝不消费令牌（聊天软件的链接预览会自动 GET 链接）；
//   - POST：兑换令牌，成功签发会话 Cookie 并 303 到 "/"；
//   - 其他方法 405。
//
// 令牌无效（含已过期、已使用）统一 404 并计一次失败；来源被锁定 429 并带 Retry-After；路径格式不对（不可能是有效令牌）404 且不计失败；
// 非 TLS 且本地地址不是回环的明文请求 403。响应带 no-store、no-referrer 与禁止嵌入的头，令牌不出现在响应正文与日志里。
func (a *Auth) PairHandler() http.Handler {
	return http.HandlerFunc(a.servePair)
}

func (a *Auth) servePair(w http.ResponseWriter, r *http.Request) {
	setPairHeaders(w)
	token, ok := strings.CutPrefix(r.URL.Path, PairPathPrefix)
	if !ok || !validBase64URLToken(token, PairTokenLen) {
		writeMessage(w, http.StatusNotFound, "链接无效、已过期或已使用。")
		return
	}
	if err := checkTransport(r); err != nil {
		writeMessage(w, http.StatusForbidden, "此地址不接受明文 HTTP 配对。")
		return
	}
	src := SourceKey(r.RemoteAddr)
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if wait, locked := a.limiter.Check(src); locked {
			writeLocked(w, wait)
			return
		}
		info, err := a.PreviewPairing(token)
		if err != nil {
			a.limiter.Fail(src)
			writeMessage(w, http.StatusNotFound, "链接无效、已过期或已使用。")
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			if err := pairPage.Execute(w, map[string]string{"Name": info.Name, "Role": string(info.Role)}); err != nil {
				a.log.Error("远程配对确认页渲染失败", "error", err)
			}
		}
	case http.MethodPost:
		sess, err := a.Redeem(r.Context(), token, r.RemoteAddr)
		var locked *LockedError
		switch {
		case errors.As(err, &locked):
			writeLocked(w, locked.RetryAfter)
		case errors.Is(err, ErrPairInvalid):
			writeMessage(w, http.StatusNotFound, "链接无效、已过期或已使用。")
		case err != nil:
			// 内部错误不回显细节（避免泄露路径与库内容）；令牌已作废，须重新生成。
			a.log.Error("远程配对兑换失败", "error", err)
			writeMessage(w, http.StatusInternalServerError, "配对失败，请在本机重新生成配对链接。")
		default:
			http.SetCookie(w, a.NewCookie(sess, r.TLS != nil))
			w.Header().Set("Location", "/")
			w.WriteHeader(http.StatusSeeOther)
		}
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		writeMessage(w, http.StatusMethodNotAllowed, "不支持的方法。")
	}
}

func setPairHeaders(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
}

func writeMessage(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(code)
	_, _ = w.Write([]byte(strings.Replace(messagePage, "%s", template.HTMLEscapeString(msg), 1)))
}

func writeLocked(w http.ResponseWriter, wait time.Duration) {
	secs := int((wait + time.Second - 1) / time.Second)
	if secs < 1 {
		secs = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	writeMessage(w, http.StatusTooManyRequests, "尝试过于频繁，已临时锁定，请稍后再试。")
}
