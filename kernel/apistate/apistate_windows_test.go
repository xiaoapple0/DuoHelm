//go:build windows

package apistate

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"github.com/xiaoapple0/duohelm/internal/winacl"
	"github.com/xiaoapple0/duohelm/internal/winacl/winacltest"
)

// privateDir 在 base 下新建仅本人可访问的数据目录（受保护的私有 DACL，对子对象可继承）。
// 不能直接用 t.TempDir()：它继承自宿主的 %TEMP%，可能带 Users 等过宽的 ACE，与测试要验证的前提混在一起。
func privateDir(t testing.TB, base string) string {
	t.Helper()
	dir := filepath.Join(base, "data")
	if err := winacl.SetPrivateDir(dir); err != nil {
		t.Fatal(err)
	}
	return dir
}

// grantEveryone 给测试自建的文件追加 Everyone（S-1-1-0）的读取允许 ACE；winacltest 只提供 Users 的版本。
func grantEveryone(t *testing.T, path string) {
	t.Helper()
	if out, err := exec.Command("icacls", path, "/grant", "*S-1-1-0:(R)").CombinedOutput(); err != nil {
		t.Fatalf("追加 Everyone ACE 到 %s: %v\n%s", path, err, out)
	}
}

func privateSIDs(t *testing.T) []string {
	t.Helper()
	system, err := windows.CreateWellKnownSid(windows.WinLocalSystemSid)
	if err != nil {
		t.Fatal(err)
	}
	s := []string{winacltest.CurrentUserSID(t), system.String()}
	slices.Sort(s)
	return s
}

func uniqueSorted(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

// 本人创建的状态文件通过读取校验（所有者可能是当前用户或提权管理员的 Administrators）。
func TestWriteCreatesPrivateDACL(t *testing.T) {
	dir := newDir(t)
	if err := Write(dir, goodState()); err != nil {
		t.Fatal(err)
	}
	d := winacltest.ReadDACL(t, Path(dir))
	if !d.Protected {
		t.Errorf("状态文件应设置 SE_DACL_PROTECTED: %s", d.Describe())
	}
	if got, want := uniqueSorted(d.SIDs), privateSIDs(t); !slices.Equal(got, want) {
		t.Errorf("DACL 主体 = %v，期望只有本人与 SYSTEM %v", got, want)
	}
	if _, err := Read(dir); err != nil {
		t.Fatalf("Read: %v", err)
	}
}

// 数据目录被放宽（可继承的 Users ACE）时，新建的临时文件本会继承它：Write 必须在写入 Token 前把文件收紧，
// 最终的 api.json 不含 Users，Read 仍然通过。
func TestWriteTightensFileInWidenedDir(t *testing.T) {
	dir := newDir(t)
	winacltest.GrantUsers(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "control"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if d := winacltest.ReadDACL(t, filepath.Join(dir, "control")); !slices.Contains(d.SIDs, winacltest.UsersSID) {
		t.Fatalf("前提不成立：放宽后新建的文件应继承 Users ACE: %s", d.Describe())
	}
	if err := Write(dir, goodState()); err != nil {
		t.Fatal(err)
	}
	d := winacltest.ReadDACL(t, Path(dir))
	if slices.Contains(d.SIDs, winacltest.UsersSID) {
		t.Fatalf("api.json 不应含 Users ACE: %s", d.Describe())
	}
	if _, err := Read(dir); err != nil {
		t.Fatalf("Read: %v", err)
	}
	// 失败路径不留下临时文件。
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("残留临时文件 %s", e.Name())
		}
	}
}

// 过宽的 DACL（Users、Everyone）一律被拒绝：错误同时满足 ErrInvalid 与 winacl.ErrInsecure，
// 含真实路径与可复制的 icacls 修复指引，且不泄露 Token。
func TestReadRejectsWideDACL(t *testing.T) {
	grants := []struct {
		name string
		sid  string
		fn   func(*testing.T, string)
	}{
		{"Users", winacltest.UsersSID, func(t *testing.T, p string) { winacltest.GrantUsers(t, p) }},
		{"Everyone", "S-1-1-0", grantEveryone},
	}
	for _, g := range grants {
		t.Run(g.name, func(t *testing.T) {
			dir := newDir(t)
			s := goodState()
			if err := Write(dir, s); err != nil {
				t.Fatal(err)
			}
			g.fn(t, Path(dir))
			_, err := Read(dir)
			if !errors.Is(err, ErrInvalid) || !errors.Is(err, winacl.ErrInsecure) {
				t.Fatalf("err = %v，期望同时满足 ErrInvalid 与 winacl.ErrInsecure", err)
			}
			msg := err.Error()
			for _, want := range []string{Path(dir), g.sid, "icacls"} {
				if !strings.Contains(msg, want) {
					t.Errorf("错误信息缺少 %q: %s", want, msg)
				}
			}
			if strings.Contains(msg, "<文件>") {
				t.Errorf("路径占位符没有被替换: %s", msg)
			}
			if strings.Contains(msg, s.Token) {
				t.Errorf("错误信息泄露了 Token")
			}
		})
	}
}

// 不经 Write、手工建在被放宽目录里的 api.json 会继承 Users ACE，同样被拒绝。
func TestReadRejectsHandWrittenFileInWidenedDir(t *testing.T) {
	dir := newDir(t)
	winacltest.GrantUsers(t, dir)
	writeRaw(t, dir, docJSON("1", `"127.0.0.1:43210"`, `"`+tokenOf(7)+`"`, "4242", "1700000000000000000"))
	if _, err := Read(dir); !errors.Is(err, ErrInvalid) || !errors.Is(err, winacl.ErrInsecure) {
		t.Fatalf("err = %v，期望同时满足 ErrInvalid 与 winacl.ErrInsecure", err)
	}
}

// 权限被改宽的文件仍然要能被它的写入者清理（Remove 不做权限检查），与 POSIX 的口径一致。
func TestRemoveIgnoresWideDACL(t *testing.T) {
	dir := newDir(t)
	s := goodState()
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	winacltest.GrantUsers(t, Path(dir))
	if err := Remove(dir, s); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := os.Stat(Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("文件应已被删除: %v", err)
	}
}

// 自定义文件名同样受 winacl.CheckPrivateHandle 校验：DACL 被放宽后 ReadFile 拒绝。
func TestNamedFileRejectsWideDACL(t *testing.T) {
	dir := newDir(t)
	if err := WriteFile(dir, testGatewayName, goodState()); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadFile(dir, testGatewayName); err != nil {
		t.Fatalf("私有 DACL 应通过: %v", err)
	}
	winacltest.GrantUsers(t, filepath.Join(dir, testGatewayName))
	if _, err := ReadFile(dir, testGatewayName); !errors.Is(err, ErrInvalid) || !errors.Is(err, winacl.ErrInsecure) {
		t.Fatalf("err = %v，期望同时满足 ErrInvalid 与 winacl.ErrInsecure", err)
	}
}

// 别的进程（如 duohelm shutdown 的 WaitStopped）恰好打开着 api.json 时，Windows 的 DeleteFile 以共享冲突失败；
// Remove 必须有界重试，等对方放手后删除成功，而不是让 daemon 停机时残留状态文件并以非 0 退出。
func TestRemoveRetriesWhileFileHeldOpen(t *testing.T) {
	dir := newDir(t)
	s := goodState()
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(Path(dir)) // Go 的 os.Open 不带 FILE_SHARE_DELETE，与 Read 打开状态文件的方式一致
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(300 * time.Millisecond)
		_ = f.Close()
	}()
	t.Cleanup(func() { <-released })
	if err := Remove(dir, s); err != nil {
		t.Fatalf("Remove 应在读取方放手后成功: %v", err)
	}
	if _, err := os.Stat(Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("文件应已被删除: %v", err)
	}
}

// 读取方一直不放手时，重试有界：超过上限返回错误（不吞），文件仍在。
func TestRemoveRetryIsBounded(t *testing.T) {
	old := sharingRetryWindow
	sharingRetryWindow = 200 * time.Millisecond
	t.Cleanup(func() { sharingRetryWindow = old })
	dir := newDir(t)
	s := goodState()
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := Remove(dir, s); err == nil {
		t.Fatal("读取方一直持有句柄时 Remove 应返回错误")
	}
	if _, err := os.Stat(Path(dir)); err != nil {
		t.Fatalf("文件应仍在: %v", err)
	}
}

// 内核崩溃后残留的 api.json 正被别的进程读取（如 desktop 的 daemonctl 在拉起新内核期间轮询 [Read]）时，
// Windows 不允许重命名覆盖它；Write 必须有界重试，等对方放手后写入成功，而不是让新内核启动失败退出。
func TestWriteRetriesWhileFileHeldOpen(t *testing.T) {
	dir := newDir(t)
	if err := Write(dir, goodState()); err != nil {
		t.Fatal(err)
	}
	next := goodState()
	next.PID++
	f, err := os.Open(Path(dir)) // 不带 FILE_SHARE_DELETE，与 Read 打开状态文件的方式一致
	if err != nil {
		t.Fatal(err)
	}
	released := make(chan struct{})
	go func() {
		defer close(released)
		time.Sleep(300 * time.Millisecond)
		_ = f.Close()
	}()
	t.Cleanup(func() { <-released })
	if err := Write(dir, next); err != nil {
		t.Fatalf("Write 应在读取方放手后成功: %v", err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != next {
		t.Fatalf("读回 %v，期望新写入的 %v", got, next)
	}
}

// 读取方一直不放手时，重试有界：超过上限返回错误（不吞），原文件保持不变，且不残留含 Token 的临时文件。
func TestWriteRetryIsBounded(t *testing.T) {
	old := sharingRetryWindow
	sharingRetryWindow = 200 * time.Millisecond
	t.Cleanup(func() { sharingRetryWindow = old })
	dir := newDir(t)
	s := goodState()
	if err := Write(dir, s); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	next := goodState()
	next.PID++
	if err := Write(dir, next); !IsSharingConflict(err) {
		t.Fatalf("err = %v，读取方一直持有句柄时 Write 应返回共享冲突错误", err)
	}
	got, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got != s {
		t.Fatalf("原文件应保持不变: 读回 %v，期望 %v", got, s)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != FileName {
		t.Fatalf("目录应只剩 %s，实际 %v", FileName, entries)
	}
}
