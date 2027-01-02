package remote

import (
	"strings"
	"testing"

	kernelv1 "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1"
)

const kernelSvc = "/duohelm.kernel.v1.KernelService/"

// expectedMatrix 是独立于 rules 表手写的期望：每个 KernelService 方法的最低角色与是否要求二次验证。
// 新增 KernelService 方法而没有在这里与 authz.go 同时登记，TestAuthorizeCoversEveryKernelServiceMethod 会失败。
var expectedMatrix = map[string]struct {
	min    Role
	reauth bool
}{
	"GetStatus": {RoleReadonly, false}, "ListPlugins": {RoleReadonly, false}, "ListTasks": {RoleReadonly, false},
	"ListTaskRuns": {RoleReadonly, false}, "ListAudit": {RoleReadonly, false}, "VerifyAudit": {RoleReadonly, false},
	"GetHalt": {RoleReadonly, false}, "WatchEvents": {RoleReadonly, false}, "ListGateways": {RoleReadonly, false},
	"ListWatchlist": {RoleReadonly, false}, "UpdateWatchlist": {RoleOps, false},
	"Halt":        {RoleReadonly, false}, // 急停对所有已认证角色开放
	"StartPlugin": {RoleOps, false}, "StopPlugin": {RoleOps, false}, "PausePlugin": {RoleOps, false},
	"Resume": {RoleAdmin, true}, "PairGateway": {RoleAdmin, true}, "UnpairGateway": {RoleAdmin, true},
}

// expectedLocalOnly 是独立于 authz.go 手写的期望：只允许本机回环控制 API、远程端口对任何角色都拒绝的 KernelService 方法。
var expectedLocalOnly = map[string]bool{"Shutdown": true}

func rank(r Role) int {
	switch r {
	case RoleReadonly:
		return 1
	case RoleOps:
		return 2
	case RoleAdmin:
		return 3
	}
	return 99
}

func kernelMethods(t *testing.T) []string {
	t.Helper()
	svc := kernelv1.File_duohelm_kernel_v1_kernel_proto.Services().ByName("KernelService")
	if svc == nil {
		t.Fatal("描述符里没有 KernelService")
	}
	var out []string
	for i := 0; i < svc.Methods().Len(); i++ {
		out = append(out, string(svc.Methods().Get(i).Name()))
	}
	if len(out) == 0 {
		t.Fatal("KernelService 没有任何方法，测试失效")
	}
	return out
}

// 全方法 × 全角色矩阵：遍历描述符里的每个方法，断言每个角色的结论与手写期望一致。
func TestAuthorizeMatrixOverEveryKernelServiceMethod(t *testing.T) {
	for _, m := range kernelMethods(t) {
		if expectedLocalOnly[m] {
			for _, role := range []Role{RoleReadonly, RoleOps, RoleAdmin} {
				if a, r := Authorize(role, kernelSvc+m); a || r {
					t.Errorf("本机专用方法 %s 对 %s 得到 (%v,%v)，必须恒拒绝", m, role, a, r)
				}
			}
			continue
		}
		want, ok := expectedMatrix[m]
		if !ok {
			t.Errorf("KernelService.%s 没有在 expectedMatrix 与 authz.go 登记角色结论（新增方法必须显式登记）", m)
			continue
		}
		for _, role := range []Role{RoleReadonly, RoleOps, RoleAdmin} {
			allowed, reauth := Authorize(role, kernelSvc+m)
			wantAllowed := rank(role) >= rank(want.min)
			if allowed != wantAllowed {
				t.Errorf("Authorize(%s, %s) allowed=%v，期望 %v", role, m, allowed, wantAllowed)
			}
			if wantReauth := wantAllowed && want.reauth; reauth != wantReauth {
				t.Errorf("Authorize(%s, %s) requireReauth=%v，期望 %v", role, m, reauth, wantReauth)
			}
		}
	}
}

// 双向完整：期望表与 rules 表里不得有描述符里不存在的陈旧方法（改名或删除后必须同步清理）。
func TestAuthorizeCoversEveryKernelServiceMethod(t *testing.T) {
	have := map[string]bool{}
	for _, m := range kernelMethods(t) {
		have[m] = true
		_, inRules := rules[kernelSvc+m]
		inLocal := localOnly[kernelSvc+m]
		switch {
		case inRules && inLocal:
			t.Errorf("KernelService.%s 同时在 rules 与 localOnly 里：本机专用方法不得登记角色", m)
		case !inRules && !inLocal:
			t.Errorf("KernelService.%s 既不在 rules 也不在 localOnly：新增方法必须显式裁决（开放给某角色，或明确只允许本机）", m)
		}
		if inLocal != expectedLocalOnly[m] {
			t.Errorf("KernelService.%s 的 localOnly = %v，期望 %v", m, inLocal, expectedLocalOnly[m])
		}
	}
	for full := range localOnly {
		if name, ok := strings.CutPrefix(full, kernelSvc); !ok || !have[name] {
			t.Errorf("localOnly 里的 %q 不是 KernelService 的方法（陈旧条目）", full)
		}
	}
	for m := range expectedMatrix {
		if !have[m] {
			t.Errorf("expectedMatrix 里的 %s 不在 KernelService 描述符中（陈旧条目）", m)
		}
	}
	for full := range rules {
		if full == MethodUnlockSecrets {
			continue
		}
		name, ok := strings.CutPrefix(full, kernelSvc)
		if !ok || !have[name] {
			t.Errorf("rules 里的 %q 不是 KernelService 的方法（陈旧条目）", full)
		}
	}
	if len(rules) != len(have)-len(localOnly)+1 {
		t.Errorf("rules 有 %d 项，期望 KernelService 方法数 %d 减本机专用 %d 项加远程解锁 1 项", len(rules), len(have), len(localOnly))
	}
}

func TestAuthorizeHaltOpenToEveryRoleAndRemoteUnlockIsAdminReauth(t *testing.T) {
	for _, role := range []Role{RoleReadonly, RoleOps, RoleAdmin} {
		if a, r := Authorize(role, kernelSvc+"Halt"); !a || r {
			t.Errorf("%s 的 Halt = (%v,%v)，期望 (true,false)", role, a, r)
		}
	}
	cases := map[Role][2]bool{RoleReadonly: {false, false}, RoleOps: {false, false}, RoleAdmin: {true, true}}
	for role, want := range cases {
		if a, r := Authorize(role, MethodUnlockSecrets); a != want[0] || r != want[1] {
			t.Errorf("%s 的 UnlockSecrets = (%v,%v)，期望 (%v,%v)", role, a, r, want[0], want[1])
		}
	}
}

// 默认拒绝：未知角色、空角色、未登记方法、大小写与路径变体、拼写相近的方法一律 (false,false)。
func TestAuthorizeDefaultDeny(t *testing.T) {
	roles := []Role{"", "root", "Admin", "ADMIN", "admin ", "readonly\n"}
	for _, role := range roles {
		for _, m := range []string{kernelSvc + "Halt", kernelSvc + "Resume", MethodUnlockSecrets} {
			if a, r := Authorize(role, m); a || r {
				t.Errorf("未知角色 %q 对 %s 得到 (%v,%v)", role, m, a, r)
			}
		}
	}
	methods := []string{
		"", "Halt", "/", kernelSvc, kernelSvc + "Shutdown", kernelSvc + "halt", kernelSvc + "HALT", kernelSvc + "Halt ",
		kernelSvc + "Halt/", "/duohelm.kernel.v1.kernelservice/Halt", "/duohelm.kernel.v1.KernelService//Halt",
		"/duohelm.kernel.v2.KernelService/Halt", "/duohelm.kernel.v1.RemoteAdminService/Enable", "/duohelm.kernel.v1.RemoteAdminService/CreatePairing",
		"/duohelm.remote.v1/UnlockSecret", "/duohelm.remote.v1/Enable",
	}
	for _, role := range []Role{RoleReadonly, RoleOps, RoleAdmin} {
		for _, m := range methods {
			if a, r := Authorize(role, m); a || r {
				t.Errorf("%s 对未登记方法 %q 得到 (%v,%v)，期望默认拒绝", role, m, a, r)
			}
		}
	}
}
