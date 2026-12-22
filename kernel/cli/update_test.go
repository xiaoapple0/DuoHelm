package cli

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"connectrpc.com/connect"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
	"github.com/xiaoapple0/duohelm/internal/update"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// ---- check ----

func TestUpdateCheckFindsUpdate(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	sha, _, _, _ := f.publish(release{version: "1.3.0"})
	r := exec(t, f.env(), "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	if !strings.Contains(r.stdout, "1.2.0 → 1.3.0") || !strings.Contains(r.stdout, sha) {
		t.Errorf("stdout = %q", r.stdout)
	}

	r = exec(t, f.env(), "--json", "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	var doc struct {
		Component       string `json:"component"`
		CurrentVersion  string `json:"current_version"`
		LatestVersion   string `json:"latest_version"`
		UpdateAvailable bool   `json:"update_available"`
		Channel         string `json:"channel"`
		Artifact        struct {
			Format string `json:"format"`
			SHA256 string `json:"sha256"`
		} `json:"artifact"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("输出不是 JSON: %v\n%s", err, r.stdout)
	}
	if doc.Component != "duohelm" || doc.CurrentVersion != "1.2.0" || doc.LatestVersion != "1.3.0" || !doc.UpdateAvailable ||
		doc.Channel != "archive" || doc.Artifact.Format != "tar.gz" || doc.Artifact.SHA256 != sha {
		t.Errorf("JSON = %+v", doc)
	}
	// check 只读：不下载制品，不动安装目录。
	if n := f.hitCount("/duohelm-1.3.0.tar.gz"); n != 0 {
		t.Errorf("check 不应下载制品，实际请求 %d 次", n)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
		t.Errorf("check 改动了可执行文件: %q", got)
	}
}

func TestUpdateCheckUpToDateIsNotAnError(t *testing.T) {
	f := newUpdFixture(t, "1.3.0")
	f.publish(release{version: "1.3.0"})
	r := exec(t, f.env(), "--json", "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 || !strings.Contains(r.stdout, `"update_available": false`) {
		t.Errorf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
}

// 验签、防冻结、防降级与 dev 构建：全部是错误（退出码 1），stdout 不输出任何内容。
func TestUpdateCheckRejects(t *testing.T) {
	_, otherPriv, _ := ed25519.GenerateKey(strings.NewReader(strings.Repeat("o", 64)))
	cases := []struct {
		name    string
		current string
		rel     release
		want    error
	}{
		{"清单由未知密钥签名", "1.2.0", release{version: "1.3.0", signWith: otherPriv}, update.ErrBadSignature},
		{"签名声明了不在信任集的 key_id", "1.2.0", release{version: "1.3.0", keyID: "rogue"}, update.ErrUnknownKey},
		{"清单已过期", "1.2.0", release{version: "1.3.0", expiresAt: "2026-12-10T00:00:00Z"}, update.ErrManifestExpired},
		{"清单版本低于当前（降级）", "1.2.0", release{version: "1.1.0"}, update.ErrDowngrade},
		{"当前版本低于 min_from_version", "1.2.0", release{version: "2.0.0", minFrom: "1.5.0"}, update.ErrBelowMinFrom},
		{"dev 构建拒绝自动更新", "dev", release{version: "1.3.0"}, update.ErrDevVersion},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdFixture(t, tc.current)
			f.publish(tc.rel)
			r := exec(t, f.env(), "update", "check", "--manifest-url", f.manifestURL())
			if r.code != 1 || r.stdout != "" || !errors.Is(r.err, tc.want) {
				t.Fatalf("code=%d stdout=%q err=%v，期望 errors.Is %v", r.code, r.stdout, r.err, tc.want)
			}
		})
	}
}

// 清单被篡改一个字节：签名不匹配，整份拒绝。
func TestUpdateCheckRejectsTamperedManifest(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	f.mu.Lock()
	m := append([]byte(nil), f.files["/manifest.json"]...)
	m[len(m)/2] ^= 1
	f.files["/manifest.json"] = m
	f.mu.Unlock()
	r := exec(t, f.env(), "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 1 || !errors.Is(r.err, update.ErrBadSignature) {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
}

func TestUpdateUsageErrors(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	noKeys := f.env()
	noKeys.Update.TrustKeys = nil
	cases := []struct {
		name string
		env  Env
		args []string
		want string
	}{
		{"缺子命令", f.env(), []string{"update"}, "缺少子命令"},
		{"未知子命令", f.env(), []string{"update", "bogus"}, "bogus"},
		{"manifest-url 与 offline-dir 互斥", f.env(), []string{"update", "check", "--manifest-url", f.manifestURL(), "--offline-dir", f.dir}, "互斥"},
		{"没有清单来源", f.env(), []string{"update", "check"}, "--manifest-url"},
		{"没有信任公钥", noKeys, []string{"update", "check", "--manifest-url", f.manifestURL()}, "--pubkey-file"},
		{"清单地址不是完整地址", f.env(), []string{"update", "check", "--manifest-url", "https://127.0.0.1/"}, "完整地址"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hits := f.totalHits()
			r := exec(t, tc.env, tc.args...)
			if r.code != 2 || r.stdout != "" || !strings.Contains(errString(r.err), tc.want) {
				t.Fatalf("code=%d stdout=%q err=%v，期望用法错误含 %q", r.code, r.stdout, r.err, tc.want)
			}
			if f.totalHits() != hits {
				t.Errorf("用法错误不应发出任何网络请求")
			}
		})
	}
}

// 白名单之外的镜像一律不拨号：没有内置更新源时任何 --manifest-url 都被拒绝，镜像站收不到一个请求。
func TestUpdateManifestURLOutsideAllowlistIsNeverDialed(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	env := f.env()
	env.Update.Sources = nil
	r := exec(t, env, "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 1 || r.stdout != "" {
		t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	if n := f.totalHits(); n != 0 {
		t.Errorf("白名单之外的镜像不应收到任何请求，实际 %d 次", n)
	}
}

func TestUpdatePubkeyFileOverridesBuiltInKeys(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	pubFile := filepath.Join(t.TempDir(), "release.pub")
	if err := os.WriteFile(pubFile, []byte("# 发布公钥\nrelease "+base64.StdEncoding.EncodeToString(f.pub)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	env := f.env()
	env.Update.TrustKeys = nil // 没有内置公钥，只靠 --pubkey-file
	r := exec(t, env, "update", "check", "--manifest-url", f.manifestURL(), "--pubkey-file", pubFile)
	if r.code != 0 || !strings.Contains(r.stdout, "1.2.0 → 1.3.0") {
		t.Fatalf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
	// --pubkey-file 给出时只信任它：内置公钥即使正确也不再生效。
	_, otherPriv, _ := ed25519.GenerateKey(strings.NewReader(strings.Repeat("p", 64)))
	otherPub := otherPriv.Public().(ed25519.PublicKey)
	wrong := filepath.Join(t.TempDir(), "wrong.pub")
	if err := os.WriteFile(wrong, []byte("release "+base64.StdEncoding.EncodeToString(otherPub)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = exec(t, f.env(), "update", "check", "--manifest-url", f.manifestURL(), "--pubkey-file", wrong)
	if r.code != 1 || !errors.Is(r.err, update.ErrBadSignature) {
		t.Fatalf("--pubkey-file 应取代内置公钥: code=%d err=%v", r.code, r.err)
	}
	// 公钥文件不合规：整份拒绝。
	bad := filepath.Join(t.TempDir(), "bad.pub")
	if err := os.WriteFile(bad, []byte("release not-base64\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r = exec(t, f.env(), "update", "check", "--manifest-url", f.manifestURL(), "--pubkey-file", bad)
	if r.code != 1 || !strings.Contains(errString(r.err), "--pubkey-file") {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
}

// ---- apply：拒绝路径 ----

// 非终端且没有 --yes：用法错误，发生在任何网络请求与文件改动之前。
func TestUpdateApplyRequiresYesWithoutTerminal(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	for name, env := range map[string]Env{"没有注入终端检测": f.env(), "标准输入不是终端": func() Env {
		e := f.env()
		e.Stdin, e.IsTerminal = strings.NewReader("update\n"), func(io.Reader) bool { return false }
		return e
	}()} {
		t.Run(name, func(t *testing.T) {
			r := exec(t, env, "update", "apply", "--manifest-url", f.manifestURL())
			if r.code != 2 || r.stdout != "" || !strings.Contains(errString(r.err), "--yes") {
				t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
			}
		})
	}
	if n := f.totalHits(); n != 0 {
		t.Errorf("被拒绝的 apply 不应发出任何网络请求，实际 %d 次", n)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
		t.Errorf("可执行文件被改动: %q", got)
	}
}

// 篡改包体、篡改清单签名、降级与过期：全部被拒绝，旧版本完好，安装目录无残留，内核没有被要求停机。
func TestUpdateApplyRejectsTamperedAndDowngrade(t *testing.T) {
	_, otherPriv, _ := ed25519.GenerateKey(strings.NewReader(strings.Repeat("o", 64)))
	cases := []struct {
		name        string
		rel         release
		want        error
		wantArtHits int // 制品被请求的次数：验签阶段失败的场景不得下载
	}{
		{"篡改包体", release{version: "1.3.0", tamperBody: true}, update.ErrChecksumMismatch, 1},
		{"篡改清单签名", release{version: "1.3.0", signWith: otherPriv}, update.ErrBadSignature, 0},
		{"降级版本", release{version: "1.1.0"}, update.ErrDowngrade, 0},
		{"清单已过期", release{version: "1.3.0", expiresAt: "2026-12-10T00:00:00Z"}, update.ErrManifestExpired, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdFixture(t, "1.2.0")
			f.publish(tc.rel)
			dir, fk := stateDir(t)
			r := exec(t, f.env(), "--data-dir", dir, "update", "apply", "--yes", "--manifest-url", f.manifestURL())
			if r.code != 1 || r.stdout != "" || !errors.Is(r.err, tc.want) {
				t.Fatalf("code=%d stdout=%q err=%v，期望 errors.Is %v", r.code, r.stdout, r.err, tc.want)
			}
			if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
				t.Errorf("旧版本被改动: %q", got)
			}
			f.assertInstallDirClean()
			if n := f.hitCount("/duohelm-" + tc.rel.version + ".tar.gz"); n != tc.wantArtHits {
				t.Errorf("制品请求 %d 次，期望 %d", n, tc.wantArtHits)
			}
			if reqs := fk.requests(); len(reqs) != 0 {
				t.Errorf("更新被拒绝时不得请求内核停机，实际 %v", reqs)
			}
			if _, err := apistate.Read(dir); err != nil {
				t.Errorf("内核状态文件应保持不变: %v", err)
			}
		})
	}
}

// ---- apply：成功路径 ----

// 内核运行中：CLI 先经 Shutdown 带上目标版本与制品摘要（由内核写 kernel.shutdown 审计），等它退出，再替换；新二进制 --version 生效。
func TestUpdateApplySucceedsAndShutsDownRunningKernel(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	sha, _, _, _ := f.publish(release{version: "1.3.0"})
	dir, fk := stateDir(t)
	var stoppedBeforeReplace bool
	fk.onShutdown = func(*kernelv1.ShutdownRequest) (*kernelv1.ShutdownResponse, error) {
		// 此刻旧二进制必须仍然完好：停机先于替换。
		stoppedBeforeReplace = f.exeContent() == fakeBinaryPrefix+"1.2.0\n"
		stopSoon(t, fk, dir)
		return &kernelv1.ShutdownResponse{}, nil
	}
	r := exec(t, f.env(), "--data-dir", dir, "--json", "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 0 {
		t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("输出不是 JSON: %v\n%s", err, r.stdout)
	}
	if doc["updated"] != true || doc["from_version"] != "1.2.0" || doc["to_version"] != "1.3.0" ||
		doc["daemon_stopped"] != true || doc["artifact_sha256"] != sha || doc["channel"] != "archive" {
		t.Errorf("JSON = %v", doc)
	}
	reqs := fk.requests()
	if len(reqs) != 1 {
		t.Fatalf("应恰有一次 Shutdown，实际 %v", reqs)
	}
	sr := reqs[0].(*kernelv1.ShutdownRequest)
	if sr.GetUpdateToVersion() != "1.3.0" || sr.GetArtifactSha256() != sha || sr.GetReason() != updateShutdownReason {
		t.Errorf("Shutdown 请求 = %v", sr)
	}
	assertCLIHeaders(t, fk)
	if !stoppedBeforeReplace {
		t.Error("Shutdown 到达时旧二进制已被替换：停机必须先于替换")
	}
	if _, err := apistate.Read(dir); !errors.Is(err, apistate.ErrNotRunning) {
		t.Errorf("返回时内核应已退出: %v", err)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.3.0\n" {
		t.Fatalf("可执行文件内容 = %q，应已替换为 1.3.0", got)
	}
	// 新二进制 --version 生效（经假 Runner 读磁盘上就位的文件，而不是预设的返回值）。
	out, err := f.runner.Run(t.Context(), update.Command{Path: f.exe, Args: []string{"--version"}})
	if err != nil || strings.TrimSpace(string(out)) != "duohelm 1.3.0" {
		t.Errorf("--version = %q, %v", out, err)
	}
	f.assertInstallDirClean()
}

// 内核没有运行：没有东西要停，也不写审计（审计由新版本 daemon 启动时补写 kernel.updated）；更新照常成功。
func TestUpdateApplySucceedsWhenKernelNotRunning(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	r := exec(t, f.env(), "--data-dir", t.TempDir(), "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 0 || !strings.Contains(r.stdout, "1.2.0 更新到 1.3.0") || strings.Contains(r.stdout, "daemon 已停止") {
		t.Fatalf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.3.0\n" {
		t.Errorf("可执行文件内容 = %q", got)
	}
}

// 状态文件残留自已退出的内核（连接被拒绝）：同样没有东西要停。
func TestUpdateApplySucceedsWithStaleStateFile(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	dir, fk := stateDir(t)
	fk.srv.Close() // 状态文件还在，端口已关
	r := exec(t, f.env(), "--data-dir", dir, "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.3.0\n" {
		t.Errorf("可执行文件内容 = %q", got)
	}
}

// 内核拒绝停机：更新中止，不替换任何文件（Fail-Closed）。
func TestUpdateApplyAbortsWhenKernelRefusesShutdown(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	dir, fk := stateDir(t)
	fk.onShutdown = func(*kernelv1.ShutdownRequest) (*kernelv1.ShutdownResponse, error) {
		return nil, connect.NewError(connect.CodeInternal, errors.New("kernel.shutdown 审计写入失败，未停机"))
	}
	r := exec(t, f.env(), "--data-dir", dir, "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 1 || r.stdout != "" || !errors.Is(r.err, update.ErrStopDaemonFailed) || !strings.Contains(errString(r.err), "审计写入失败") {
		t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
		t.Errorf("停机失败后不得替换: %q", got)
	}
	f.assertInstallDirClean()
	if strings.Contains(r.stderr, "daemon 已停止") {
		t.Errorf("停机失败时 daemon 没有停，不应提示已停止: %q", r.stderr)
	}
}

// 新二进制冒烟失败（报的版本不是清单声明的）：自动回滚旧二进制；daemon 此时已停，stderr 如实提示。
func TestUpdateApplyRollsBackWhenSmokeFails(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	// 清单声明 1.3.0，包里的假二进制却自报 9.9.9。
	f.publish(release{version: "1.3.0", binary: []byte(fakeBinaryPrefix + "9.9.9\n")})
	dir, fk := stateDir(t)
	fk.onShutdown = func(*kernelv1.ShutdownRequest) (*kernelv1.ShutdownResponse, error) {
		stopSoon(t, fk, dir)
		return &kernelv1.ShutdownResponse{}, nil
	}
	r := exec(t, f.env(), "--data-dir", dir, "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 1 || r.stdout != "" || !errors.Is(r.err, update.ErrInstallFailed) || !errors.Is(r.err, update.ErrSmokeFailed) {
		t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
		t.Fatalf("冒烟失败后应回滚到旧二进制: %q", got)
	}
	f.assertInstallDirClean()
	if !strings.Contains(r.stderr, "daemon 已停止") {
		t.Errorf("daemon 已被停掉，stderr 应如实提示: %q", r.stderr)
	}
}

// ---- apply：交互确认 ----

func TestUpdateApplyInteractiveConfirmation(t *testing.T) {
	run := func(t *testing.T, input string) (*updFixture, result) {
		f := newUpdFixture(t, "1.2.0")
		f.publish(release{version: "1.3.0"})
		env := f.env()
		env.Stdin, env.IsTerminal = strings.NewReader(input), func(io.Reader) bool { return true }
		return f, exec(t, env, "--data-dir", t.TempDir(), "update", "apply", "--manifest-url", f.manifestURL())
	}
	t.Run("输入 update 确认后更新", func(t *testing.T) {
		f, r := run(t, "update\n")
		if r.code != 0 || !strings.Contains(r.stderr, "1.2.0 更新到 1.3.0") {
			t.Fatalf("code=%d err=%v stderr=%q", r.code, r.err, r.stderr)
		}
		if got := f.exeContent(); got != fakeBinaryPrefix+"1.3.0\n" {
			t.Errorf("可执行文件内容 = %q", got)
		}
		if strings.Contains(r.stdout, "确认请输入") {
			t.Errorf("确认提示必须写 stderr，stdout 只放结果: %q", r.stdout)
		}
	})
	for name, input := range map[string]string{"输入其他内容": "yes\n", "直接 EOF": ""} {
		t.Run(name+"则取消", func(t *testing.T) {
			f, r := run(t, input)
			if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "已取消") {
				t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
			}
			if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
				t.Errorf("取消后可执行文件被改动: %q", got)
			}
			if n := f.hitCount("/duohelm-1.3.0.tar.gz"); n != 0 {
				t.Errorf("取消后不应下载制品，实际 %d 次", n)
			}
		})
	}
}

// ---- apply：离线目录 ----

func TestUpdateApplyOfflineDir(t *testing.T) {
	setup := func(t *testing.T, rel release) (*updFixture, string) {
		f := newUpdFixture(t, "1.2.0")
		_, manifest, sig, pkg := f.publish(rel)
		off := t.TempDir()
		for name, b := range map[string][]byte{"manifest.json": manifest, "manifest.json.sig": sig, "duohelm-" + rel.version + ".tar.gz": pkg} {
			if err := os.WriteFile(filepath.Join(off, name), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return f, off
	}
	t.Run("合法包成功替换且不发任何网络请求", func(t *testing.T) {
		f, off := setup(t, release{version: "1.3.0"})
		hits := f.totalHits()
		env := f.env()
		env.Update.Sources = nil // 离线模式不需要任何白名单项
		r := exec(t, env, "--data-dir", t.TempDir(), "update", "apply", "--yes", "--offline-dir", off)
		if r.code != 0 {
			t.Fatalf("code=%d err=%v", r.code, r.err)
		}
		if got := f.exeContent(); got != fakeBinaryPrefix+"1.3.0\n" {
			t.Errorf("可执行文件内容 = %q", got)
		}
		if f.totalHits() != hits {
			t.Errorf("离线模式不应访问镜像站")
		}
		f.assertInstallDirClean()
	})
	t.Run("篡改的离线包被拒绝", func(t *testing.T) {
		f, off := setup(t, release{version: "1.3.0"})
		p := filepath.Join(off, "duohelm-1.3.0.tar.gz")
		b, _ := os.ReadFile(p)
		b[len(b)/2] ^= 0xff
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		r := exec(t, f.env(), "--data-dir", t.TempDir(), "update", "apply", "--yes", "--offline-dir", off)
		if r.code != 1 || !errors.Is(r.err, update.ErrChecksumMismatch) {
			t.Fatalf("code=%d err=%v", r.code, r.err)
		}
		if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
			t.Errorf("旧版本被改动: %q", got)
		}
		f.assertInstallDirClean()
	})
	t.Run("缺制品文件", func(t *testing.T) {
		f, off := setup(t, release{version: "1.3.0"})
		_ = os.Remove(filepath.Join(off, "duohelm-1.3.0.tar.gz"))
		r := exec(t, f.env(), "--data-dir", t.TempDir(), "update", "apply", "--yes", "--offline-dir", off)
		if r.code != 1 || !errors.Is(r.err, update.ErrOfflineArtifact) {
			t.Fatalf("code=%d err=%v", r.code, r.err)
		}
	})
	t.Run("离线清单被篡改", func(t *testing.T) {
		f, off := setup(t, release{version: "1.3.0"})
		p := filepath.Join(off, "manifest.json")
		b, _ := os.ReadFile(p)
		b[len(b)/2] ^= 1
		if err := os.WriteFile(p, b, 0o644); err != nil {
			t.Fatal(err)
		}
		r := exec(t, f.env(), "update", "check", "--offline-dir", off)
		if r.code != 1 || !errors.Is(r.err, update.ErrBadSignature) {
			t.Fatalf("code=%d err=%v", r.code, r.err)
		}
	})
}

// 在 POSIX 上用真实的 shell 脚本当“新二进制”，走默认的 ExecRunner：--version 冒烟是真实的子进程。
func TestUpdateApplyRealBinarySmokePOSIX(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell 脚本不能当 Windows 可执行文件；Windows 上由假 Runner 用例覆盖，真实二进制的替换由探针 P8（P8.4a）实测")
	}
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0", binary: []byte("#!/bin/sh\necho \"duohelm 1.3.0\"\n")})
	env := f.env()
	env.Update.Installer = update.InstallerOptions{} // 默认 ExecRunner
	r := exec(t, env, "--data-dir", t.TempDir(), "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 0 {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	out, err := (update.ExecRunner{}).Run(t.Context(), update.Command{Path: f.exe, Args: []string{"--version"}})
	if err != nil || strings.TrimSpace(string(out)) != "duohelm 1.3.0" {
		t.Fatalf("真实 --version = %q, %v", out, err)
	}
}

// 渠道判不出来（没有标记、位置也无特征）：apply 直接拒绝，不下载、不停机。
func TestUpdateApplyRefusesUnknownChannel(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	if err := os.Remove(filepath.Join(f.dir, update.ChannelMarkerName)); err != nil {
		t.Fatal(err)
	}
	dir, fk := stateDir(t)
	r := exec(t, f.env(), "--data-dir", dir, "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 1 || !errors.Is(r.err, update.ErrUnknownChannel) {
		t.Fatalf("code=%d err=%v", r.code, r.err)
	}
	if f.totalHits() != 0 || len(fk.requests()) != 0 {
		t.Errorf("渠道未知时不应访问镜像站或请求内核停机")
	}
	// check 仍然能报告版本比较结果，只是不给制品。
	r = exec(t, f.env(), "--json", "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 || !strings.Contains(r.stdout, `"channel_error"`) || strings.Contains(r.stdout, `"artifact"`) {
		t.Errorf("check 在渠道未知时的输出: code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
}

// Windows 桌面绿色版（archive 渠道、旁边有 duohelm-desktop.exe，Issue #160）：check 给出手动升级提示且不给制品；
// apply 拒绝，不下载、不停机、目录不变。只替换 duohelm.exe 会让外壳与插件留在旧版本却报告更新成功。
func TestUpdateDesktopArchiveOnlyAdvisesManualUpgrade(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	shell := filepath.Join(f.dir, "duohelm-desktop.exe")
	if err := os.WriteFile(shell, []byte("OLD-SHELL"), 0o755); err != nil {
		t.Fatal(err)
	}
	r := exec(t, f.env(), "--json", "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 || strings.Contains(r.stdout, `"artifact"`) || !strings.Contains(r.stdout, `"manual_upgrade"`) || !strings.Contains(r.stdout, "duohelm-desktop-1.3.0-windows-amd64.zip") {
		t.Errorf("check: code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
	dir, fk := stateDir(t)
	r = exec(t, f.env(), "--data-dir", dir, "update", "apply", "--yes", "--manifest-url", f.manifestURL())
	if r.code != 1 || r.stdout != "" || !errors.Is(r.err, update.ErrManualUpgrade) {
		t.Errorf("apply: code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	if n := f.hitCount("/duohelm-1.3.0.tar.gz"); n != 0 {
		t.Errorf("不应下载制品，实际请求 %d 次", n)
	}
	if reqs := fk.requests(); len(reqs) != 0 {
		t.Errorf("不应请求内核停机，实际 %v", reqs)
	}
	if _, err := apistate.Read(dir); err != nil {
		t.Errorf("内核状态文件应保持不变: %v", err)
	}
	if got := f.exeContent(); got != fakeBinaryPrefix+"1.2.0\n" {
		t.Errorf("可执行文件被改动: %q", got)
	}
	if b, err := os.ReadFile(shell); err != nil || string(b) != "OLD-SHELL" {
		t.Errorf("桌面外壳被改动: %q %v", b, err)
	}
	if err := os.Remove(shell); err != nil {
		t.Fatal(err)
	}
	f.assertInstallDirClean()
}

// 渠道已知、但确认不了是不是桌面版：check 如实报告原因，不得给出制品并提示“用 update apply 应用更新”。
func TestUpdateCheckReportsPreflightFailure(t *testing.T) {
	f := newUpdFixture(t, "1.2.0")
	f.publish(release{version: "1.3.0"})
	env := f.env()
	env.Update.Detect = func() (update.Detection, error) {
		// 含 NUL 的路径在三个平台上 Lstat 都返回“不存在”以外的错误。
		return update.Detection{Channel: update.ChannelArchive, ExePath: f.dir + "\x00" + string(filepath.Separator) + "duohelm"}, nil
	}
	r := exec(t, env, "--json", "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 || !strings.Contains(r.stdout, `"channel_error"`) || strings.Contains(r.stdout, `"artifact"`) {
		t.Errorf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
	r = exec(t, env, "update", "check", "--manifest-url", f.manifestURL())
	if r.code != 0 || !strings.Contains(r.stdout, "不能应用更新") || strings.Contains(r.stdout, "用 update apply") {
		t.Errorf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
}
