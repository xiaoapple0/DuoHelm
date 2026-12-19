package update

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
)

func debPlan() Plan {
	return Plan{CurrentVersion: "1.1.0", TargetVersion: "1.2.0", Channel: ChannelDeb,
		Artifact: Artifact{Channel: ChannelDeb, Format: "deb", URL: "https://updates.example/duohelm_1.2.0_amd64.deb"}}
}

func TestDebPreflightGivesUpgradeAdviceAndIsManualUpgradeError(t *testing.T) {
	err := (&DebInstaller{Package: "duohelm"}).Preflight(context.Background(), debPlan())
	if !errors.Is(err, ErrManualUpgrade) {
		t.Fatalf("应满足 errors.Is(ErrManualUpgrade)，实际 %v", err)
	}
	var mu *ManualUpgradeError
	if !errors.As(err, &mu) || mu.TargetVersion != "1.2.0" || mu.CurrentVersion != "1.1.0" || mu.Package != "duohelm" {
		t.Fatalf("应带上版本与包名：%+v", mu)
	}
	for _, want := range []string{"1.2.0", "1.1.0", "sudo apt update && sudo apt install --only-upgrade duohelm", "https://updates.example/duohelm_1.2.0_amd64.deb"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("提示里应含 %q：%s", want, err)
		}
	}
}

// 提示会被用户复制进终端：包名不合规时绝不写进命令，URL 里的控制字符被去掉。
func TestDebAdviceNeverEmbedsUnsafeText(t *testing.T) {
	p := debPlan()
	p.Artifact.URL = "https://updates.example/x\n\x1b[31mred"
	for _, pkg := range []string{"x; rm -rf /", "Duohelm", "a b", "$(id)", "", "-x", "a\nb"} {
		msg := (&DebInstaller{Package: pkg}).Preflight(context.Background(), p).Error()
		if pkg != "" && strings.Contains(msg, pkg) {
			t.Errorf("不合规的包名 %q 不得出现在提示里：%s", pkg, msg)
		}
		if !strings.Contains(msg, "通过 apt 升级 DuoHelm 软件包") {
			t.Errorf("包名 %q 不合规时应给出通用提示：%s", pkg, msg)
		}
		if strings.ContainsAny(msg, "\n\x1b") {
			t.Errorf("提示里不得有控制字符：%q", msg)
		}
	}
}

func TestDebAdviceWithoutArtifactOmitsDownloadHint(t *testing.T) {
	p := debPlan()
	p.Artifact = Artifact{}
	msg := (&DebInstaller{Package: "duohelm"}).Preflight(context.Background(), p).Error()
	if strings.Contains(msg, "手动下载") || !strings.Contains(msg, "--only-upgrade duohelm") {
		t.Fatalf("没有制品时只给 apt 提示：%s", msg)
	}
}

// 即使有人绕过 Apply 直接调用 Install，deb 渠道也拒绝，且不动任何文件。
func TestDebInstallRefusesAndTouchesNothing(t *testing.T) {
	dir := t.TempDir()
	exe := mkExe(t, dir)
	before := dirSnapshot(t, dir)
	req := installReq(t, "deb", []byte("deb-bytes"), "1.2.0")
	req.Plan = debPlan()
	inst := &DebInstaller{Package: "duohelm"}
	if err := inst.Install(context.Background(), req); !errors.Is(err, ErrManualUpgrade) {
		t.Fatalf("Install 应拒绝，实际 %v", err)
	}
	if err := inst.Rollback(context.Background(), req); err != nil {
		t.Fatalf("Rollback 应是空操作，实际 %v", err)
	}
	if !sameSnapshot(before, dirSnapshot(t, dir)) || readFile(t, exe) != "bin" {
		t.Fatal("deb 渠道不得改动任何文件")
	}
	if got := readFile(t, req.ArtifactPath); got != "deb-bytes" {
		t.Fatalf("制品文件不应被动：%q", got)
	}
}

// 端到端：deb 的拒绝发生在下载之前——不请求镜像、不过门禁、不停 daemon；
// 即使清单里没有 deb 制品，给出的也是升级提示而不是“没有匹配制品”。
func TestApplyDebRefusesBeforeDownloadGuardAndStop(t *testing.T) {
	for _, withArtifact := range []bool{true, false} {
		h := newHarness(t)
		h.u.Installer = &DebInstaller{Package: "duohelm"}
		if withArtifact {
			a := h.mirror.artifact(h.body, "/duohelm.deb")
			a.Channel, a.Format = ChannelDeb, "deb"
			h.setManifest(a)
		}
		res, err := h.apply()
		if !errors.Is(err, ErrManualUpgrade) {
			t.Fatalf("withArtifact=%v：应返回 ErrManualUpgrade，实际 %v", withArtifact, err)
		}
		if errors.Is(err, ErrNoArtifact) {
			t.Fatalf("withArtifact=%v：不应是 ErrNoArtifact", withArtifact)
		}
		h.wantEvents() // 没有 guard / stop / install / rollback
		if h.mirror.hits.Load() != 0 {
			t.Fatalf("withArtifact=%v：deb 渠道不得下载", withArtifact)
		}
		if res.DaemonStopped || res.RolledBack || res.TargetVersion != "1.2.0" {
			t.Fatalf("withArtifact=%v：结果不符 %+v", withArtifact, res)
		}
		h.wantNoLeftovers()
		if withArtifact {
			if _, perr := url.Parse(h.mirror.srv.URL); perr != nil {
				t.Fatal(perr)
			}
			if !strings.Contains(err.Error(), h.mirror.srv.URL+"/duohelm.deb") {
				t.Fatalf("提示应含清单里的 deb 下载地址：%v", err)
			}
		}
	}
}

// 不实现 Preflighter 的渠道不受影响：制品缺失仍是 ErrNoArtifact（既有行为，见 TestApplyManifestRejectionsHappenBeforeAnySideEffect）。
func TestApplyWithoutPreflighterKeepsErrNoArtifact(t *testing.T) {
	h := newHarness(t)
	h.inst.channel = ChannelNSIS
	if _, err := h.apply(); !errors.Is(err, ErrNoArtifact) {
		t.Fatalf("实际 %v", err)
	}
}
