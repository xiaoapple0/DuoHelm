package main

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	// Service 是探针唯一允许写入的密钥库服务名；探针不读取、不枚举任何其他条目。
	Service = "DuoHelm Probe P3"
	// AccountPrefix 是探针条目名（account / key）必须带的前缀（见 probes/README.md 的“钥匙串条目”约定）。
	AccountPrefix = "duohelm-probe-"
)

// ErrNotFound 是各候选适配器把“条目不存在”统一映射成的可区分错误；无法区分的候选会返回原始错误，检查项据此判 FAIL。
var ErrNotFound = errors.New("条目不存在")

// Store 是三个候选共用的最小接口：同一个服务名 Service 下，按 account 存取一个值。
type Store interface {
	Set(account string, value []byte) error
	Get(account string) ([]byte, error)
	Delete(account string) error
	// Close 释放连接等资源（可能为空操作）。
	Close() error
}

// Status 是一个检查项的判定。
type Status string

const (
	// StatusPass 表示候选满足该检查项。
	StatusPass Status = "PASS"
	// StatusFail 表示候选不满足该检查项（这是被记录的发现，不等于探针自身出错）。
	StatusFail Status = "FAIL"
	// StatusInfo 只记录数据，不判定。
	StatusInfo Status = "INFO"
	// StatusSkip 表示该检查项在当前平台 / 模式下不适用或无法运行，Detail 写明原因。
	StatusSkip Status = "SKIP"
)

// Result 是一个检查项的结果。
type Result struct {
	Candidate string `json:"candidate"`
	Mode      string `json:"mode"`
	Check     string `json:"check"`
	Status    Status `json:"status"`
	Detail    string `json:"detail"`
	// Harness 为 true 表示探针自身出了问题（清理失败、子进程异常退出等）；任何 Harness 失败都使探针非 0 退出。
	Harness bool `json:"harness,omitempty"`
}

// 条目名清单：全部以 AccountPrefix 开头。清理 / sweep 依赖这份固定清单（条目名不含随机后缀，崩溃后的残留也能被下一次运行清掉）。
const (
	accSize    = AccountPrefix + "size"
	accCRUD    = AccountPrefix + "crud"
	accUTF8    = AccountPrefix + "value-utf8"
	accBinary  = AccountPrefix + "value-binary"
	accCaseA   = AccountPrefix + "case-AbC"
	accCaseB   = AccountPrefix + "case-aBc"
	accLoad    = AccountPrefix + "load-"
	accUnavail = AccountPrefix + "unavail"
	loadCount  = 30
)

// nameCases 是中文与特殊字符的条目名用例。
var nameCases = []struct{ ID, Account string }{
	{"中文", AccountPrefix + "密钥-中文"},
	{"空格", AccountPrefix + "with space"},
	// 特殊字符逐个单独成例：某个字符让后端出错时，能从结果直接定位是哪一个。
	{"冒号斜杠", AccountPrefix + "a:b/c"},
	{"反斜杠", AccountPrefix + `a\b`},
	{"双引号", AccountPrefix + `a"b`},
	{"单引号", AccountPrefix + "a'b"},
	{"美元与百分号", AccountPrefix + "a$b%c"},
	{"与号与竖线", AccountPrefix + "a&b|c"},
	{"星号问号尖括号", AccountPrefix + "a*b?c<d>e"},
	{"等号分号逗号", AccountPrefix + "eq=semi;comma,dot."},
	{"表情", AccountPrefix + "emoji-🔑"},
	{"日文与重音", AccountPrefix + "ñ-é-日本語"},
	{"长名（200 字符）", AccountPrefix + strings.Repeat("x", 200)},
}

// allAccounts 返回探针可能写入过的全部条目名，供 sweep 使用。
func allAccounts() []string {
	out := []string{accSize, accCRUD, accUTF8, accBinary, accCaseA, accCaseB, accUnavail}
	for _, c := range nameCases {
		out = append(out, c.Account)
	}
	for i := 0; i < loadCount; i++ {
		out = append(out, fmt.Sprintf("%s%d", accLoad, i))
	}
	return out
}

// makeValue 生成恰好 n 字节、以 marker 开头的可打印 ASCII 值；n 小于 marker 长度时返回截断的 marker。
func makeValue(marker string, n int) []byte {
	if n <= len(marker) {
		return []byte(marker[:n])
	}
	b := make([]byte, 0, n)
	b = append(b, marker...)
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	for i := 0; len(b) < n; i++ {
		b = append(b, alphabet[i%len(alphabet)])
	}
	return b
}

// leakNeedles 返回在命令行 / 日志 / 错误信息里应当被视为“密钥值泄漏”的字节串：
// 值以 marker 开头，所以原文、base64（go-keyring 在 macOS 上先 base64 再传）与十六进制（go-keyring 的旧编码）三种形式的前缀都算。
// marker 长度需是 3 的倍数且从偏移 0 开始，保证 base64 前缀稳定。
func leakNeedles(marker string) []string {
	return []string{
		marker,
		base64.StdEncoding.EncodeToString([]byte(marker)),
		hex.EncodeToString([]byte(marker)),
	}
}

// containsLeak 判断 s 是否包含 marker 的任一形式。
func containsLeak(s, marker string) (string, bool) {
	for _, n := range leakNeedles(marker) {
		if n != "" && strings.Contains(s, n) {
			return n, true
		}
	}
	return "", false
}

// timeoutErr 表示操作超过了超时（挂起）。
type timeoutErr struct{ d time.Duration }

func (e timeoutErr) Error() string { return fmt.Sprintf("超过 %s 仍未返回（挂起）", e.d) }

func isTimeout(err error) bool {
	var t timeoutErr
	return errors.As(err, &t)
}

// callTimeout 在 goroutine 里运行 fn，超过 d 仍未返回就返回 timeoutErr。
// 超时后 goroutine 会被丢弃（进程结束时一并回收）：这正是探针要量化的“挂起”。
func callTimeout[T any](d time.Duration, fn func() (T, error)) (v T, elapsed time.Duration, err error) {
	type res struct {
		v   T
		err error
	}
	start := time.Now()
	done := make(chan res, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- res{err: fmt.Errorf("panic：%v", r)}
			}
		}()
		v, err := fn()
		done <- res{v, err}
	}()
	select {
	case r := <-done:
		return r.v, time.Since(start), r.err
	case <-time.After(d):
		return v, time.Since(start), timeoutErr{d: d}
	}
}

// withTimeout 是无返回值版本的 callTimeout。
func withTimeout(d time.Duration, fn func() error) (time.Duration, error) {
	_, el, err := callTimeout(d, func() (struct{}, error) { return struct{}{}, fn() })
	return el, err
}

// trackedStore 记录经它写入的 account，并给每个调用加超时、收集所有返回的错误文本，供泄漏检查使用。
type trackedStore struct {
	inner   Store
	timeout time.Duration
	written map[string]bool
	errs    []string
	hung    bool
}

func newTrackedStore(inner Store, timeout time.Duration) *trackedStore {
	return &trackedStore{inner: inner, timeout: timeout, written: map[string]bool{}}
}

func (t *trackedStore) record(err error) {
	if err != nil {
		t.errs = append(t.errs, err.Error())
		if isTimeout(err) {
			t.hung = true
		}
	}
}

func (t *trackedStore) Set(account string, value []byte) error {
	t.written[account] = true // 先登记：即使调用失败 / 超时，也要在清理时尝试删除
	_, err := withTimeout(t.timeout, func() error { return t.inner.Set(account, value) })
	t.record(err)
	return err
}

func (t *trackedStore) Get(account string) ([]byte, error) {
	v, _, err := callTimeout(t.timeout, func() ([]byte, error) { return t.inner.Get(account) })
	t.record(err)
	return v, err
}

func (t *trackedStore) Delete(account string) error {
	_, err := withTimeout(t.timeout, func() error { return t.inner.Delete(account) })
	t.record(err)
	return err
}

func (t *trackedStore) Close() error { return t.inner.Close() }
