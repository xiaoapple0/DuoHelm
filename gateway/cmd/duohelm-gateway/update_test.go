package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/gateway/internal/admin"
	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/internal/update"
	"github.com/xiaoapple0/duohelm/internal/updatecli"
	"github.com/xiaoapple0/duohelm/kernel/apistate"
)

// 本文件测 duohelm-gateway update check|apply（Issue #87 P8.2c）：全部离线（--offline-dir），不启动任何假镜像站；
// 在线镜像站、篡改包体与签名、回滚等完整场景在 kernel/cli/update_test.go 里覆盖（两个命令共用 internal/updatecli）。
// 这里只验证网关自己的装配：组件名、渠道判定、“网关运行中拒绝更新”、用法错误与退出码。

var gwUpdNow = time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)

const gwFakePrefix = "FAKE-GATEWAY "

type gwFakeRunner struct{}

func (gwFakeRunner) Run(_ context.Context, cmd update.Command) ([]byte, error) {
	b, err := os.ReadFile(cmd.Path)
	if err != nil {
		return nil, err
	}
	s := string(b)
	if len(cmd.Args) != 1 || cmd.Args[0] != "--version" || !strings.HasPrefix(s, gwFakePrefix) {
		return nil, errors.New("不是假二进制或参数不对")
	}
	return []byte("duohelm-gateway " + strings.TrimSpace(strings.TrimPrefix(s, gwFakePrefix)) + "\n"), nil
}

type gwUpd struct {
	t       *testing.T
	dir     string // 安装目录
	exe     string
	off     string // 离线目录
	pub     ed25519.PublicKey
	priv    ed25519.PrivateKey
	current string
}

func gwExeName() string {
	if runtime.GOOS == "windows" {
		return "duohelm-gateway.exe"
	}
	return "duohelm-gateway"
}

func newGwUpd(t *testing.T, current string) *gwUpd {
	t.Helper()
	u := &gwUpd{t: t, current: current, dir: t.TempDir(), off: t.TempDir()}
	u.pub, u.priv, _ = ed25519.GenerateKey(bytes.NewReader(bytes.Repeat([]byte{3}, 64)))
	u.exe = filepath.Join(u.dir, gwExeName())
	if err := os.WriteFile(u.exe, []byte(gwFakePrefix+current+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(u.dir, update.ChannelMarkerName), []byte("archive\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return u
}

// publish 在离线目录里放签名清单与更新包；component 为清单里制品的组件名。
func (u *gwUpd) publish(version, component string) string {
	u.t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	body := []byte(gwFakePrefix + version + "\n")
	if err := tw.WriteHeader(&tar.Header{Name: gwExeName(), Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
		u.t.Fatal(err)
	}
	_, _ = tw.Write(body)
	_ = tw.Close()
	_ = gz.Close()
	sum := sha256.Sum256(buf.Bytes())
	sha := hex.EncodeToString(sum[:])
	name := "gw-" + version + ".tar.gz"
	manifest := []byte(fmt.Sprintf(`{"schema_version":1,"version":%q,"published_at":"2026-12-01T00:00:00Z","expires_at":"2027-03-01T00:00:00Z","min_from_version":"1.0.0",`+
		`"artifacts":[{"os":"linux","arch":"amd64","component":%q,"channel":"archive","url":"https://127.0.0.1:9/%s","sha256":%q,"size":%d,"format":"tar.gz"}]}`,
		version, component, name, sha, buf.Len()))
	sig, err := update.MarshalSignature("release", ed25519.Sign(u.priv, manifest))
	if err != nil {
		u.t.Fatal(err)
	}
	for n, b := range map[string][]byte{"manifest.json": manifest, "manifest.json.sig": sig, name: buf.Bytes()} {
		if err := os.WriteFile(filepath.Join(u.off, n), b, 0o644); err != nil {
			u.t.Fatal(err)
		}
	}
	return sha
}

func (u *gwUpd) env() Env {
	return Env{
		Version: u.current,
		Update: updatecli.Env{
			TrustKeys: map[string]ed25519.PublicKey{"release": u.pub},
			OS:        "linux", Arch: "amd64",
			Detect:    func() (update.Detection, error) { return update.DetectChannel(u.exe) },
			Installer: update.InstallerOptions{Runner: gwFakeRunner{}},
			Now:       func() time.Time { return gwUpdNow },
		},
	}
}

func (u *gwUpd) content() string {
	u.t.Helper()
	b, err := os.ReadFile(u.exe)
	if err != nil {
		u.t.Fatal(err)
	}
	return string(b)
}

func TestUpdateCheckOffline(t *testing.T) {
	testsandbox.New(t)
	u := newGwUpd(t, "1.2.0")
	sha := u.publish("1.3.0", "duohelm-gateway")
	r := call(t, u.env(), "update", "check", "--offline-dir", u.off, "--json")
	if r.code != 0 || !strings.Contains(r.stdout, `"component": "duohelm-gateway"`) || !strings.Contains(r.stdout, `"latest_version": "1.3.0"`) || !strings.Contains(r.stdout, sha) {
		t.Fatalf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
	r = call(t, u.env(), "update", "check", "--offline-dir", u.off)
	if r.code != 0 || !strings.Contains(r.stdout, "duohelm-gateway 有可用更新：1.2.0 → 1.3.0") {
		t.Fatalf("人类输出: code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
}

// 清单里只有 duohelm 组件的制品：网关按自己的组件名 duohelm-gateway 选择，找不到就不给制品（不会错拿 duohelm 的包）。
func TestUpdateSelectsGatewayComponent(t *testing.T) {
	testsandbox.New(t)
	u := newGwUpd(t, "1.2.0")
	u.publish("1.3.0", "duohelm")
	r := call(t, u.env(), "update", "check", "--offline-dir", u.off, "--json")
	if r.code != 0 || strings.Contains(r.stdout, `"artifact"`) {
		t.Fatalf("code=%d err=%v stdout=%q", r.code, r.err, r.stdout)
	}
	r = call(t, u.env(), "update", "apply", "--yes", "--offline-dir", u.off)
	if r.code != 1 || !errors.Is(r.err, update.ErrNoArtifact) || u.content() != gwFakePrefix+"1.2.0\n" {
		t.Fatalf("code=%d err=%v content=%q", r.code, r.err, u.content())
	}
}

func TestUpdateApplyOfflineReplacesBinary(t *testing.T) {
	testsandbox.New(t)
	u := newGwUpd(t, "1.2.0")
	sha := u.publish("1.3.0", "duohelm-gateway")
	r := call(t, u.env(), "update", "apply", "--yes", "--json", "--offline-dir", u.off, "--data-dir", t.TempDir())
	if r.code != 0 || !strings.Contains(r.stdout, `"updated": true`) || !strings.Contains(r.stdout, sha) {
		t.Fatalf("code=%d err=%v stdout=%q stderr=%q", r.code, r.err, r.stdout, r.stderr)
	}
	if got := u.content(); got != gwFakePrefix+"1.3.0\n" {
		t.Fatalf("可执行文件内容 = %q", got)
	}
	es, _ := os.ReadDir(u.dir)
	if len(es) != 2 {
		t.Errorf("安装目录应只剩主二进制与标记，实际 %d 项", len(es))
	}
}

// 网关在这个数据目录上运行：它没有停机接口，更新被拒绝，且不替换任何文件。
func TestUpdateApplyRefusedWhileGatewayRunning(t *testing.T) {
	u := newGwUpd(t, "1.2.0")
	u.publish("1.3.0", "duohelm-gateway")
	gw := startGateway(t, Env{}, "")
	r := call(t, u.env(), "update", "apply", "--yes", "--offline-dir", u.off, "--data-dir", gw.dir)
	if r.code != 1 || r.stdout != "" || !strings.Contains(errString(r.err), "网关仍在运行") || !errors.Is(r.err, update.ErrStopDaemonFailed) {
		t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
	}
	if got := u.content(); got != gwFakePrefix+"1.2.0\n" {
		t.Errorf("运行中拒绝更新后可执行文件被改动: %q", got)
	}
	// 网关停止之后同一条命令成功。
	gw.stop()
	r = call(t, u.env(), "update", "apply", "--yes", "--offline-dir", u.off, "--data-dir", gw.dir)
	if r.code != 0 {
		t.Fatalf("网关停止后更新应成功: code=%d err=%v", r.code, r.err)
	}
	if got := u.content(); got != gwFakePrefix+"1.3.0\n" {
		t.Errorf("可执行文件内容 = %q", got)
	}
}

// 状态文件存在但不可信（损坏 / 不是普通文件）是“未知”而不是“没有运行”：更新必须 Fail-Closed 拒绝，不替换任何文件。
// 状态文件被删除后（真正的未运行）同一条命令才成功。
func TestUpdateApplyRefusedWhenGatewayStateUnreadable(t *testing.T) {
	testsandbox.New(t)
	cases := []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{"损坏的 JSON", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"缺字段的 JSON", func(t *testing.T, path string) {
			if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}},
		{"状态文件位置是目录", func(t *testing.T, path string) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := newGwUpd(t, "1.2.0")
			u.publish("1.3.0", "duohelm-gateway")
			dataDir := t.TempDir()
			path := filepath.Join(dataDir, admin.StateFileName)
			tc.setup(t, path)
			r := call(t, u.env(), "update", "apply", "--yes", "--offline-dir", u.off, "--data-dir", dataDir)
			if r.code != 1 || r.stdout != "" || !errors.Is(r.err, update.ErrStopDaemonFailed) || !errors.Is(r.err, apistate.ErrInvalid) {
				t.Fatalf("code=%d stdout=%q err=%v，期望拒绝更新且错误含 ErrStopDaemonFailed 与 ErrInvalid", r.code, r.stdout, r.err)
			}
			if got := u.content(); got != gwFakePrefix+"1.2.0\n" {
				t.Errorf("状态文件不可信时可执行文件被改动: %q", got)
			}
			// 清除不可信的状态文件（等价于确认网关没有运行）后，同一条命令成功。
			if err := os.RemoveAll(path); err != nil {
				t.Fatal(err)
			}
			r = call(t, u.env(), "update", "apply", "--yes", "--offline-dir", u.off, "--data-dir", dataDir)
			if r.code != 0 || u.content() != gwFakePrefix+"1.3.0\n" {
				t.Fatalf("清除状态文件后更新应成功: code=%d err=%v content=%q", r.code, r.err, u.content())
			}
		})
	}
}

func TestUpdateUsageErrors(t *testing.T) {
	testsandbox.New(t)
	u := newGwUpd(t, "1.2.0")
	u.publish("1.3.0", "duohelm-gateway")
	noKeys := u.env()
	noKeys.Update.TrustKeys = nil
	interactive := u.env()
	interactive.Stdin, interactive.IsTerminal = strings.NewReader("update\n"), func(io.Reader) bool { return false }
	cases := []struct {
		name string
		env  Env
		args []string
		want string
	}{
		{"缺子命令", u.env(), []string{"update"}, "缺少子命令"},
		{"apply 非终端且无 --yes", u.env(), []string{"update", "apply", "--offline-dir", u.off}, "--yes"},
		{"apply 标准输入不是终端", interactive, []string{"update", "apply", "--offline-dir", u.off}, "--yes"},
		{"来源互斥", u.env(), []string{"update", "check", "--offline-dir", u.off, "--manifest-url", "https://127.0.0.1:9/manifest.json"}, "互斥"},
		{"没有清单来源", u.env(), []string{"update", "check"}, "--manifest-url"},
		{"没有信任公钥", noKeys, []string{"update", "check", "--offline-dir", u.off}, "--pubkey-file"},
		{"空白 --data-dir", u.env(), []string{"update", "apply", "--yes", "--offline-dir", u.off, "--data-dir", " "}, "--data-dir"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := call(t, tc.env, tc.args...)
			if r.code != 2 || r.stdout != "" || !strings.Contains(errString(r.err), tc.want) {
				t.Fatalf("code=%d stdout=%q err=%v，期望用法错误含 %q", r.code, r.stdout, r.err, tc.want)
			}
		})
	}
	if got := u.content(); got != gwFakePrefix+"1.2.0\n" {
		t.Errorf("用法错误不应改动可执行文件: %q", got)
	}
}

// 篡改离线清单与包体：被拒绝，旧二进制完好。
func TestUpdateRejectsTamperedOfflineFiles(t *testing.T) {
	testsandbox.New(t)
	for name, file := range map[string]string{"清单": "manifest.json", "包体": "gw-1.3.0.tar.gz"} {
		t.Run(name, func(t *testing.T) {
			u := newGwUpd(t, "1.2.0")
			u.publish("1.3.0", "duohelm-gateway")
			p := filepath.Join(u.off, file)
			b, _ := os.ReadFile(p)
			b[len(b)/2] ^= 0xff
			if err := os.WriteFile(p, b, 0o644); err != nil {
				t.Fatal(err)
			}
			r := call(t, u.env(), "update", "apply", "--yes", "--offline-dir", u.off, "--data-dir", t.TempDir())
			if r.code != 1 || r.stdout != "" || (!errors.Is(r.err, update.ErrBadSignature) && !errors.Is(r.err, update.ErrChecksumMismatch) && !errors.Is(r.err, update.ErrInvalidManifest)) {
				t.Fatalf("code=%d stdout=%q err=%v", r.code, r.stdout, r.err)
			}
			if got := u.content(); got != gwFakePrefix+"1.2.0\n" {
				t.Errorf("旧版本被改动: %q", got)
			}
		})
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
