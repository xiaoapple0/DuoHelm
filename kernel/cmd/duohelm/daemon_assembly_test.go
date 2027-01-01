package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/xiaoapple0/duohelm/internal/testsandbox"
	"github.com/xiaoapple0/duohelm/kernel/internal/audit"
	"github.com/xiaoapple0/duohelm/kernel/internal/eventbus"
	"github.com/xiaoapple0/duohelm/kernel/internal/runver"
	"github.com/xiaoapple0/duohelm/kernel/internal/secrets"
	"github.com/xiaoapple0/duohelm/kernel/internal/store"
	"github.com/xiaoapple0/duohelm/kernel/internal/supervisor"
)

// 本文件是 daemon 装配（M2.8b）的端到端测试：全部在 testsandbox 下运行、不联网、不碰真实系统密钥库。
// 审计内容一律在 runDaemon 返回之后才读取（此时锁已释放、全部收尾写入已完成），不在运行中轮询。

// auditRow 是 audit_log 的一行（只取断言需要的列）。
type auditRow struct {
	Seq     int64
	Actor   string
	Action  string
	Payload map[string]any
}

// readAudit 打开数据目录（要求没有 daemon 在使用它）、校验审计链并返回全部记录。
func readAudit(t *testing.T, dataDir string) []auditRow {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("打开数据目录 %s: %v（daemon 退出后锁必须已释放）", dataDir, err)
	}
	defer func() { _ = st.Close() }()
	if _, err := audit.New(st, nil).Verify(ctx); err != nil {
		t.Fatalf("审计链校验失败: %v", err)
	}
	rows, err := st.DB().QueryContext(ctx, `SELECT seq, actor, action, payload FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var payload []byte
		if err := rows.Scan(&r.Seq, &r.Actor, &r.Action, &payload); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(payload, &r.Payload); err != nil {
			t.Fatalf("seq %d 的 payload 不是 JSON 对象: %v", r.Seq, err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func actions(rows []auditRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Action
	}
	return out
}

func countAction(rows []auditRow, action string) int {
	n := 0
	for _, r := range rows {
		if r.Action == action {
			n++
		}
	}
	return n
}

// runOnce 启动 daemon 直到就绪，再取消 ctx 并等它退出，返回退出错误。
func runOnce(t *testing.T, cfg daemonConfig) error {
	t.Helper()
	return startDaemon(t, cfg).stop(t)
}

// runRefused 同步运行 daemon，期望它在启动阶段就返回错误（不会进入等待 ctx 的循环）。
func runRefused(t *testing.T, cfg daemonConfig) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	err := runDaemon(ctx, cfg, discardLogger())
	if err == nil {
		t.Fatal("期望 daemon 拒绝启动，却正常返回了")
	}
	if ctx.Err() != nil {
		t.Fatalf("daemon 没有拒绝启动而是一直运行到超时: %v", err)
	}
	var u *usageError
	if errors.As(err, &u) {
		t.Fatalf("启动阶段的拒绝是运行期错误（退出码 1），不应是用法错误: %v", err)
	}
	return err
}

func writeSecretFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDaemonAssemblyEmptyPluginsDir(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := runOnce(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(dataDir, store.DBFileName)); err != nil || fi.IsDir() {
		t.Fatalf("数据目录与数据库应已创建: %v", err)
	}
	rows := readAudit(t, dataDir)
	if got := strings.Join(actions(rows), ","); got != "kernel.start,kernel.stop" {
		t.Fatalf("空插件目录的审计 = %s，期望 kernel.start,kernel.stop", got)
	}
	start := rows[0]
	if start.Actor != "kernel" || rows[1].Actor != "kernel" {
		t.Errorf("kernel.start / kernel.stop 的 actor 应为 kernel: %q %q", start.Actor, rows[1].Actor)
	}
	if start.Payload["version"] != version {
		t.Errorf("payload.version = %v，期望 %q", start.Payload["version"], version)
	}
	// schema_version 必须是数据库真实的最高迁移版本，不是 0。
	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	want, err := schemaVersion(context.Background(), st)
	_ = st.Close()
	if err != nil || want <= 0 {
		t.Fatalf("schemaVersion = %d, %v", want, err)
	}
	if got, ok := start.Payload["schema_version"].(float64); !ok || int64(got) != want {
		t.Errorf("payload.schema_version = %v，期望 %d", start.Payload["schema_version"], want)
	}
	// 键名里不含 secret 等脱敏子串，值必须是后端名本身而不是 "[REDACTED]"。
	if got := start.Payload["keyring_backend"]; got != "none" {
		t.Errorf("payload.keyring_backend = %v，期望 none（不得被脱敏）", got)
	}
	if start.Payload["version"] == "[REDACTED]" {
		t.Error("version 被脱敏了")
	}
}

// daemon 启动时打开行情库、停机时关闭它：运行中可读写，停机后锁已释放、数据还在，审计序列不变。
func TestDaemonOpensAndClosesMarketDB(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	market := h.ready.Market
	if market == nil {
		t.Fatal("daemonReady.Market 应非 nil")
	}
	write := func(query string) error {
		return market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			_, err := tx.ExecContext(ctx, query)
			return err
		})
	}
	if err := write(`CREATE TABLE probe (x INTEGER)`); err != nil {
		t.Fatalf("运行中写行情库: %v", err)
	}
	if err := write(`INSERT INTO probe VALUES (42)`); err != nil {
		t.Fatalf("运行中写行情库: %v", err)
	}
	var got int
	if err := market.DB().QueryRowContext(ctx, `SELECT x FROM probe`).Scan(&got); err != nil || got != 42 {
		t.Fatalf("运行中读行情库 = %d, %v", got, err)
	}
	if fi, err := os.Stat(filepath.Join(dataDir, store.MarketDBFileName)); err != nil || fi.IsDir() {
		t.Fatalf("行情库文件应在数据目录下: %v", err)
	}
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}
	if err := write(`INSERT INTO probe VALUES (43)`); !errors.Is(err, store.ErrClosed) {
		t.Errorf("停机后行情库应已关闭: %v", err)
	}
	if got := strings.Join(actions(readAudit(t, dataDir)), ","); got != "kernel.start,kernel.stop" {
		t.Errorf("审计 = %s，期望 kernel.start,kernel.stop", got)
	}
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("停机后锁应已释放: %v", err)
	}
	defer func() { _ = st.Close() }()
	reopened, err := st.OpenMarket(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got = 0
	if err := reopened.DB().QueryRowContext(ctx, `SELECT x FROM probe`).Scan(&got); err != nil || got != 42 {
		t.Errorf("停机后行情数据应还在: %d, %v", got, err)
	}
}

// 行情库版本高于本程序：daemon 拒绝启动，不新增审计，锁已释放；换回原文件后能正常启动。
func TestDaemonRefusesIncompatibleMarketDB(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	cfg := daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}
	if err := runOnce(t, cfg); err != nil {
		t.Fatalf("首次运行: %v", err)
	}
	path := filepath.Join(dataDir, store.MarketDBFileName)
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("首次运行应已创建行情库: %v", err)
	}

	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	market, err := st.OpenMarket(ctx)
	if err == nil {
		err = market.WithWriteTx(ctx, func(tx *store.WriteTx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at_ns) VALUES (9999, 'future', 0)`)
			return err
		})
	}
	if err := errors.Join(err, st.Close()); err != nil {
		t.Fatalf("把行情库改成更高版本: %v", err)
	}

	err = runRefused(t, cfg)
	if !errors.Is(err, store.ErrSchemaTooNew) || !strings.Contains(err.Error(), store.MarketDBFileName) {
		t.Errorf("err = %v，期望带 %s 的 ErrSchemaTooNew", err, store.MarketDBFileName)
	}
	if got := strings.Join(actions(readAudit(t, dataDir)), ","); got != "kernel.start,kernel.stop" {
		t.Errorf("拒绝启动不应新增审计: %s", got)
	}

	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runOnce(t, cfg); err != nil {
		t.Fatalf("恢复行情库后应能正常启动: %v", err)
	}
}

// 用真实的 sim-echo：审计依次是 kernel.start、该插件的 plugin.state 序列、kernel.stop，且 Verify 通过。
func TestDaemonAssemblySimEcho(t *testing.T) {
	pluginsDir, err := filepath.Abs("../../../plugins")
	if err != nil {
		t.Fatal(err)
	}
	py := filepath.Join(pluginsDir, "sim-echo", ".venv", "bin", "python")
	if runtime.GOOS == "windows" {
		py = filepath.Join(pluginsDir, "sim-echo", ".venv", "Scripts", "python.exe")
	}
	if _, err := os.Stat(py); err != nil {
		t.Fatalf("sim-echo 的 .venv 解释器不可用（%v）：请先执行 uv sync --frozen --directory plugins/sim-echo", err)
	}
	sb := testsandbox.New(t)
	t.Setenv("PYTHONDONTWRITEBYTECODE", "1")
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{
		PluginsDir: pluginsDir, RuntimeDir: sb.Tmp, DataDir: dataDir,
		tune: func(o *supervisor.Options) { o.HandshakeTimeout = 30 * time.Second },
	})
	waitState(t, h.mgr, "sim-echo", supervisor.StateActive, 120*time.Second)
	if err := h.stop(t); err != nil {
		t.Fatalf("停机失败: %v", err)
	}

	rows := readAudit(t, dataDir)
	if len(rows) < 4 {
		t.Fatalf("审计记录过少: %v", actions(rows))
	}
	if rows[0].Action != "kernel.start" || rows[len(rows)-1].Action != "kernel.stop" {
		t.Fatalf("审计应以 kernel.start 开头、kernel.stop 结尾: %v", actions(rows))
	}
	states := rows[1 : len(rows)-1]
	prevTo := "off"
	var sawActive bool
	for _, r := range states {
		if r.Action != "plugin.state" {
			t.Fatalf("kernel.start 与 kernel.stop 之间只应有 plugin.state: %v", actions(rows))
		}
		if r.Actor != "plugin:cn.duohelm.sim.echo" || r.Payload["plugin_id"] != "cn.duohelm.sim.echo" {
			t.Errorf("清单可读的插件应以 plugin:<id> 为 actor: %+v", r)
		}
		if r.Payload["plugin_dir"] != "sim-echo" {
			t.Errorf("payload.plugin_dir = %v，期望目录名 sim-echo", r.Payload["plugin_dir"])
		}
		if _, ok := r.Payload["reason"]; !ok {
			t.Errorf("payload 缺 reason: %+v", r.Payload)
		}
		if r.Payload["from"] != prevTo {
			t.Errorf("状态链断裂：from=%v，上一条 to=%v", r.Payload["from"], prevTo)
		}
		prevTo, _ = r.Payload["to"].(string)
		sawActive = sawActive || prevTo == "active"
	}
	if !sawActive || prevTo != "off" {
		t.Errorf("sim-echo 应经过 active 并以 off 结束，最后一条 to=%q active=%v", prevTo, sawActive)
	}
}

func TestDaemonRejectsSecondInstanceOnSameDataDir(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	err := runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	if !errors.Is(err, store.ErrLocked) {
		t.Fatalf("同一数据目录的第二个实例应因单实例锁被拒绝，实际: %v", err)
	}
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}
	// 被拒绝的实例没有写入任何审计，第一个实例的链完整。
	if got := strings.Join(actions(readAudit(t, dataDir)), ","); got != "kernel.start,kernel.stop" {
		t.Errorf("审计 = %s", got)
	}
}

// 篡改的记录取 seq 2（不是 1），证明报告的是“第一个出错的 seq”而不是固定值；拒绝后不得新增任何记录，锁必须已释放。
func TestDaemonRefusesToStartOnTamperedAuditChain(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := runOnce(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	err = st.WithWriteTx(context.Background(), func(tx *store.WriteTx) error {
		for _, name := range []string{"audit_log_no_update", "audit_log_no_delete", "audit_log_no_overwrite"} {
			if _, err := tx.ExecContext(context.Background(), `DROP TRIGGER `+name); err != nil {
				return err
			}
		}
		_, err := tx.ExecContext(context.Background(), `UPDATE audit_log SET payload = x'7b2261223a317d' WHERE seq = 2`)
		return err
	})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}

	err = runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	if !errors.Is(err, audit.ErrChainInvalid) {
		t.Fatalf("篡改后应以审计链校验失败拒绝启动: %v", err)
	}
	var ve *audit.VerifyError
	if !errors.As(err, &ve) || ve.Seq != 2 {
		t.Fatalf("应报告第一个出错的 seq=2，实际 %+v（%v）", ve, err)
	}
	if !strings.Contains(err.Error(), "seq") || !strings.Contains(err.Error(), "2") {
		t.Errorf("错误文本应给出出错的 seq: %v", err)
	}
	// 直接数行：Verify 已经不会通过，不能用 readAudit。
	st, err = store.Open(context.Background(), dataDir) // 同时证明拒绝启动后锁已释放
	if err != nil {
		t.Fatalf("拒绝启动后数据目录的锁应已释放: %v", err)
	}
	defer func() { _ = st.Close() }()
	var n int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM audit_log`).Scan(&n); err != nil || n != 2 {
		t.Errorf("拒绝启动不得新增审计记录：count=%d err=%v", n, err)
	}
}

func TestDaemonBrokenManifestIsAuditedAsKernelActor(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "broken", "这不是 toml [[[")
	dataDir := filepath.Join(t.TempDir(), "data")
	h := startDaemon(t, daemonConfig{PluginsDir: root, RuntimeDir: t.TempDir(), DataDir: dataDir})
	waitState(t, h.mgr, "broken", supervisor.StateFailed, 30*time.Second)
	if err := h.stop(t); err != nil {
		t.Fatal(err)
	}

	rows := readAudit(t, dataDir)
	var found *auditRow
	for i, r := range rows {
		if r.Action == "plugin.state" && r.Payload["to"] == "failed" {
			found = &rows[i]
		}
	}
	if found == nil {
		t.Fatalf("损坏清单的插件应有 to=failed 的 plugin.state 审计: %v", actions(rows))
	}
	if found.Actor != "kernel" {
		t.Errorf("清单读不出（pluginID 为空）时 actor 应为 kernel，实际 %q", found.Actor)
	}
	if found.Payload["plugin_dir"] != "broken" {
		t.Errorf("payload.plugin_dir = %v，期望目录名 broken", found.Payload["plugin_dir"])
	}
	if id, ok := found.Payload["plugin_id"]; !ok || id != "" {
		t.Errorf("payload.plugin_id 应存在且为空串，实际 %v（存在=%v）", id, ok)
	}
	if rows[len(rows)-1].Action != "kernel.stop" {
		t.Errorf("kernel.stop 必须是最后一条: %v", actions(rows))
	}
}

func TestDaemonFileBackendWrongPassphraseRefusesWithoutKernelStart(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	// 口令文件必须仅本人可访问（Windows 上校验 DACL）：放进私有目录，不依赖 t.TempDir() 继承自宿主 %TEMP% 的 ACE。
	pwDir := filepath.Join(t.TempDir(), "pwdir")
	mkPrivateDir(t, pwDir)
	pw := filepath.Join(pwDir, "pw")
	writeSecretFile(t, pw, "correct horse\n")
	cfg := daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir, SecretsBackend: "file", SecretsPassphraseFile: pw}

	// 基线：正确口令创建 secrets.enc，kernel.start 报告后端名 file（不被脱敏）。
	if err := runOnce(t, cfg); err != nil {
		t.Fatalf("正确口令应能启动: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dataDir, "secrets.enc")); err != nil {
		t.Fatalf("file 后端应在数据目录创建 secrets.enc: %v", err)
	}
	before := readAudit(t, dataDir)
	if countAction(before, "kernel.start") != 1 || before[0].Payload["keyring_backend"] != "file" {
		t.Fatalf("基线审计不符: %+v", before)
	}

	writeSecretFile(t, pw, "wrong passphrase\n")
	err := runRefused(t, cfg)
	if !errors.Is(err, secrets.ErrBadPassphrase) {
		t.Fatalf("错误口令应返回 ErrBadPassphrase: %v", err)
	}
	after := readAudit(t, dataDir) // 同时证明失败后锁已释放且链完好
	if len(after) != len(before) || countAction(after, "kernel.start") != 1 {
		t.Errorf("口令错误时不得写 kernel.start（也不写 kernel.stop）：前 %v 后 %v", actions(before), actions(after))
	}
}

// fakeSecrets 替代真实的系统密钥库。
type fakeSecrets struct {
	mu     sync.Mutex
	closed int
}

func (*fakeSecrets) Set(context.Context, string, []byte) error { return secrets.ErrUnavailable }
func (*fakeSecrets) Get(context.Context, string) ([]byte, error) {
	return nil, secrets.ErrNotFound
}
func (*fakeSecrets) Delete(context.Context, string) error { return secrets.ErrNotFound }
func (f *fakeSecrets) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func TestDaemonKeyringBackendViaInjectedOpener(t *testing.T) {
	testsandbox.New(t)

	t.Run("不可用时拒绝启动且不写 kernel.start", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		var got secrets.Options
		err := runRefused(t, daemonConfig{
			PluginsDir: t.TempDir(), DataDir: dataDir, SecretsBackend: "keyring",
			openSecrets: func(_ context.Context, o secrets.Options) (secrets.Store, error) {
				got = o
				return nil, secrets.ErrUnavailable
			},
		})
		if !errors.Is(err, secrets.ErrUnavailable) {
			t.Fatalf("err = %v", err)
		}
		if got.Backend != secrets.BackendKeyring {
			t.Errorf("keyring 应映射为 BackendKeyring，实际 %q", got.Backend)
		}
		if rows := readAudit(t, dataDir); len(rows) != 0 {
			t.Errorf("系统密钥库不可用时不得写任何审计: %v", actions(rows))
		}
	})

	t.Run("可用时报告 keyring 并在停机时关闭", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "data")
		fake := &fakeSecrets{}
		if err := runOnce(t, daemonConfig{
			PluginsDir: t.TempDir(), DataDir: dataDir, SecretsBackend: "keyring",
			openSecrets: func(context.Context, secrets.Options) (secrets.Store, error) { return fake, nil },
		}); err != nil {
			t.Fatal(err)
		}
		rows := readAudit(t, dataDir)
		if rows[0].Payload["keyring_backend"] != "keyring" {
			t.Errorf("payload.keyring_backend = %v", rows[0].Payload["keyring_backend"])
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if fake.closed == 0 {
			t.Error("停机时应关闭密钥库")
		}
	})
}

// none 后端绝不调用密钥库打开函数（M2 默认不触碰系统密钥库）。
func TestDaemonNoneBackendNeverOpensSecrets(t *testing.T) {
	testsandbox.New(t)
	called := false
	if err := runOnce(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: filepath.Join(t.TempDir(), "data"),
		openSecrets: func(context.Context, secrets.Options) (secrets.Store, error) {
			called = true
			return nil, errors.New("不应被调用")
		},
	}); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Error("--secrets-backend none 不得打开密钥库")
	}
}

// 省略 --data-dir 时落在 <os.UserConfigDir()>/duohelm（沙箱把它重定向到测试私有目录），端到端确认数据库真的建在那里。
func TestDaemonDefaultDataDirEndToEnd(t *testing.T) {
	sb := testsandbox.New(t)
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(base, "duohelm")
	if !strings.HasPrefix(dataDir, sb.Root) {
		t.Fatalf("沙箱没有把用户配置目录重定向到测试目录: %s", dataDir)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cfg := daemonConfig{PluginsDir: t.TempDir(), ready: func(daemonReady) { cancel() }}
	if err := runDaemon(ctx, cfg, discardLogger()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(actions(readAudit(t, dataDir)), ","); got != "kernel.start,kernel.stop" {
		t.Errorf("默认数据目录下的审计 = %s", got)
	}
}

func TestResolveDataDirDefault(t *testing.T) {
	sb := testsandbox.New(t)
	got, err := resolveDataDir("")
	if err != nil {
		t.Fatal(err)
	}
	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(base, "duohelm"); got != want {
		t.Errorf("默认数据目录 = %q，期望 %q", got, want)
	}
	if !strings.HasPrefix(got, sb.Root) {
		t.Errorf("沙箱下默认数据目录应在沙箱内: %q（沙箱 %q）", got, sb.Root)
	}
	rel, err := resolveDataDir("data")
	if err != nil || !filepath.IsAbs(rel) {
		t.Errorf("相对的 --data-dir 应转成绝对路径: %q, %v", rel, err)
	}
	if _, err := resolveDataDir("  "); err == nil {
		t.Error("纯空白的数据目录应被拒绝，而不是被当作当前目录下的空白名路径")
	}
}

// 校验失败（插件目录、重复插件 ID）发生在打开数据目录之前：不留下任何数据目录。
func TestDaemonBadPluginsDirLeavesNoDataDir(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "one", manifestFor("cn.test.same"))
	writePlugin(t, root, "two", manifestFor("cn.test.same"))
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := runRefused(t, daemonConfig{PluginsDir: root, DataDir: dataDir}); !strings.Contains(err.Error(), "cn.test.same") {
		t.Errorf("重复插件 ID 应被拒绝并指出该 ID: %v", err)
	}
	_ = runRefused(t, daemonConfig{PluginsDir: filepath.Join(root, "nope"), DataDir: dataDir})
	if _, err := os.Stat(dataDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("参数校验失败时不应创建数据目录，Stat: %v", err)
	}
}

// kernel.start 之后的启动失败也要写 kernel.stop 并释放锁。用负的握手时限让 supervisor.New 报错来触发。
func TestDaemonStartupFailureAfterKernelStartWritesKernelStop(t *testing.T) {
	testsandbox.New(t)
	root := t.TempDir()
	writePlugin(t, root, "p", manifestFor("cn.test.p"))
	dataDir := filepath.Join(t.TempDir(), "data")
	err := runRefused(t, daemonConfig{
		PluginsDir: root, DataDir: dataDir,
		tune: func(o *supervisor.Options) { o.HandshakeTimeout = -1 },
	})
	if !strings.Contains(err.Error(), "Supervisor") {
		t.Errorf("应是创建 Supervisor 失败: %v", err)
	}
	rows := readAudit(t, dataDir)
	if got := strings.Join(actions(rows), ","); got != "kernel.start,kernel.stop" {
		t.Fatalf("审计 = %s，期望 kernel.start,kernel.stop", got)
	}
	if rows[1].Payload["reason"] != "startup_failed" {
		t.Errorf("kernel.stop 的 reason = %v", rows[1].Payload["reason"])
	}
}

// statePump：回调不阻塞、按先进先出写审计并发布事件，close 之后排空；actor 的派生规则与 payload 键。
func TestStatePump(t *testing.T) {
	testsandbox.New(t)
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	alog := audit.New(st, nil)
	bus := eventbus.New(eventbus.Options{})
	defer bus.Close()
	sub := bus.Subscribe("plugin", 64)
	defer sub.Close()

	pump := newStatePump(ctx, alog, bus, discardLogger())
	cb1 := pump.callback("dir-one")
	cb2 := pump.callback("dir-two")
	cb1("cn.test.one", supervisor.StateOff, supervisor.StateStarting, "启动")
	cb2("", supervisor.StateOff, supervisor.StateFailed, "清单损坏")
	cb1("cn.test.one", supervisor.StateStarting, supervisor.StateActive, "握手通过")
	pump.close()
	pump.close() // 幂等
	pump.callback("late")("cn.test.late", supervisor.StateOff, supervisor.StateStarting, "关闭后")

	var events []PluginStateEvent
	for len(sub.C()) > 0 {
		ev := <-sub.C()
		if ev.Topic != "plugin.state" {
			t.Fatalf("Topic = %q", ev.Topic)
		}
		events = append(events, ev.Payload.(PluginStateEvent))
	}
	if len(events) != 3 || events[0].PluginDir != "dir-one" || events[1].PluginDir != "dir-two" || events[2].To != supervisor.StateActive {
		t.Fatalf("事件应按回调顺序发布且关闭后的不再发布: %+v", events)
	}

	rows := make([]auditRow, 0, 3)
	dbRows, err := st.DB().QueryContext(ctx, `SELECT seq, actor, action, payload FROM audit_log ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = dbRows.Close() }()
	for dbRows.Next() {
		var r auditRow
		var p []byte
		if err := dbRows.Scan(&r.Seq, &r.Actor, &r.Action, &p); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(p, &r.Payload); err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
	if len(rows) != 3 {
		t.Fatalf("应写 3 条审计（关闭后的回调被丢弃）: %+v", rows)
	}
	wantActor := []string{"plugin:cn.test.one", "kernel", "plugin:cn.test.one"}
	for i, r := range rows {
		if r.Action != "plugin.state" || r.Actor != wantActor[i] {
			t.Errorf("第 %d 条 = %s / %s，期望 plugin.state / %s", i+1, r.Action, r.Actor, wantActor[i])
		}
		for _, k := range []string{"plugin_id", "plugin_dir", "from", "to", "reason"} {
			if _, ok := r.Payload[k]; !ok {
				t.Errorf("第 %d 条 payload 缺 %s: %v", i+1, k, r.Payload)
			}
		}
	}
	if rows[1].Payload["plugin_id"] != "" || rows[1].Payload["plugin_dir"] != "dir-two" || rows[1].Payload["to"] != "failed" {
		t.Errorf("空 pluginID 那条 payload = %v", rows[1].Payload)
	}
}

// 停用插件（含排空队列）耗时很长时，scheduler.Stop 与 kernel.stop 仍须拿到完整的收尾预算：
// 超时预算只能在插件停用与队列排空之后开始计时，否则慢停的插件会让 kernel.stop 因 DeadlineExceeded 丢失。
func TestDaemonShutdownBudgetStartsAfterPluginsStopped(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	err := runOnce(t, daemonConfig{
		PluginsDir: t.TempDir(), DataDir: dataDir,
		// 两个方向都留足余量：睡眠远大于预算（旧实现必然失败），预算又远大于 Stop + 一次 fsync 写入（慢 CI、-race 下也够）。
		shutdownTimeout:   2 * time.Second,
		beforeStopPlugins: func() { time.Sleep(3 * time.Second) },
	})
	if err != nil {
		t.Fatalf("慢停插件不应耗尽收尾预算: %v", err)
	}
	if got := strings.Join(actions(readAudit(t, dataDir)), ","); got != "kernel.start,kernel.stop" {
		t.Errorf("审计 = %s，期望 kernel.start,kernel.stop", got)
	}
}

// 更新后新版本 daemon 启动：版本与上次不同，补写 kernel.updated（from_version、to_version），且在 kernel.start 之前；
// 同版本重启不再写；第一次启动（没有上次版本）也不写。内核没有运行时 duohelm update 不写任何审计，这条是唯一的更新审计。
func TestDaemonWritesKernelUpdatedWhenVersionChanges(t *testing.T) {
	testsandbox.New(t)
	old := version
	t.Cleanup(func() { version = old })
	dataDir := filepath.Join(t.TempDir(), "data")
	run := func(v string) {
		t.Helper()
		version = v
		if err := runOnce(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}); err != nil {
			t.Fatalf("版本 %s 的 daemon 停机失败: %v", v, err)
		}
	}
	run("1.0.0")
	run("1.0.0")
	if rows := readAudit(t, dataDir); countAction(rows, "kernel.updated") != 0 {
		t.Fatalf("第一次启动与同版本重启都不应写 kernel.updated: %v", actions(rows))
	}
	run("1.1.0")
	rows := readAudit(t, dataDir)
	if got := strings.Join(actions(rows), ","); got != "kernel.start,kernel.stop,kernel.start,kernel.stop,kernel.updated,kernel.start,kernel.stop" {
		t.Fatalf("审计序列 = %s", got)
	}
	up := rows[4]
	if up.Actor != "kernel" || up.Payload["from_version"] != "1.0.0" || up.Payload["to_version"] != "1.1.0" {
		t.Fatalf("kernel.updated 不符合预期: %+v", up)
	}
	if rows[5].Payload["version"] != "1.1.0" {
		t.Errorf("kernel.start 应记录新版本: %+v", rows[5].Payload)
	}
}

// 上次版本的记录行损坏：未知不等于“没有记录”，拒绝启动，且此时还没有写 kernel.start。
func TestDaemonRefusesToStartOnCorruptRunVersion(t *testing.T) {
	testsandbox.New(t)
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := runOnce(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir}); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatal(err)
	}
	err = st.WithWriteTx(context.Background(), func(tx *store.WriteTx) error {
		_, err := tx.ExecContext(context.Background(), `UPDATE kernel_run_version SET version = X'31'`)
		return err
	})
	_ = st.Close()
	if err != nil {
		t.Fatal(err)
	}
	err = runRefused(t, daemonConfig{PluginsDir: t.TempDir(), DataDir: dataDir})
	if !errors.Is(err, runver.ErrCorrupt) {
		t.Fatalf("损坏的运行版本记录应拒绝启动: %v", err)
	}
	if rows := readAudit(t, dataDir); countAction(rows, "kernel.start") != 1 || countAction(rows, "kernel.stop") != 1 {
		t.Fatalf("拒绝启动不得写 kernel.start / kernel.stop: %v", actions(rows))
	}
}
