package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// fakeInstaller 是假渠道：把调用顺序记进共享的 events，并在 Install 时核对暂存文件。
type fakeInstaller struct {
	events      *[]string
	channel     string
	installErr  error
	rollbackErr error
	onInstall   func(ctx context.Context, req InstallRequest)

	gotReq        InstallRequest
	installBytes  []byte
	rollbackCtxOK bool
}

func (f *fakeInstaller) Channel() string { return f.channel }

func (f *fakeInstaller) Install(ctx context.Context, req InstallRequest) error {
	*f.events = append(*f.events, "install")
	f.gotReq = req
	f.installBytes, _ = os.ReadFile(req.ArtifactPath)
	if f.onInstall != nil {
		f.onInstall(ctx, req)
	}
	return f.installErr
}

func (f *fakeInstaller) Rollback(ctx context.Context, _ InstallRequest) error {
	*f.events = append(*f.events, "rollback")
	f.rollbackCtxOK = ctx.Err() == nil
	return f.rollbackErr
}

type harness struct {
	t       *testing.T
	events  []string
	mirror  *mirror
	body    []byte
	u       *Updater
	inst    *fakeInstaller
	parent  string
	manif   []byte
	sig     []byte
	req     ApplyRequest
	stopErr error
	guard   error
}

// newHarness 构造一份指向模拟镜像的合法清单（1.2.0，渠道 archive）与全部假依赖，当前版本 1.1.0。
func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, body: payload}
	h.mirror = newMirror(t, bodyHandler(h.body))
	h.parent = t.TempDir()
	h.inst = &fakeInstaller{events: &h.events, channel: ChannelArchive}
	h.u = &Updater{
		Verifier:      newVerifier(t, testNow, "release"),
		Downloader:    h.mirror.downloader(),
		StagingParent: h.parent,
		Installer:     h.inst,
		Guard: GuardFunc(func(context.Context, Plan) error {
			h.events = append(h.events, "guard")
			return h.guard
		}),
		StopDaemon: func(context.Context) error {
			h.events = append(h.events, "stop")
			return h.stopErr
		},
	}
	h.setManifest(h.mirror.artifact(h.body, "/duohelm-linux-amd64.tar.gz"))
	h.req = ApplyRequest{ManifestRaw: h.manif, SigRaw: h.sig, CurrentVersion: "1.1.0", OS: "linux", Arch: "amd64", Component: "duohelm"}
	return h
}

func (h *harness) setManifest(a Artifact) {
	h.t.Helper()
	raw := mutateManifest(h.t, func(m map[string]any) {
		m["artifacts"] = []any{map[string]any{
			"os": a.OS, "arch": a.Arch, "component": a.Component, "channel": a.Channel,
			"url": a.URL, "sha256": a.SHA256, "size": a.Size, "format": a.Format,
		}}
	})
	h.manif, h.sig = signed(h.t, raw)
	h.req.ManifestRaw, h.req.SigRaw = h.manif, h.sig
}

func (h *harness) apply() (*ApplyResult, error) {
	h.t.Helper()
	return h.u.Apply(context.Background(), h.req)
}

func (h *harness) wantEvents(want ...string) {
	h.t.Helper()
	if len(h.events) != len(want) || (len(want) > 0 && !reflect.DeepEqual(h.events, want)) {
		h.t.Fatalf("调用顺序应为 %v，实际 %v", want, h.events)
	}
}

// 暂存目录（含下载的制品）在 Apply 返回后必须已被清理，父目录里不留任何东西。
func (h *harness) wantNoLeftovers() {
	h.t.Helper()
	if n := entries(h.t, h.parent); len(n) != 0 {
		h.t.Fatalf("Apply 返回后暂存父目录应为空，残留 %v", n)
	}
}

func TestApplyRunsStagesInFixedOrderOnSuccess(t *testing.T) {
	h := newHarness(t)
	res, err := h.apply()
	if err != nil {
		t.Fatal(err)
	}
	h.wantEvents("guard", "stop", "install")
	if string(h.inst.installBytes) != string(h.body) {
		t.Fatal("Install 时制品文件应是已校验的下载内容")
	}
	if filepath.Dir(h.inst.gotReq.ArtifactPath) != h.inst.gotReq.StagingDir || filepath.Dir(h.inst.gotReq.StagingDir) != h.parent {
		t.Fatalf("制品必须在 StagingParent 下的私有暂存目录内：%+v", h.inst.gotReq)
	}
	p := h.inst.gotReq.Plan
	if p.CurrentVersion != "1.1.0" || p.TargetVersion != "1.2.0" || p.Channel != ChannelArchive || p.Artifact.URL == "" {
		t.Fatalf("计划不符：%+v", p)
	}
	if !res.DaemonStopped || res.RolledBack || res.TargetVersion != "1.2.0" {
		t.Fatalf("结果不符：%+v", res)
	}
	h.wantNoLeftovers()
}

// 验签、防冻结、防降级与 dev 构建都在任何网络请求与副作用之前拒绝。
func TestApplyManifestRejectionsHappenBeforeAnySideEffect(t *testing.T) {
	cases := []struct {
		name string
		mut  func(h *harness)
		want error
	}{
		{"清单被篡改", func(h *harness) { h.req.ManifestRaw = []byte(strings.Replace(string(h.manif), "1.2.0", "1.9.0", 1)) }, ErrBadSignature},
		{"未知 key_id", func(h *harness) { h.req.SigRaw = signWith(t, "release", "other", h.manif) }, ErrUnknownKey},
		{"清单已过期", func(h *harness) { h.u.Verifier = newVerifier(t, testNow.AddDate(1, 0, 0), "release") }, ErrManifestExpired},
		{"降级", func(h *harness) { h.req.CurrentVersion = "1.3.0" }, ErrDowngrade},
		{"已是最新", func(h *harness) { h.req.CurrentVersion = "1.2.0" }, ErrUpToDate},
		{"低于 min_from_version", func(h *harness) { h.req.CurrentVersion = "0.9.0" }, ErrBelowMinFrom},
		{"dev 构建", func(h *harness) { h.req.CurrentVersion = DevVersion }, ErrDevVersion},
		{"清单里没有匹配的渠道", func(h *harness) { h.inst.channel = ChannelNSIS }, ErrNoArtifact},
		{"清单里没有匹配的平台", func(h *harness) { h.req.OS = "darwin" }, ErrNoArtifact},
	}
	for _, c := range cases {
		h := newHarness(t)
		c.mut(h)
		res, err := h.apply()
		if !errors.Is(err, c.want) {
			t.Errorf("%s：期望 %v，实际 %v", c.name, c.want, err)
		}
		if res == nil || res.DaemonStopped || res.RolledBack {
			t.Errorf("%s：结果不符 %+v", c.name, res)
		}
		h.wantEvents()
		if h.mirror.hits.Load() != 0 {
			t.Errorf("%s：清单不可信时不得发出任何下载请求", c.name)
		}
		h.wantNoLeftovers()
	}
}

func TestApplyChecksumMismatchStopsBeforeGuard(t *testing.T) {
	h := newHarness(t)
	a := h.mirror.artifact(h.body, "/x")
	a.SHA256 = strings.Repeat("0", 64) // 清单声明的摘要与镜像实际内容不符
	h.setManifest(a)
	res, err := h.apply()
	if !errors.Is(err, ErrChecksumMismatch) {
		t.Fatalf("应返回 ErrChecksumMismatch，实际 %v", err)
	}
	h.wantEvents() // 没有门禁、没有停机、没有安装
	if res.DaemonStopped {
		t.Fatal("不得停 daemon")
	}
	h.wantNoLeftovers()
}

func TestApplyNonAllowlistedSourceNeverReachesMirror(t *testing.T) {
	h := newHarness(t)
	h.u.Downloader = &Downloader{Sources: []string{"updates.invalid:443"}, tlsConfig: h.u.Downloader.tlsConfig}
	_, err := h.apply()
	if err == nil || !strings.Contains(err.Error(), "白名单") {
		t.Fatalf("白名单外的制品源应被 egress 拒绝，实际 %v", err)
	}
	h.wantEvents()
	if h.mirror.hits.Load() != 0 {
		t.Fatal("镜像不应收到请求")
	}
	h.wantNoLeftovers()
}

func TestApplyGuardRejectionDoesNotStopDaemonOrInstall(t *testing.T) {
	h := newHarness(t)
	h.guard = errors.New("存在活跃的阻断任务")
	res, err := h.apply()
	if !errors.Is(err, ErrGuardRejected) || !strings.Contains(err.Error(), "活跃的阻断任务") {
		t.Fatalf("应返回 ErrGuardRejected 并保留原因，实际 %v", err)
	}
	h.wantEvents("guard")
	if res.DaemonStopped || res.RolledBack {
		t.Fatalf("结果不符 %+v", res)
	}
	h.wantNoLeftovers()
}

func TestApplyStopDaemonFailureAbortsBeforeInstall(t *testing.T) {
	h := newHarness(t)
	h.stopErr = errors.New("端口 60000 仍在监听")
	res, err := h.apply()
	if !errors.Is(err, ErrStopDaemonFailed) || !errors.Is(err, h.stopErr) {
		t.Fatalf("应返回 ErrStopDaemonFailed 并保留原因，实际 %v", err)
	}
	h.wantEvents("guard", "stop") // 没有 install，也没有 rollback（什么都没改动）
	if res.DaemonStopped || res.RolledBack {
		t.Fatalf("结果不符 %+v", res)
	}
	h.wantNoLeftovers()
}

func TestApplyInstallFailureTriggersRollback(t *testing.T) {
	h := newHarness(t)
	h.inst.installErr = errors.New("新二进制自检失败")
	res, err := h.apply()
	if !errors.Is(err, ErrInstallFailed) || !errors.Is(err, h.inst.installErr) {
		t.Fatalf("应返回 ErrInstallFailed 并保留原因，实际 %v", err)
	}
	if errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("回滚成功时不应带 ErrRollbackFailed：%v", err)
	}
	h.wantEvents("guard", "stop", "install", "rollback")
	if !res.DaemonStopped || !res.RolledBack {
		t.Fatalf("结果应如实报告 daemon 已停且已回滚：%+v", res)
	}
	h.wantNoLeftovers()
}

func TestApplyRollbackFailureIsReportedAlongsideInstallFailure(t *testing.T) {
	h := newHarness(t)
	h.inst.installErr = errors.New("替换失败")
	h.inst.rollbackErr = errors.New("还原 .bak 失败")
	res, err := h.apply()
	if !errors.Is(err, ErrInstallFailed) || !errors.Is(err, ErrRollbackFailed) ||
		!errors.Is(err, h.inst.installErr) || !errors.Is(err, h.inst.rollbackErr) {
		t.Fatalf("两个失败都必须出现在错误链里，实际 %v", err)
	}
	if res.RolledBack {
		t.Fatal("回滚失败时 RolledBack 必须为 false")
	}
	h.wantEvents("guard", "stop", "install", "rollback")
}

// Install 因 ctx 被取消而失败时，回滚仍必须在未取消的上下文里运行。
func TestApplyRollbackRunsEvenWhenContextCancelledDuringInstall(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.inst.installErr = context.Canceled
	h.inst.onInstall = func(context.Context, InstallRequest) { cancel() }
	res, err := h.u.Apply(ctx, h.req)
	if !errors.Is(err, ErrInstallFailed) {
		t.Fatalf("实际 %v", err)
	}
	h.wantEvents("guard", "stop", "install", "rollback")
	if !h.inst.rollbackCtxOK || !res.RolledBack {
		t.Fatalf("回滚上下文不应继承取消：ctxOK=%v res=%+v", h.inst.rollbackCtxOK, res)
	}
}

func TestApplyRollbackHasItsOwnTimeout(t *testing.T) {
	h := newHarness(t)
	h.inst.installErr = errors.New("失败")
	var deadline time.Time
	h.u.RollbackTimeout = 50 * time.Millisecond
	h.u.Installer = &deadlineInstaller{fakeInstaller: h.inst, deadline: &deadline}
	if _, err := h.apply(); !errors.Is(err, ErrInstallFailed) {
		t.Fatal(err)
	}
	if deadline.IsZero() || time.Until(deadline) > time.Minute {
		t.Fatalf("回滚上下文应带独立的短时限，deadline=%v", deadline)
	}
}

type deadlineInstaller struct {
	*fakeInstaller
	deadline *time.Time
}

func (d *deadlineInstaller) Rollback(ctx context.Context, req InstallRequest) error {
	if dl, ok := ctx.Deadline(); ok {
		*d.deadline = dl
	}
	return d.fakeInstaller.Rollback(ctx, req)
}

func TestApplyCancelledContextStopsBeforeAnyStage(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := h.u.Apply(ctx, h.req); !errors.Is(err, context.Canceled) {
		t.Fatalf("实际 %v", err)
	}
	h.wantEvents()
	if h.mirror.hits.Load() != 0 {
		t.Fatal("已取消不得发出请求")
	}
}

// 取消发生在门禁之后、停机之前：不得停 daemon。
func TestApplyCancelBetweenGuardAndStopAbortsWithoutStopping(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithCancel(context.Background())
	h.u.Guard = GuardFunc(func(context.Context, Plan) error {
		h.events = append(h.events, "guard")
		cancel()
		return nil
	})
	if _, err := h.u.Apply(ctx, h.req); !errors.Is(err, context.Canceled) {
		t.Fatalf("实际 %v", err)
	}
	h.wantEvents("guard")
	h.wantNoLeftovers()
}

// 缺任何依赖都拒绝运行：nil 门禁不是“放行”，nil 停机钩子不是“跳过”。
func TestApplyRejectsIncompleteConfiguration(t *testing.T) {
	cases := []struct {
		name string
		mut  func(h *harness)
	}{
		{"Verifier", func(h *harness) { h.u.Verifier = nil }},
		{"Downloader", func(h *harness) { h.u.Downloader = nil }},
		{"Guard", func(h *harness) { h.u.Guard = nil }},
		{"StopDaemon", func(h *harness) { h.u.StopDaemon = nil }},
		{"Installer", func(h *harness) { h.u.Installer = nil }},
		{"StagingParent", func(h *harness) { h.u.StagingParent = "" }},
		{"CurrentVersion", func(h *harness) { h.req.CurrentVersion = "" }},
		{"OS", func(h *harness) { h.req.OS = "" }},
		{"Arch", func(h *harness) { h.req.Arch = "" }},
		{"Component", func(h *harness) { h.req.Component = "" }},
	}
	for _, c := range cases {
		h := newHarness(t)
		c.mut(h)
		res, err := h.apply()
		if !errors.Is(err, ErrInvalidUpdater) || !strings.Contains(err.Error(), c.name) {
			t.Errorf("缺 %s：应返回含该字段名的 ErrInvalidUpdater，实际 %v", c.name, err)
		}
		if res == nil {
			t.Errorf("缺 %s：结果恒非 nil", c.name)
		}
		h.wantEvents()
		if h.mirror.hits.Load() != 0 {
			t.Errorf("缺 %s：不得发出请求", c.name)
		}
	}
}

func TestApplyRejectsMissingStagingParent(t *testing.T) {
	h := newHarness(t)
	h.u.StagingParent = filepath.Join(h.parent, "missing")
	if _, err := h.apply(); !errors.Is(err, ErrInvalidStagingDir) {
		t.Fatalf("实际 %v", err)
	}
	h.wantEvents()
	if h.mirror.hits.Load() != 0 {
		t.Fatal("暂存目录无效时不得先下载")
	}
}

func TestAllowAlwaysPermitsAndGuardFuncAdapts(t *testing.T) {
	if err := AllowAlways.CheckApply(context.Background(), Plan{}); err != nil {
		t.Fatal(err)
	}
	want := errors.New("no")
	if err := GuardFunc(func(context.Context, Plan) error { return want }).CheckApply(context.Background(), Plan{}); err != want {
		t.Fatal("GuardFunc 应原样返回函数的结果")
	}
}
