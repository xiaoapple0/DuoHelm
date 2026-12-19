package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

// 本文件是假内核的“二次验证 / Passkey / 事件流 / 密钥库”部分，同样按设计建模，mut 里的名字打开具体缺陷：
//
//	二次验证：reauth-open reauth-token-reusable reauth-any-action reauth-any-device readonly-redeem code-reusable
//	Passkey：passkey-bad-sig-ok challenge-reusable rpid-ignored origin-ignored uv-ignored signcount-ignored passkey-survives-revoke
//	事件流：stream-silent stream-no-heartbeat stream-seq-skip
//	密钥库：unlock-no-reauth ro-can-unlock wrong-pass-ok unlock-noop no-unlock-audit pair-ignores-lock locked-blocks-halt
//	重启与进程：restart-forgets-devices new-ca leak-pass no-secrets-file both-flags-ok missing-cred-ok
//	页面：no-viewport no-media-query

type fakeTok struct {
	dev, action string
	used        bool
}

type fakePending struct{ dev, kind string }

type fakeCred struct {
	dev   string
	id    []byte
	pub   *ecdsa.PublicKey
	count uint32
}

type fakeSecrets struct {
	supported, locked, fileExists bool
	pass                          string
}

type reauth struct {
	codes map[string]bool
	toks  map[string]*fakeTok
	chal  map[string]*fakePending
	creds []*fakeCred
	subs  []chan bool
	sec   fakeSecrets
	audit []string

	issuedCodes []string // 发过的确认码（泄露扫描用）
}

func (r *reauth) init() {
	r.codes, r.toks, r.chal = map[string]bool{}, map[string]*fakeTok{}, map[string]*fakePending{}
}

// ---- 页面 ----

func (f *fakeKernel) static(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/styles.css" {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		css := "body{margin:0}"
		if !f.m("no-media-query") {
			css += "@media (max-width: 640px){body{font-size:14px}}"
		}
		_, _ = w.Write([]byte(css))
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	meta := `<meta name="viewport" content="width=device-width, initial-scale=1">`
	if f.m("no-viewport") {
		meta = ""
	}
	_, _ = w.Write([]byte("<!doctype html><html><head>" + meta + "</head></html>"))
}

// ---- 事件流 ----

func (f *fakeKernel) emitHalt(halted bool) {
	for _, ch := range f.subs {
		select {
		case ch <- halted:
		default:
		}
	}
}

// watch 是 WatchEvents：开始推送前放掉全局锁（流可能持续很久），退出时摘掉订阅。
func (f *fakeKernel) watch(w http.ResponseWriter, r *http.Request, unlock func()) {
	// 先读完请求体：net/http 只有在请求体读到 EOF 之后才监听客户端断开，不读则 r.Context() 永远不会因断开而取消。
	_, _ = io.Copy(io.Discard, r.Body)
	ch := make(chan bool, 64)
	f.subs = append(f.subs, ch)
	unlock()
	defer func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.subs = slices.DeleteFunc(f.subs, func(c chan bool) bool { return c == ch })
	}()
	w.Header().Set("Content-Type", connectStream)
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	flush := func() {
		if fl != nil {
			fl.Flush()
		}
	}
	flush()
	seq := 0
	next := func() int {
		seq++
		if f.m("stream-seq-skip") && seq == 2 {
			seq++
		}
		return seq
	}
	write := func(payload string) bool {
		_, err := w.Write(frame(0, payload))
		flush()
		return err == nil
	}
	tick := time.NewTicker(f.hbEvery)
	defer tick.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case h := <-ch:
			if f.m("stream-silent") {
				continue
			}
			if !write(fmt.Sprintf(`{"event":{"seq":"%d","topic":"kernel.halt","haltChanged":{"halt":{"halted":%t}}}}`, next(), h)) {
				return
			}
		case <-tick.C:
			if f.m("stream-no-heartbeat") {
				continue
			}
			if !write(fmt.Sprintf(`{"event":{"seq":"%d","topic":"kernel.heartbeat","heartbeat":{}}}`, next())) {
				return
			}
		}
	}
}

// ---- 二次验证 ----

func denyReason(w http.ResponseWriter, status int, code, reason string) {
	jsonReply(w, status, map[string]string{"code": code, "message": "x", "reason": reason})
}

// reauthOK 核验高危调用的授权令牌：存在、未使用、绑定本设备与本动作；通过即消耗。不通过时写 403 与提示头并返回 false。
func (f *fakeKernel) reauthOK(w http.ResponseWriter, r *http.Request, d *fakeDev, action string) bool {
	if f.m("reauth-open") {
		return true
	}
	tok := r.Header.Get(reauthTokenHeader)
	t := f.toks[tok]
	switch {
	case tok == "" || t == nil,
		t.used && !f.m("reauth-token-reusable"),
		t.dev != d.id && !f.m("reauth-any-device"),
		t.action != action && !f.m("reauth-any-action"):
		w.Header().Set(reauthRequiredHeader, "required")
		denyReason(w, http.StatusForbidden, "permission_denied", "reauth_required")
		return false
	}
	t.used = true
	return true
}

func (f *fakeKernel) issue(d *fakeDev, action string) map[string]string {
	tok := randToken(32)
	f.toks[tok] = &fakeTok{dev: d.id, action: action}
	return map[string]string{"token": tok, "action": action, "expiresAtNs": "1"}
}

func hostName(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		return r.Host
	}
	return h
}

func (f *fakeKernel) passkeyReason(r *http.Request) string {
	if net.ParseIP(hostName(r)) != nil {
		return "ip_host"
	}
	return ""
}

func (f *fakeKernel) credsOf(dev string) []*fakeCred {
	var out []*fakeCred
	for _, c := range f.creds {
		if c.dev == dev {
			out = append(out, c)
		}
	}
	return out
}

func readJSON(r *http.Request, v any) bool {
	b, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	return err == nil && json.Unmarshal(b, v) == nil
}

func (f *fakeKernel) own(w http.ResponseWriter, r *http.Request, d *fakeDev, method string) {
	switch method {
	case "GetSession":
		pk := map[string]any{"available": true, "rpId": hostName(r), "registered": len(f.credsOf(d.id))}
		if reason := f.passkeyReason(r); reason != "" {
			pk = map[string]any{"available": false, "reason": reason, "hint": "改用域名访问，或在本机运行 duohelm remote confirm-code 取确认码"}
		}
		jsonReply(w, http.StatusOK, map[string]any{
			"device": map[string]string{"deviceId": d.id, "role": d.role}, "listenNonLoopback": f.nonLoop,
			"riskNotice": map[bool]string{true: "风险", false: ""}[f.nonLoop && !f.m("no-risk-notice")],
			"secrets":    map[string]any{"supported": f.sec.supported, "locked": f.sec.locked, "backend": "file"},
			"passkey":    pk,
		})
	case "RedeemConfirmCode":
		var req struct{ Action, Code string }
		if !readJSON(r, &req) || (req.Action != actResume && req.Action != actUnlock) {
			denyReason(w, http.StatusBadRequest, "invalid_argument", "bad_request")
			return
		}
		if d.role != "admin" && !f.m("readonly-redeem") {
			denyReason(w, http.StatusForbidden, "permission_denied", "role_not_allowed")
			return
		}
		if !f.codes[req.Code] {
			denyReason(w, http.StatusForbidden, "permission_denied", "confirm_code_invalid")
			return
		}
		if !f.m("code-reusable") {
			delete(f.codes, req.Code)
		}
		jsonReply(w, http.StatusOK, f.issue(d, req.Action))
	case "BeginRegistration":
		if d.role != "admin" {
			denyReason(w, http.StatusForbidden, "permission_denied", "role_not_allowed")
			return
		}
		if reason := f.passkeyReason(r); reason != "" {
			denyReason(w, http.StatusBadRequest, "failed_precondition", reason)
			return
		}
		ch := randToken(32)
		f.chal[ch] = &fakePending{dev: d.id, kind: "create"}
		jsonReply(w, http.StatusOK, map[string]string{"challenge": ch, "rpId": hostName(r), "origin": "https://" + r.Host})
	case "FinishRegistration":
		f.finishRegistration(w, r, d)
	case "BeginAssertion":
		var req struct{ Action string }
		if d.role != "admin" || !readJSON(r, &req) || (req.Action != actResume && req.Action != actUnlock) {
			denyReason(w, http.StatusForbidden, "permission_denied", "role_not_allowed")
			return
		}
		if reason := f.passkeyReason(r); reason != "" {
			denyReason(w, http.StatusBadRequest, "failed_precondition", reason)
			return
		}
		cs := f.credsOf(d.id)
		if len(cs) == 0 {
			denyReason(w, http.StatusBadRequest, "failed_precondition", "no_passkey")
			return
		}
		var ids []string
		for _, c := range cs {
			ids = append(ids, b64(c.id))
		}
		ch := randToken(32)
		f.chal[ch] = &fakePending{dev: d.id, kind: req.Action}
		jsonReply(w, http.StatusOK, map[string]any{"challenge": ch, "rpId": hostName(r), "action": req.Action, "allowCredIds": ids})
	case "FinishAssertion":
		f.finishAssertion(w, r, d)
	case "UnlockSecrets":
		f.unlock(w, r, d)
	default:
		deny(w, http.StatusNotFound, "not_found")
	}
}

// ---- 最小 CBOR（只够解析认证器的 attestation object 与 COSE_Key） ----

type cborReader struct {
	b   []byte
	err error
}

func (c *cborReader) take(n int) []byte {
	if n < 0 || n > len(c.b) {
		c.err = errors.New("cbor 数据被截断")
		return nil
	}
	out := c.b[:n]
	c.b = c.b[n:]
	return out
}

func (c *cborReader) item() any {
	h := c.take(1)
	if c.err != nil {
		return nil
	}
	major, ai := h[0]>>5, int(h[0]&31)
	n := ai
	switch ai {
	case 24:
		if b := c.take(1); c.err == nil {
			n = int(b[0])
		}
	case 25:
		if b := c.take(2); c.err == nil {
			n = int(binary.BigEndian.Uint16(b))
		}
	default:
		if ai > 24 {
			c.err = errors.New("cbor 长度编码不支持")
		}
	}
	if c.err != nil {
		return nil
	}
	switch major {
	case 0:
		return int64(n)
	case 1:
		return -1 - int64(n)
	case 2:
		return append([]byte{}, c.take(n)...)
	case 3:
		return string(c.take(n))
	case 5:
		m := map[any]any{}
		for range n {
			k := c.item()
			m[k] = c.item()
			if c.err != nil {
				return nil
			}
		}
		return m
	}
	c.err = fmt.Errorf("cbor 主类型 %d 不支持", major)
	return nil
}

func decodeCBOR(b []byte) (any, []byte, error) {
	c := &cborReader{b: b}
	v := c.item()
	return v, c.b, c.err
}

// parseAttested 解析 authenticatorData 里的 attested credential data：返回凭据 ID 与公钥。
func parseAttested(ad []byte) (id []byte, pub *ecdsa.PublicKey, err error) {
	if len(ad) < 55 || ad[32]&flagAT == 0 {
		return nil, nil, errors.New("authenticatorData 没有 attested credential data")
	}
	n := int(binary.BigEndian.Uint16(ad[53:55]))
	if len(ad) < 55+n {
		return nil, nil, errors.New("凭据 ID 被截断")
	}
	id = ad[55 : 55+n]
	v, _, err := decodeCBOR(ad[55+n:])
	m, ok := v.(map[any]any)
	if err != nil || !ok || m[int64(1)] != int64(2) || m[int64(3)] != int64(-7) || m[int64(-1)] != int64(1) {
		return nil, nil, errors.New("COSE_Key 不是 ES256 / P-256")
	}
	x, okx := m[int64(-2)].([]byte)
	y, oky := m[int64(-3)].([]byte)
	if !okx || !oky {
		return nil, nil, errors.New("COSE_Key 缺坐标")
	}
	pub, err = ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		return nil, nil, errors.New("COSE_Key 不是 P-256 曲线上的点")
	}
	return id, pub, nil
}

func (f *fakeKernel) consumeChallenge(ch, dev, kind string) bool {
	p := f.chal[ch]
	if p == nil || p.dev != dev || p.kind != kind {
		return false
	}
	if !f.m("challenge-reusable") {
		delete(f.chal, ch)
	}
	return true
}

// clientData 解析 clientDataJSON，核对类型与挑战（单次），返回 origin。
func (f *fakeKernel) clientData(raw []byte, typ, dev, kind string) (origin string, ok bool) {
	var cd struct{ Type, Challenge, Origin string }
	if json.Unmarshal(raw, &cd) != nil || cd.Type != typ || !f.consumeChallenge(cd.Challenge, dev, kind) {
		return "", false
	}
	return cd.Origin, true
}

func (f *fakeKernel) finishRegistration(w http.ResponseWriter, r *http.Request, d *fakeDev) {
	var req struct{ AttestationObject, ClientDataJSON string }
	fail := func() { denyReason(w, http.StatusBadRequest, "invalid_argument", "registration_invalid") }
	if d.role != "admin" || !readJSON(r, &req) {
		fail()
		return
	}
	ao, err1 := decodeB64(req.AttestationObject)
	cdj, err2 := decodeB64(req.ClientDataJSON)
	if err1 != nil || err2 != nil {
		fail()
		return
	}
	origin, ok := f.clientData(cdj, "webauthn.create", d.id, "create")
	v, _, err := decodeCBOR(ao)
	m, isMap := v.(map[any]any)
	if !ok || err != nil || !isMap || origin != "https://"+r.Host {
		fail()
		return
	}
	ad, _ := m["authData"].([]byte)
	id, pub, err := parseAttested(ad)
	if err != nil || !slices.Equal(ad[:32], rpIDHash(hostName(r))) || ad[32]&(flagUP|flagUV) != flagUP|flagUV {
		fail()
		return
	}
	f.creds = append(f.creds, &fakeCred{dev: d.id, id: id, pub: pub})
	jsonReply(w, http.StatusOK, map[string]string{"credId": b64(id)})
}

func decodeB64(s string) ([]byte, error) { return decodeChallenge(s) }

func (f *fakeKernel) finishAssertion(w http.ResponseWriter, r *http.Request, d *fakeDev) {
	var req struct{ Action, CredID, AuthenticatorData, ClientDataJSON, Signature string }
	if d.role != "admin" || !readJSON(r, &req) || (req.Action != actResume && req.Action != actUnlock) {
		denyReason(w, http.StatusForbidden, "permission_denied", "role_not_allowed")
		return
	}
	ad, e1 := decodeB64(req.AuthenticatorData)
	cdj, e2 := decodeB64(req.ClientDataJSON)
	sig, e3 := decodeB64(req.Signature)
	cid, e4 := decodeB64(req.CredID)
	if e1 != nil || e2 != nil || e3 != nil || e4 != nil || len(ad) < 37 {
		denyReason(w, http.StatusBadRequest, "invalid_argument", "bad_request")
		return
	}
	origin, ok := f.clientData(cdj, "webauthn.get", d.id, req.Action)
	if !ok {
		denyReason(w, http.StatusBadRequest, "invalid_argument", "challenge_invalid")
		return
	}
	invalid := func() { denyReason(w, http.StatusForbidden, "permission_denied", "passkey_invalid") }
	var cred *fakeCred
	for _, c := range f.creds {
		if slices.Equal(c.id, cid) && (c.dev == d.id || f.m("passkey-survives-revoke")) {
			cred = c
		}
	}
	if cred == nil {
		invalid()
		return
	}
	if origin != "https://"+r.Host && !f.m("origin-ignored") {
		invalid()
		return
	}
	if !slices.Equal(ad[:32], rpIDHash(hostName(r))) && !f.m("rpid-ignored") {
		invalid()
		return
	}
	if ad[32]&flagUP == 0 || (ad[32]&flagUV == 0 && !f.m("uv-ignored")) {
		invalid()
		return
	}
	cdh := sha256.Sum256(cdj)
	digest := sha256.Sum256(append(slices.Clone(ad), cdh[:]...))
	if !ecdsa.VerifyASN1(cred.pub, digest[:], sig) && !f.m("passkey-bad-sig-ok") {
		invalid()
		return
	}
	count := binary.BigEndian.Uint32(ad[33:37])
	if (count != 0 || cred.count != 0) && count <= cred.count && !f.m("signcount-ignored") {
		invalid()
		return
	}
	cred.count = count
	jsonReply(w, http.StatusOK, f.issue(d, req.Action))
}

// ---- 密钥库解锁 ----

func (f *fakeKernel) unlock(w http.ResponseWriter, r *http.Request, d *fakeDev) {
	if d.role != "admin" {
		if !f.m("ro-can-unlock") {
			deny(w, http.StatusForbidden, "permission_denied")
			return
		}
	} else if !f.m("unlock-no-reauth") && !f.reauthOK(w, r, d, actUnlock) {
		return
	}
	if !f.sec.supported {
		denyReason(w, http.StatusPreconditionFailed, "failed_precondition", "not_supported")
		return
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), octetType) {
		denyReason(w, http.StatusBadRequest, "invalid_argument", "bad_request")
		return
	}
	pass, _ := io.ReadAll(io.LimitReader(r.Body, 1<<14))
	switch {
	case !f.sec.locked:
		denyReason(w, http.StatusConflict, "already_exists", "already_unlocked")
	case string(pass) != f.sec.pass && !f.m("wrong-pass-ok"):
		f.audit = append(f.audit, "remote.security")
		denyReason(w, http.StatusBadRequest, "invalid_argument", "bad_passphrase")
	default:
		if !f.m("unlock-noop") {
			f.sec.locked = false
		}
		if !f.m("no-unlock-audit") {
			f.audit = append(f.audit, "secrets.lock_state", "remote.security")
		}
		jsonReply(w, http.StatusOK, map[string]bool{"locked": false})
	}
}

func (f *fakeKernel) auditJSON() map[string]any {
	recs := []map[string]string{{"seq": "1", "action": "kernel.start"}}
	for i, a := range f.audit {
		recs = append(recs, map[string]string{"seq": fmt.Sprint(i + 2), "action": a})
	}
	return map[string]any{"records": recs}
}

// ---- control 的新增部分（本机一侧） ----

func (f *fakeKernel) ConfirmCode() (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	code := randToken(6) // 8 个字符
	f.codes[code] = true
	f.issuedCodes = append(f.issuedCodes, code)
	return code, nil
}

func (f *fakeKernel) GatewayPairProbe() (bool, string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	locked := f.sec.supported && f.sec.locked && !f.m("pair-ignores-lock")
	return locked, "fake", nil
}

// ---- host：同一个假内核上的“重启” ----

type fakeHost struct{ f *fakeKernel }

func (h fakeHost) Boot(mode bootMode, pass string) (control, time.Duration, error) {
	f := h.f
	f.mu.Lock()
	defer f.mu.Unlock()
	switch mode {
	case modeCredential:
		f.sec = fakeSecrets{pass: pass, fileExists: !f.m("no-secrets-file")}
	default:
		f.sec.supported, f.sec.locked = true, true // 口令来自磁盘上已有的 secrets.enc，重启后仍是同一个
		if f.m("restart-forgets-devices") {
			f.devs = nil
		}
	}
	return f, time.Millisecond, nil
}

func (h fakeHost) Stop() error { return nil }

func (h fakeHost) SecretsFileExists() bool {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	return h.f.sec.fileExists
}

func (h fakeHost) Log() string {
	h.f.mu.Lock()
	defer h.f.mu.Unlock()
	if h.f.m("leak-pass") {
		return "daemon log passphrase=" + h.f.sec.pass
	}
	return "daemon log"
}

func (h fakeHost) BothFlags() (int, string, error) {
	if h.f.m("both-flags-ok") {
		return 0, "", nil
	}
	return 2, "--secrets-deferred-unlock 与 --secrets-passphrase-file 不能同时使用", nil
}

func (h fakeHost) MissingCredential() (int, string, error) {
	if h.f.m("missing-cred-ok") {
		return 0, "", nil
	}
	return 1, "打开口令文件失败", nil
}

var _ host = fakeHost{}
