package main

import (
	"os"
	"runtime"
	"strings"
	"testing"
)

// runMatrix 用测试二进制自身（TestMain 重入）跑一组用例；每个用例独立目录、独立进程树，全程离线。
// 判定为 PASS 才算通过；INFO（只记录数据）不参与判定。每个用例结束后，所有已登记进程必须已被清理。
func runMatrix(t *testing.T, cases []testCase) {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			res := runCase(self, root, tc)
			for _, n := range res.notes {
				if strings.HasPrefix(n, "清理后仍存活") {
					t.Errorf("用例结束时仍有进程未清理：%s", n)
				}
			}
			if tc.info {
				return
			}
			if res.verdict != "PASS" {
				t.Errorf("判定=%s 仍存活=%v\n失败原因：%s\n明细：%s", res.verdict, res.alive,
					strings.Join(res.failures, "\n"), strings.Join(res.notes, "\n"))
			}
		})
	}
}

func TestMatrixE2E(t *testing.T) {
	if testing.Short() {
		t.Skip("端到端用例会拉起真实进程树，-short 时跳过")
	}
	runMatrix(t, buildCases(runtime.GOOS))
}

// harness 自身必须有能力发现残留：无机制时强杀父进程，却声称“零残留”，判定必须是 FAIL。
func TestHarnessDetectsResidue(t *testing.T) {
	if testing.Short() {
		t.Skip("会拉起真实进程树")
	}
	self, _ := os.Executable()
	tc := testCase{id: "detect-residue", scenario: 3, mech: mechNone, act: actWait, kill: "kernel", wantAlive: nil}
	res := runCase(self, t.TempDir(), tc)
	if res.verdict != "FAIL" {
		t.Fatalf("无机制强杀父进程应暴露残留并判 FAIL，实际 %s（仍存活=%v）", res.verdict, res.alive)
	}
	if len(res.alive) == 0 {
		t.Fatal("应观察到残留进程")
	}
	for _, n := range res.notes {
		if strings.HasPrefix(n, "清理后仍存活") {
			t.Fatalf("harness 必须在用例结束后清理残留：%s", n)
		}
	}
}

// 场景 5 需要 uv 与已安装的 Python：只在设置了 P2_UV 时运行（CI 里由工作流安装并设置）。
func TestPythonE2E(t *testing.T) {
	uv := os.Getenv("P2_UV")
	if uv == "" || testing.Short() {
		t.Skip("未设置 P2_UV（uv 可执行文件）")
	}
	e, err := preparePython(t.TempDir(), uv, os.Getenv("P2_PYTHON"))
	if err != nil {
		t.Fatalf("准备 Python/uv 环境失败：%v", err)
	}
	runMatrix(t, pythonCases(runtime.GOOS, e))
}
