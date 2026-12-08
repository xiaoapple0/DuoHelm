package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/99designs/keyring"
	gokeyring "github.com/zalando/go-keyring"
)

// Candidate 是一个待实测的系统密钥库方案。
type Candidate struct {
	// ID 是命令行与报告里的短名。
	ID string
	// Title 是人类可读的名字（含库路径与版本）。
	Title string
	// Open 打开该候选在当前平台的存储；返回的 info 描述实际用到的后端（用于报告）。
	// 当前平台没有可用后端时返回 *UnsupportedError。
	Open func(ctx context.Context) (s Store, info string, err error)
}

// UnsupportedError 表示候选在当前平台、当前构建条件（CGO_ENABLED=0）下没有可用实现，Reason 写明原因。
type UnsupportedError struct{ Reason string }

func (e *UnsupportedError) Error() string { return e.Reason }

func candidates() []Candidate {
	return []Candidate{
		{ID: "keyring99", Title: "github.com/99designs/keyring v1.2.2", Open: openKeyring99},
		{ID: "gokeyring", Title: "github.com/zalando/go-keyring v0.2.8", Open: openGoKeyring},
		{ID: "native", Title: "自研薄封装（Windows advapi32 / Linux godbus Secret Service / macOS 仅评估）", Open: openNative},
	}
}

func findCandidate(id string) (Candidate, bool) {
	for _, c := range append(candidates(), testCandidates...) {
		if c.ID == id {
			return c, true
		}
	}
	return Candidate{}, false
}

// ---- 候选 1：99designs/keyring ----

type keyring99Store struct{ ring keyring.Keyring }

func openKeyring99(_ context.Context) (Store, string, error) {
	var want keyring.BackendType
	switch runtime.GOOS {
	case "windows":
		want = keyring.WinCredBackend
	case "darwin":
		want = keyring.KeychainBackend
	case "linux":
		want = keyring.SecretServiceBackend
	default:
		return nil, "", &UnsupportedError{Reason: "本探针只评估 windows / darwin / linux"}
	}
	available := keyring.AvailableBackends()
	info := fmt.Sprintf("目标后端 %s；本构建可用后端 %v", want, available)
	// 只允许单一系统后端：不让 Open 静默退回 file（会向终端要口令）或 pass（依赖外部命令）。
	ring, err := keyring.Open(keyring.Config{
		ServiceName:     Service,
		AllowedBackends: []keyring.BackendType{want},
		WinCredPrefix:   Service,
		// 显式用 login 集合；否则 Secret Service 后端会按 ServiceName 创建一个新集合（需要交互设置口令）。
		LibSecretCollectionName: libsecretCollection(),
	})
	if err != nil {
		if errors.Is(err, keyring.ErrNoAvailImpl) {
			return nil, info, &UnsupportedError{Reason: fmt.Sprintf("目标后端 %s 在本构建下不可用（%v）；本构建可用后端 %v", want, err, available)}
		}
		return nil, info, err
	}
	return &keyring99Store{ring: ring}, info, nil
}

func (s *keyring99Store) Set(account string, value []byte) error {
	return s.ring.Set(keyring.Item{Key: account, Data: value, Label: Service})
}

func (s *keyring99Store) Get(account string) ([]byte, error) {
	it, err := s.ring.Get(account)
	if err != nil {
		if errors.Is(err, keyring.ErrKeyNotFound) {
			return nil, fmt.Errorf("%w（原始错误：%v）", ErrNotFound, err)
		}
		return nil, err
	}
	return it.Data, nil
}

func (s *keyring99Store) Delete(account string) error {
	err := s.ring.Remove(account)
	if errors.Is(err, keyring.ErrKeyNotFound) {
		return fmt.Errorf("%w（原始错误：%v）", ErrNotFound, err)
	}
	return err
}

func (s *keyring99Store) Close() error { return nil }

// ---- 候选 2：zalando/go-keyring ----

type goKeyringStore struct{}

func openGoKeyring(_ context.Context) (Store, string, error) {
	switch runtime.GOOS {
	case "windows", "darwin", "linux":
	default:
		return nil, "", &UnsupportedError{Reason: "本探针只评估 windows / darwin / linux"}
	}
	return goKeyringStore{}, "windows=wincred（syscall）/ darwin=/usr/bin/security 命令行 / linux=godbus Secret Service", nil
}

func (goKeyringStore) Set(account string, value []byte) error {
	return gokeyring.Set(Service, account, string(value))
}

func (goKeyringStore) Get(account string) ([]byte, error) {
	v, err := gokeyring.Get(Service, account)
	if err != nil {
		if errors.Is(err, gokeyring.ErrNotFound) {
			return nil, fmt.Errorf("%w（原始错误：%v）", ErrNotFound, err)
		}
		return nil, err
	}
	return []byte(v), nil
}

func (goKeyringStore) Delete(account string) error {
	err := gokeyring.Delete(Service, account)
	if errors.Is(err, gokeyring.ErrNotFound) {
		return fmt.Errorf("%w（原始错误：%v）", ErrNotFound, err)
	}
	return err
}

func (goKeyringStore) Close() error { return nil }

// ---- 候选 3：自研薄封装（实现见 native_*.go） ----

func openNative(ctx context.Context) (Store, string, error) { return openNativeStore(ctx) }

// defaultOpTimeout 是单次密钥库调用的默认超时。
const defaultOpTimeout = 10 * time.Second

// shorten 截断过长的错误文本，避免报告被淹没。
func shorten(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// testCandidates 只由测试填充（见 main_test.go 的 registerTestCandidates）：内存假候选，用来离线验证编排与检查逻辑。
var testCandidates []Candidate

// libsecretCollection 返回 99designs/keyring 的 Secret Service 后端使用的集合名：默认 login（桌面会话的默认集合）；
// 一次性 runner 上若只能用 session 集合（无 UI 时 gnome-keyring 创建不了 login 钥匙环），由工作流经 P3_KEYRING99_COLLECTION 指定。
func libsecretCollection() string {
	if v := os.Getenv("P3_KEYRING99_COLLECTION"); v != "" {
		return v
	}
	return "login"
}
