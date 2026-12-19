package update

import (
	"errors"
	"path/filepath"
	"testing"
)

// 端到端：真实 ArchiveInstaller 接进 Updater.Apply，更新包经模拟镜像下载并校验摘要。
// 新二进制是测试二进制的副本，按 SmokeEnv 响应 --version。
func archiveApplyHarness(t *testing.T, smokeMode string) (*harness, string) {
	t.Helper()
	h := newHarness(t)
	dir := t.TempDir()
	exe := filepath.Join(dir, exeName())
	writeFile(t, exe, []byte(oldBin), 0o755)
	h.body = helperTarGz(t, exeName())
	h.mirror = newMirror(t, bodyHandler(h.body))
	h.u.Downloader = h.mirror.downloader()
	h.u.Installer = &ArchiveInstaller{ExePath: exe, SmokeEnv: envFor(smokeMode)}
	h.setManifest(h.mirror.artifact(h.body, "/duohelm-linux-amd64.tar.gz"))
	return h, exe
}

func TestApplyArchiveSuccessReplacesBinary(t *testing.T) {
	h, exe := archiveApplyHarness(t, "version:1.2.0")
	res, err := h.apply()
	if err != nil {
		t.Fatal(err)
	}
	if !res.DaemonStopped || res.RolledBack || res.TargetVersion != "1.2.0" {
		t.Fatalf("结果不符 %+v", res)
	}
	if got := readFile(t, exe); got == oldBin || len(got) != len(helperBytes(t)) {
		t.Fatal("二进制应已替换")
	}
	h.wantEvents("guard", "stop")
	h.wantNoLeftovers()
}

// 冒烟失败：Install 内部已还原，编排层再调 Rollback 是空操作；结果 RolledBack=true，旧二进制完好，暂存目录已清理。
func TestApplyArchiveSmokeFailureRollsBackToOldBinary(t *testing.T) {
	h, exe := archiveApplyHarness(t, "version:1.1.0")
	res, err := h.apply()
	if !errors.Is(err, ErrInstallFailed) || !errors.Is(err, ErrSmokeFailed) || errors.Is(err, ErrRollbackFailed) {
		t.Fatalf("应是安装失败（冒烟）且回滚成功：%v", err)
	}
	if !res.RolledBack || !res.DaemonStopped {
		t.Fatalf("结果不符 %+v", res)
	}
	if got := readFile(t, exe); got != oldBin {
		t.Fatalf("旧二进制应完好，实际长度 %d", len(got))
	}
	if names := entries(t, filepath.Dir(exe)); len(names) != 1 {
		t.Fatalf("安装目录不应残留：%v", names)
	}
	h.wantNoLeftovers()
}
