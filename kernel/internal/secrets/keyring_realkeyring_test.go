//go:build realkeyring

package secrets

// 系统密钥库后端的手动测试：读写**真实**的系统密钥库（Windows 凭据管理器 / Linux Secret Service / macOS 钥匙串），
// 所以只带 realkeyring 构建标签，绝不进默认 `go test ./...` 与 CI（见 guard_test.go 的守卫）。手动运行：
//
//	go test -tags realkeyring -count=1 -v -run 'TestReal' ./kernel/internal/secrets/
//
// 前置条件：
//   - Windows：登录会话自带凭据管理器，无需准备；
//   - Linux：需要会话总线与已解锁的 Secret Service（桌面会话，或 dbus-run-session + gnome-keyring-daemon --unlock）；
//   - macOS：默认钥匙串必须已解锁（开发机上会写入登录钥匙串；CI / 想隔离时先 `security create-keychain` 建临时钥匙串并设为默认）。
//
// 测试只写入服务名 DuoHelm 下、id 以 duohelm-realkeyring- 开头的条目（值是随机字节，不是凭据），结束时全部删除；
// 不读取、不枚举任何其他条目。**不使用 testsandbox**：它会把 HOME 等重定向到临时目录，使系统密钥库的定位失效。

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func realID(t *testing.T, pad int) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	id := "duohelm-realkeyring-" + hex.EncodeToString(b)
	if pad > len(id) {
		id += strings.Repeat("z", pad-len(id))
	}
	return id
}

func openReal(t *testing.T) Store {
	t.Helper()
	s, err := Open(context.Background(), Options{Backend: BackendKeyring})
	if err != nil {
		t.Fatalf("系统密钥库不可用（见文件头的前置条件）：%v", err)
	}
	ks, ok := s.(*keyringStore)
	if !ok || ks.timeout != DefaultKeyringTimeout {
		t.Fatalf("Open(keyring) 应返回默认 5 秒超时的 *keyringStore：%T", s)
	}
	t.Cleanup(func() { _ = ks.Close() })
	return s
}

// cleanup 在测试结束时删除条目（忽略“不存在”）。
func cleanup(t *testing.T, s Store, id string) {
	t.Helper()
	t.Cleanup(func() {
		if err := s.Delete(context.Background(), id); err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("清理 %s 失败，请手动删除该条目：%v", id, err)
		}
	})
}

func TestRealKeyringRoundTrip(t *testing.T) {
	s := openReal(t)
	ctx := context.Background()
	id := realID(t, 0)
	cleanup(t, s, id)

	if _, err := s.Get(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("尚未写入时 Get 应为 ErrNotFound：%v", err)
	}
	if err := s.Delete(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("尚未写入时 Delete 应为 ErrNotFound：%v", err)
	}
	if err := s.Set(ctx, id, []byte("first")); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if err := s.Set(ctx, id, []byte(sentinelValue)); err != nil { // 覆盖
		t.Fatalf("覆盖 Set: %v", err)
	}
	got, err := s.Get(ctx, id)
	if err != nil || string(got) != sentinelValue {
		t.Fatalf("Get = %q, %v", got, err)
	}
	if err := s.Set(ctx, id, nil); err != nil {
		t.Fatalf("零长度值 Set: %v", err)
	}
	got, err = s.Get(ctx, id)
	if err != nil || len(got) != 0 {
		t.Fatalf("零长度值 Get = %q, %v", got, err)
	}
	if err := s.Delete(ctx, id); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("删除后 Get: %v", err)
	}
}

// 最长 id（128 字节）配最长值（2560 字节，任意二进制）：写入并逐字节读回。
func TestRealKeyringMaxSizes(t *testing.T) {
	s := openReal(t)
	ctx := context.Background()
	id := realID(t, MaxIDLen)
	if len(id) != MaxIDLen {
		t.Fatalf("id 长度 %d", len(id))
	}
	cleanup(t, s, id)
	val := make([]byte, MaxValueSize)
	if _, err := rand.Read(val); err != nil {
		t.Fatal(err)
	}
	if err := s.Set(ctx, id, val); err != nil {
		t.Fatalf("Set(128 字节 id, 2560 字节值): %v", err)
	}
	got, err := s.Get(ctx, id)
	if err != nil || !bytes.Equal(got, val) {
		t.Fatalf("读回不一致：err=%v 长度 %d", err, len(got))
	}
	if err := s.Set(ctx, id, make([]byte, MaxValueSize+1)); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("2561 字节应被拒绝：%v", err)
	}
}

// 超过调用方 ctx 截止时间：返回 ctx 的错误；Close 之后返回 ErrClosed。
func TestRealKeyringCallerContextAndClose(t *testing.T) {
	s := openReal(t)
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Get(canceled, realID(t, 0)); !errors.Is(err, context.Canceled) {
		t.Errorf("已取消的 ctx: %v", err)
	}
	ks := s.(*keyringStore)
	_ = ks.Close()
	if _, err := s.Get(context.Background(), realID(t, 0)); !errors.Is(err, ErrClosed) {
		t.Errorf("Close 之后: %v", err)
	}
}

// 真实后端的默认超时是 5 秒：一次正常调用应远小于它（只是给手动运行一个直观的耗时读数）。
func TestRealKeyringLatency(t *testing.T) {
	s := openReal(t)
	id := realID(t, 0)
	cleanup(t, s, id)
	start := time.Now()
	if err := s.Set(context.Background(), id, []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	t.Logf("Set+Get 耗时 %s（默认超时 %s）", time.Since(start), DefaultKeyringTimeout)
}
