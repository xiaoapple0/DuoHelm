package supervisor

import (
	"path/filepath"
	"testing"

	"github.com/xiaoapple0/duohelm/kernel/internal/manifest"
)

// 真实的 plugins/eltdx/duohelm.toml 必须通过加载、平台与契约兼容判定。这一项不需要 .venv。
func TestEltdxManifestIsValidAndCompatible(t *testing.T) {
	dir, err := filepath.Abs("../../../plugins/eltdx")
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Load(dir)
	if err != nil {
		t.Fatalf("manifest.Load: %v", err)
	}
	if m.Plugin.ID != "cn.duohelm.marketdata.eltdx" || m.Plugin.Entrypoint != "duohelm_eltdx" || m.Plugin.Runtime != manifest.RuntimePython {
		t.Errorf("清单身份不对：%+v", m.Plugin)
	}
	for _, goos := range []string{"windows", "darwin", "linux"} { // SupportsPlatform 接收的是 GOOS 名称
		if !manifest.SupportsPlatform(m, goos) {
			t.Errorf("清单应声明支持 %s", goos)
		}
	}
	if err := manifest.CheckCompatibility(m, manifest.KernelContracts()); err != nil {
		t.Errorf("清单与内核契约不兼容：%v", err)
	}
}
