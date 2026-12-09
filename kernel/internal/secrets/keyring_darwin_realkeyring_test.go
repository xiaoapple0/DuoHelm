//go:build realkeyring && darwin

package secrets

// macOS 钥匙串后端（/usr/bin/security -i）的手动验收（P3 门禁结论要求；Issue #36 M2.6 规格）：
//   1. 钥匙串被锁时在超时内返回 ErrUnavailable，且不残留 security 子进程；
//   2. 128 字节 id + 2560 字节值能写入并读回（通用用例 TestRealKeyringMaxSizes 经生产路径覆盖，这里在指定钥匙串上再测一遍）；
//   3. 值不出现在任何进程的命令行里。
//
// 运行方法（会锁住指定的钥匙串——只能是专门建的临时钥匙串，绝不要指向登录钥匙串）：
//
//	KC=/tmp/duohelm-realkeyring.keychain-db; PW=$(uuidgen)
//	security create-keychain -p "$PW" "$KC" && security unlock-keychain -p "$PW" "$KC"
//	DUOHELM_REALKEYRING_KEYCHAIN="$KC" DUOHELM_REALKEYRING_KEYCHAIN_PASSWORD="$PW" DUOHELM_REALKEYRING_ALLOW_LOCK=1 \
//	  go test -tags realkeyring -count=1 -v -run 'TestRealSecurity' ./kernel/internal/secrets/
//	security delete-keychain "$KC"

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

func tempKeychain(t *testing.T) (path, password string) {
	t.Helper()
	path = os.Getenv("DUOHELM_REALKEYRING_KEYCHAIN")
	password = os.Getenv("DUOHELM_REALKEYRING_KEYCHAIN_PASSWORD")
	if path == "" || password == "" || os.Getenv("DUOHELM_REALKEYRING_ALLOW_LOCK") != "1" {
		t.Skip("需要 DUOHELM_REALKEYRING_KEYCHAIN（临时钥匙串路径）、DUOHELM_REALKEYRING_KEYCHAIN_PASSWORD 与 DUOHELM_REALKEYRING_ALLOW_LOCK=1（见文件头）")
	}
	return path, password
}

type recordingKeyring struct {
	*securityKeyring
	mu   sync.Mutex
	pids []int
	args [][]string
}

func newRecording(keychain string) *recordingKeyring {
	r := &recordingKeyring{securityKeyring: &securityKeyring{bin: securityBin, keychain: keychain}}
	r.onStart = func(args []string, pid int) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.pids = append(r.pids, pid)
		r.args = append(r.args, args)
	}
	return r
}

func storeFor(t *testing.T, b keyringBackend, timeout time.Duration) *keyringStore {
	t.Helper()
	s, err := openKeyring(context.Background(), keyringDeps{timeout: timeout, newBackend: func() (keyringBackend, error) { return b, nil }})
	if err != nil {
		t.Fatalf("openKeyring: %v", err)
	}
	return s
}

// 钥匙串被锁：Get / Set 都在超时内返回 ErrUnavailable，security 子进程被杀掉并回收，不残留。
func TestRealSecurityLockedKeychainTimesOutWithoutLeftovers(t *testing.T) {
	kc, pw := tempKeychain(t)
	rec := newRecording(kc)
	const timeout = 2 * time.Second
	s := storeFor(t, rec, timeout)
	ctx := context.Background()
	id := realID(t, 0)

	if err := s.Set(ctx, id, []byte(sentinelValue)); err != nil {
		t.Fatalf("解锁状态下 Set: %v", err)
	}
	t.Cleanup(func() { // 解锁后删除条目
		if out, err := exec.Command(securityBin, "unlock-keychain", "-p", pw, kc).CombinedOutput(); err != nil {
			t.Errorf("清理：解锁失败 %v %s", err, out)
			return
		}
		if err := s.Delete(context.Background(), id); err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("清理：删除 %s 失败：%v", id, err)
		}
	})
	if out, err := exec.Command(securityBin, "lock-keychain", kc).CombinedOutput(); err != nil {
		t.Fatalf("锁定钥匙串失败：%v %s", err, out)
	}
	rec.mu.Lock()
	rec.pids = nil // 只统计锁定之后启动的 security 子进程
	rec.mu.Unlock()

	// Get 与 Set 需要解锁（会等授权对话框）：必须在超时内返回 ErrUnavailable。
	// Delete 不需要解锁（CI 实测被锁时 delete-generic-password 直接成功），所以它不在此列，只记录结果。
	ops := map[string]func() error{
		"Get": func() error { _, err := s.Get(ctx, id); return err },
		"Set": func() error { return s.Set(ctx, id, []byte(sentinelValue)) },
	}
	for name, op := range ops {
		start := time.Now()
		err := op()
		el := time.Since(start)
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: 被锁时期望 ErrUnavailable，实际 %v（耗时 %s）", name, err, el)
		}
		if el > timeout+3*time.Second {
			t.Errorf("%s: 耗时 %s，没有在超时（%s）内返回", name, el, timeout)
		}
		t.Logf("%s: %v（%s）", name, err, el)
	}
	start := time.Now()
	derr := s.Delete(ctx, id)
	t.Logf("Delete（被锁时）: %v（%s）", derr, time.Since(start))
	if derr != nil && !errors.Is(derr, ErrUnavailable) && !errors.Is(derr, ErrNotFound) {
		t.Errorf("Delete 被锁时只能成功或 ErrUnavailable：%v", derr)
	}
	rec.mu.Lock()
	pids := append([]int(nil), rec.pids...)
	rec.mu.Unlock()
	if len(pids) < 2 {
		t.Fatalf("期望至少启动 2 个 security 子进程（Get 与 Set），实际 %d", len(pids))
	}
	deadline := time.Now().Add(3 * time.Second)
	for _, pid := range pids {
		for processAlive(pid) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if processAlive(pid) {
			t.Errorf("security 子进程 %d 超时返回后仍然存在", pid)
		}
	}
}

// 值不出现在任何进程的命令行里：Set 的命令行恒为 `security -i`；同时用 ps 在写入期间高频采样全部进程的命令行。
func TestRealSecurityValueNeverOnCommandLine(t *testing.T) {
	kc := os.Getenv("DUOHELM_REALKEYRING_KEYCHAIN") // 可选：指定则写临时钥匙串，否则写默认钥匙串
	rec := newRecording(kc)
	s := storeFor(t, rec, DefaultKeyringTimeout)
	ctx := context.Background()
	id := realID(t, 0)
	t.Cleanup(func() { _ = s.Delete(context.Background(), id) })

	val := make([]byte, MaxValueSize)
	if _, err := rand.Read(val); err != nil {
		t.Fatal(err)
	}
	copy(val, sentinelValue)
	b64 := base64.StdEncoding.EncodeToString(val)
	needles := []string{sentinelValue, b64[:48]}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	samples, leaks := 0, 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			out, err := exec.Command("ps", "-axww", "-o", "command=").Output()
			if err != nil {
				continue
			}
			mu.Lock()
			samples++
			for _, n := range needles {
				if bytes.Contains(out, []byte(n)) {
					leaks++
				}
			}
			mu.Unlock()
		}
	}()
	for i := 0; i < 15; i++ {
		if err := s.Set(ctx, id, val); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Set: %v", err)
		}
		if _, err := s.Get(ctx, id); err != nil {
			close(stop)
			wg.Wait()
			t.Fatalf("Get: %v", err)
		}
	}
	close(stop)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("ps 采样 %d 次，命中 %d 次", samples, leaks)
	if leaks > 0 {
		t.Errorf("进程命令行里出现了值")
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, a := range rec.args {
		line := strings.Join(a, " ")
		for _, n := range needles {
			if strings.Contains(line, n) {
				t.Errorf("security 的命令行含值：%q", line)
			}
		}
	}
	if len(rec.args) == 0 || strings.Join(rec.args[0], " ") != "-i" {
		t.Errorf("Set 的 security 命令行应恒为 -i：%v", rec.args)
	}
}

// 写入失败必须报错：指向不存在的钥匙串时，`security -i` 的退出码要能反映 add-generic-password 的失败，
// 否则 Set 会在没写进去时返回 nil。
func TestRealSecuritySetFailureIsReported(t *testing.T) {
	rec := newRecording("/nonexistent-dir/duohelm-realkeyring-missing.keychain-db")
	s := storeFor(t, rec, DefaultKeyringTimeout)
	err := s.Set(context.Background(), realID(t, 0), []byte("v"))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("写入不存在的钥匙串应报错（ErrUnavailable），实际 %v", err)
	}
}
