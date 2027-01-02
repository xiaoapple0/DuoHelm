package remote

import "github.com/xiaoapple0/duohelm/gen/go/duohelm/kernel/v1/kernelv1connect"

// MethodUnlockSecrets 是远程“解锁密钥库”接口在角色表里的方法名（[Server] 的 UnlockSecrets 处理器用它调用 [Authorize]）。
// 它不是 KernelService 的方法，而是远程端口自己的接口，所以不带 KernelService 的服务名前缀。
const MethodUnlockSecrets = "/duohelm.remote.v1/UnlockSecrets"

// rule 是角色表的一项：minRole 是允许该方法的最低角色，reauth 表示该方法是高危操作，必须先通过二次验证。
type rule struct {
	min    Role
	reauth bool
}

// rules 是角色裁决白名单：key 是完整方法名（Connect 的 Procedure，如 "/duohelm.kernel.v1.KernelService/Halt"）。
// 没有登记的方法对所有角色一律拒绝，所以将来给 KernelService 新增的方法在登记之前对远程设备都是不可用的；
// authz_test.go 遍历 KernelService 描述符，要求每个方法都在这里有明确结论（新增方法未登记时测试失败）。
//
//   - readonly：只读查询（含查看自选名单）、事件流，以及急停 Halt（急停只会让系统更安全，对所有已认证角色开放）；
//   - ops：readonly 加插件启停与暂停、修改自选名单（只影响取哪些行情，不涉及交易，且可以改回来）；
//   - admin：ops 加高危操作，每项都要求二次验证（requireReauth）：解除急停、网关配对与解绑、解锁密钥库。
var rules = map[string]rule{
	kernelv1connect.KernelServiceGetStatusProcedure:     {RoleReadonly, false},
	kernelv1connect.KernelServiceListPluginsProcedure:   {RoleReadonly, false},
	kernelv1connect.KernelServiceListTasksProcedure:     {RoleReadonly, false},
	kernelv1connect.KernelServiceListTaskRunsProcedure:  {RoleReadonly, false},
	kernelv1connect.KernelServiceListAuditProcedure:     {RoleReadonly, false},
	kernelv1connect.KernelServiceVerifyAuditProcedure:   {RoleReadonly, false},
	kernelv1connect.KernelServiceGetHaltProcedure:       {RoleReadonly, false},
	kernelv1connect.KernelServiceWatchEventsProcedure:   {RoleReadonly, false},
	kernelv1connect.KernelServiceListGatewaysProcedure:  {RoleReadonly, false},
	kernelv1connect.KernelServiceHaltProcedure:          {RoleReadonly, false},
	kernelv1connect.KernelServiceListWatchlistProcedure: {RoleReadonly, false},

	kernelv1connect.KernelServiceStartPluginProcedure:     {RoleOps, false},
	kernelv1connect.KernelServiceStopPluginProcedure:      {RoleOps, false},
	kernelv1connect.KernelServicePausePluginProcedure:     {RoleOps, false},
	kernelv1connect.KernelServiceUpdateWatchlistProcedure: {RoleOps, false},

	kernelv1connect.KernelServiceResumeProcedure:        {RoleAdmin, true},
	kernelv1connect.KernelServicePairGatewayProcedure:   {RoleAdmin, true},
	kernelv1connect.KernelServiceUnpairGatewayProcedure: {RoleAdmin, true},
	MethodUnlockSecrets: {RoleAdmin, true},
}

// localOnly 是“只允许本机回环控制 API 调用、远程端口永远不开放”的 KernelService 方法：它们**不得**出现在 rules 里
// （Authorize 对未登记的方法恒拒绝，任何角色、任何二次验证都不能放行）。登记在这里只是为了让 authz_test.go 的完整性检查
// 能区分“明确决定对远程拒绝”与“新增方法忘了裁决”：新增 KernelService 方法必须二选一，进 rules 或进 localOnly。
//
//   - Shutdown：有序停机（Issue #87 P8.0），只供本机 CLI / 更新器使用；远程设备不能让内核停机，因为停机后没有任何远程手段再把它拉起。
var localOnly = map[string]bool{
	kernelv1connect.KernelServiceShutdownProcedure: true,
}

func roleRank(r Role) int {
	switch r {
	case RoleReadonly:
		return 1
	case RoleOps:
		return 2
	case RoleAdmin:
		return 3
	}
	return 0
}

// Authorize 是角色裁决函数，白名单、默认拒绝：method 必须是表里登记的完整方法名（精确匹配，区分大小写），
// role 必须是三个已知角色之一且不低于该方法要求的最低角色，否则返回 (false, false)。
// 允许时 requireReauth 为 true 表示这是高危操作，调用方必须再核验二次验证的授权令牌；被拒绝时 requireReauth 恒为 false。
// 角色是 admin 也不豁免二次验证：requireReauth 只由方法决定。
func Authorize(role Role, method string) (allowed bool, requireReauth bool) {
	if localOnly[method] { // 纵深防御：即使有人误把它也写进 rules，本机专用方法仍恒拒绝
		return false, false
	}
	r, ok := rules[method]
	if !ok {
		return false, false
	}
	have := roleRank(role)
	if have == 0 || have < roleRank(r.min) {
		return false, false
	}
	return true, r.reauth
}
