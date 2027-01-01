package archtest

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// importClause 是“来源包不得依赖目标包”的一组来源与目标。
// 模式相对根模块，写法与 go 命令一致：`kernel/cli/...` 匹配 kernel/cli 及其全部子包，不带 `...` 的是精确匹配。
type importClause struct {
	From []string
	// Except 把匹配到的包从来源里排除（来源范围按 From 取，再去掉 Except）。Except 不要求匹配到包：
	// 被排除的目录不存在时规则照常生效，所以它不参与“来源模式没有匹配到任何包”的未知判定。
	Except    []string
	Forbidden []string
	// Direct 为 true 时只检查来源包自己（含它的测试文件）的 import，不沿传递依赖展开。
	// 用于“只有某个包可以直接依赖目标”的收口规则：其他包经被允许的包间接依赖目标是合法的，
	// 展开传递依赖会把这类合法依赖误报成违规；而经任何其他中间包依赖目标，那个中间包自己会被直接检查抓到。
	Direct bool
	// Allow 把匹配到的目标从 Forbidden 里放行（命中 Forbidden 且命中 Allow 的 import 不算违规）。
	// 只用来表达白名单规则：Forbidden 取 nonStdlibPattern，Allow 列出允许的项目内包与第三方库，
	// 这样将来新增的任何其他依赖都会被拒绝（Fail-Closed），而不是靠黑名单追着新包补洞（R33、R35）。
	Allow []string
}

// importRule 是一条依赖方向规则：来源包不得（默认是直接或间接）依赖目标包。
// 追加规则只需在 importRules 里加一行，并在 archtest_test.go 的 violationCases 里为它补一个反例。
// 规则要覆盖多组来源与目标时（例如 R7 的两个方向）用 Also 追加，它们共用同一个规则 ID，规则 ID 仍然唯一。
type importRule struct {
	ID   string
	Desc string
	importClause
	Also []importClause
}

func (r importRule) clauses() []importClause {
	return append([]importClause{r.importClause}, r.Also...)
}

const ruleNoProbes = "R4"

// M2 本地基础设施层规则的 ID。R5 是探针 README 守卫（probes_test.go），所以 M2 的规则从 R9 顺延。
const (
	ruleInfraNoRuntime  = "R9"
	ruleEventbusLeaf    = "R10"
	ruleRuntimeNoInfra  = "R11"
	ruleStoreBottom     = "R12"
	ruleAuditScope      = "R13"
	ruleSecretsScope    = "R14"
	ruleSQLiteOnlyStore = "R15"
)

// M3 控制 API 与客户端的规则 ID（R16 接在 M2 的 R15 之后；M3.7 追加 R17–R20）。
const (
	ruleAPIStandalone   = "R16"
	ruleAPIHaltConfined = "R17"
	ruleHaltScope       = "R18"
	ruleCobraScope      = "R19"
	ruleCharmScope      = "R20"
)

// 桌面外壳与零构建前端的规则 ID（Issue #84 D3，接在 R20 之后；设计见 docs/subsystems/desktop-shell.md）。
// R21、R23 在 importRules 里；R22 针对独立模块 desktop/，由 desktop_test.go 单独检查。
const (
	ruleWebStdlib     = "R21"
	ruleDesktopScope  = "R22"
	ruleWailsScope    = "R23"
	wailsModulePrefix = "github.com/wailsapp/"
)

// 显式非回环出站入口的规则 ID（Issue #85 G0a，接在 R23 之后；设计见 internal/egress 的包注释）。
const ruleEgressScope = "R24"

// 跨机网关的架构守卫规则 ID（Issue #85 G4b，接在 R24 之后；设计见 docs/subsystems/gateway.md）。
const (
	ruleGwcryptoPure       = "R25"
	ruleGatewayclientScope = "R26"
	ruleGatewayclientOnly  = "R27"
	ruleKernelNoGateway    = "R28"
	ruleGatewayHostConfine = "R29"
	ruleGatewayLayers      = "R30"
)

// 远程网页管理的架构守卫规则 ID（Issue #86 R4b，接在 R30 之后；设计见 docs/subsystems/remote-web.md）。
const (
	ruleRemoteOnly  = "R31"
	ruleRemoteScope = "R32"
)

// 打包与更新的架构守卫规则 ID（Issue #87 P8.4b，接在 R32 之后；设计见 docs/subsystems/packaging-update.md）。
const (
	rulePyenvPure   = "R33"
	rulePyenvOnly   = "R34"
	ruleUpdatePure  = "R35"
	ruleUpdateOnly  = "R36"
	ruleRunverScope = "R37"
)

// 内置更新配置的架构守卫规则 ID（Issue #151 U1，接在 R37 之后；设计见 docs/subsystems/packaging-update.md）。
const ruleUpdateBuiltin = "R38"

// 行情库存取包的架构守卫规则 ID（Issue #196，接在 R38 之后；设计见 docs/subsystems/marketdata.md）。
const ruleBarstoreScope = "R39"

// 历史行情唯一入口的依赖边界规则 ID（Issue #196，接在 R39 之后；设计见 docs/subsystems/marketdata.md）。绕过入口的源码扫描在 marketdata_test.go。
const ruleHistoryScope = "R40"

// infraPackages 是 M2 本地基础设施层的六个包（含各自的子包，如 scheduler/civil）。
var infraPackages = []string{
	"kernel/internal/store/...", "kernel/internal/audit/...", "kernel/internal/config/...",
	"kernel/internal/secrets/...", "kernel/internal/eventbus/...", "kernel/internal/scheduler/...",
}

var importRules = []importRule{
	{
		ID:   "R1",
		Desc: "客户端 kernel/cli、kernel/tui、kernel/client 与状态文件格式 kernel/apistate 不得依赖 kernel/internal（与内核交互走生成的契约 gen/go 与 apistate，本规则不限制其他包）",
		importClause: importClause{
			From:      []string{"kernel/cli/...", "kernel/tui/...", "kernel/client/...", "kernel/apistate/..."},
			Forbidden: []string{"kernel/internal/..."},
		},
	},
	{
		ID:   "R2",
		Desc: "gateway 不得依赖 kernel/internal",
		importClause: importClause{
			From:      []string{"gateway/..."},
			Forbidden: []string{"kernel/internal/..."},
		},
	},
	{
		ID:   "R3",
		Desc: "根 internal 不得依赖 kernel、gateway（底层不得反向依赖上层）",
		importClause: importClause{
			From:      []string{"internal/..."},
			Forbidden: []string{"kernel/...", "gateway/..."},
		},
	},
	{
		ID:   ruleNoProbes,
		Desc: "生产代码（kernel、gateway、gen、根 internal）不得依赖 probes",
		importClause: importClause{
			From:      []string{"kernel/...", "gateway/...", "gen/...", "internal/..."},
			Forbidden: []string{"probes/..."},
		},
	},
	{
		ID:   "R6",
		Desc: "清单解析层 manifest 不得依赖运行时层 supervisor、proctree、pluginipc",
		importClause: importClause{
			From:      []string{"kernel/internal/manifest/..."},
			Forbidden: []string{"kernel/internal/supervisor/...", "internal/proctree/...", "internal/pluginipc/..."},
		},
	},
	{
		// 两个方向分别列出：把两者放进同一组来源与目标，会让每个包被禁止依赖自己的子包。
		ID:   "R7",
		Desc: "proctree 与 pluginipc 互不依赖，且都不得依赖 supervisor（两个底层原语只在 supervisor 汇合）",
		importClause: importClause{
			From:      []string{"internal/proctree/..."},
			Forbidden: []string{"internal/pluginipc/...", "kernel/internal/supervisor/..."},
		},
		Also: []importClause{{
			From:      []string{"internal/pluginipc/..."},
			Forbidden: []string{"internal/proctree/...", "kernel/internal/supervisor/..."},
		}},
	},
	{
		ID:   "R8",
		Desc: "除 supervisor 外，kernel/internal 与根 internal 下的包不得直接依赖 proctree（进程树管理统一收口在 supervisor）",
		importClause: importClause{
			// proctree 下沉到根 internal 后（Issue #85 G0b），根 internal 的其他包也要纳入来源，否则它们能直接依赖 proctree
			// 而不被抓到（下沉前根 internal 因 R3 不可能依赖 kernel/internal/proctree）。gateway 不在来源里：网关托管真实插件
			// 进程（gateway/internal/host，G2e）需要直接使用它，网关侧的约束由 R29 另行给出（只有 gateway/internal/host 可以直接导入）。
			From:      []string{"kernel/internal/...", "internal/..."},
			Except:    []string{"kernel/internal/supervisor/...", "internal/proctree/..."},
			Forbidden: []string{"internal/proctree/..."},
			Direct:    true,
		},
	},

	// M2 本地基础设施层（Issue #36 M2.8c，设计见 docs/subsystems/storage.md、eventbus.md、secrets.md、scheduler.md）。
	// 允许的方向：config、secrets、scheduler 依赖 manifest 的校验函数；config、scheduler 依赖 store 与 audit；
	// audit 依赖 store；scheduler 依赖 eventbus。supervisor 与事件总线、审计的连接只在 daemon（kernel/cmd/duohelm）里
	// 经 OnStateChange 回调完成，所以运行时层与清单层不得反向依赖基础设施层（R11）。
	{
		ID:   ruleInfraNoRuntime,
		Desc: "基础设施层 store、audit、config、secrets、eventbus、scheduler 不得依赖插件运行时层 supervisor、proctree、pluginipc",
		importClause: importClause{
			From:      infraPackages,
			Forbidden: []string{"kernel/internal/supervisor/...", "internal/proctree/...", "internal/pluginipc/..."},
		},
	},
	{
		// eventbus 必须保持单个包：它的子包依赖 eventbus 本身也会被这条规则当作违规（与 R7 注释里的陷阱同理）。
		ID:   ruleEventbusLeaf,
		Desc: "eventbus 是叶子包，不得依赖任何 kernel/internal 包",
		importClause: importClause{
			From:      []string{"kernel/internal/eventbus/..."},
			Forbidden: []string{"kernel/internal/..."},
		},
	},
	{
		ID:   ruleRuntimeNoInfra,
		Desc: "插件运行时层与清单层 supervisor、proctree、pluginipc、manifest 不得依赖任何 M2 基础设施包（它们只在 daemon 里经 OnStateChange 汇合）",
		importClause: importClause{
			From:      []string{"kernel/internal/supervisor/...", "internal/proctree/...", "internal/pluginipc/...", "kernel/internal/manifest/..."},
			Forbidden: infraPackages,
		},
	},
	{
		ID:   ruleStoreBottom,
		Desc: "store 是最底层，不得依赖其他 M2 基础设施包，也不得直接导入 kernel/ 下除自身以外的任何包（含测试文件）",
		// 第一组按黑名单查传递依赖；第二组按白名单查直接 import，将来新增的包（如行情包）同样被覆盖。
		importClause: importClause{
			From:      []string{"kernel/internal/store/..."},
			Forbidden: []string{"kernel/internal/audit/...", "kernel/internal/config/...", "kernel/internal/secrets/...", "kernel/internal/eventbus/...", "kernel/internal/scheduler/..."},
		},
		Also: []importClause{{
			From:      []string{"kernel/internal/store/..."},
			Forbidden: []string{"kernel/..."},
			Allow:     []string{"kernel/internal/store/..."},
			Direct:    true,
		}},
	},
	{
		ID:   ruleAuditScope,
		Desc: "audit 只依赖 store，不得依赖 config、secrets、scheduler、eventbus",
		importClause: importClause{
			From:      []string{"kernel/internal/audit/..."},
			Forbidden: []string{"kernel/internal/config/...", "kernel/internal/secrets/...", "kernel/internal/scheduler/...", "kernel/internal/eventbus/..."},
		},
	},
	{
		ID:   ruleSecretsScope,
		Desc: "secrets 不得依赖 audit、config、scheduler（密钥库不经审计、配置或调度路径）",
		importClause: importClause{
			From:      []string{"kernel/internal/secrets/..."},
			Forbidden: []string{"kernel/internal/audit/...", "kernel/internal/config/...", "kernel/internal/scheduler/..."},
		},
	},
	{
		// 来源是整个根模块（"..."），目标是外部模块（"ext:" 前缀），只检查直接 import：其他包经 store 间接使用 SQLite 是合法的。
		// Except 是精确的 kernel/internal/store，不含它的子包：子包要导入驱动就得先改这条规则。
		// 只覆盖 import：database/sql 的 sql.Open("sqlite", ...) 按驱动名打开、没有 import，不在检查范围内。
		ID:   ruleSQLiteOnlyStore,
		Desc: "只有 kernel/internal/store 可以直接导入 modernc.org/sqlite（其他包经 store 读写数据库）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/internal/store"},
			Forbidden: []string{extPrefix + "modernc.org/sqlite/..."},
			Direct:    true,
		},
	},

	// M3 控制 API 服务端（Issue #63 M3.2a，设计见 docs/subsystems/control-api.md）。
	{
		// api 必须保持单个包：它的子包依赖 api 本身也会被这条规则当作违规（与 R10 注释里的陷阱同理）。
		// 它只依赖生成的契约 gen/go、kernel/apistate 与标准库 / 第三方库；急停、调度、审计、插件托管等经本包定义的小接口，由 daemon 写适配器接入。
		ID:   ruleAPIStandalone,
		Desc: "控制 API 服务端 api 不得依赖任何其他 kernel/internal 包（它在本包里定义小接口，由 daemon 写适配器接入，因此必须保持单个包）",
		importClause: importClause{
			From:      []string{"kernel/internal/api/..."},
			Forbidden: []string{"kernel/internal/..."},
		},
	},

	// M3.7 收尾（Issue #63 M3.7，设计见 docs/subsystems/control-api.md、halt.md、cli-tui.md）。
	{
		// 只检查直接 import（含测试文件）：archtest 把测试依赖与生产依赖合并检查，无法写“只允许测试依赖”的例外，
		// scheduler 的测试用假 Gate，不需要导入 halt。Except 里 api、halt 带 "/..."，包自身（含子包）不受本规则约束：
		// api 依赖 halt 由 R16 抓，halt 依赖 api 由 R18 抓；kernel/cmd/duohelm 是精确匹配，它的子包不在豁免范围。
		ID:   ruleAPIHaltConfined,
		Desc: "除 kernel/cmd/duohelm 与包自身外，任何包（含测试文件）不得直接依赖 kernel/internal/api 与 kernel/internal/halt（它们只在 daemon 里汇合）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/cmd/duohelm", "kernel/internal/api/...", "kernel/internal/halt/..."},
			Forbidden: []string{"kernel/internal/api/...", "kernel/internal/halt/..."},
			Direct:    true,
		},
	},
	{
		// 白名单（store、audit、eventbus、scheduler 的 Gate 类型）以黑名单形式表达：列出其余全部会被误依赖的包。
		// 只检查直接 import（含测试文件）：halt 经白名单里的包间接依赖 manifest 等是合法的，展开传递依赖会把
		// “audit 依赖 secrets”这类别的规则已经抓到的违规重复算到 halt 头上。已知限制：黑名单不含将来新增的包，
		// 也不含 manifest（scheduler 本身依赖它），这两类直接依赖由评审把关。
		ID:   ruleHaltScope,
		Desc: "halt 只依赖 store、audit、eventbus、scheduler，不得依赖 config、secrets、supervisor、proctree、pluginipc、api",
		importClause: importClause{
			From: []string{"kernel/internal/halt/..."},
			Forbidden: []string{
				"kernel/internal/config/...", "kernel/internal/secrets/...", "kernel/internal/supervisor/...",
				"internal/proctree/...", "internal/pluginipc/...", "kernel/internal/api/...",
			},
			Direct: true,
		},
	},
	{
		// 与 R15 同型：来源是整个根模块，目标是外部模块，只检查直接 import；kernel/cmd/duohelm 与 gateway/cmd/duohelm-gateway 精确匹配，不含子包。
		ID:   ruleCobraScope,
		Desc: "只有 kernel/cli（含子包）、kernel/cmd/duohelm 与 gateway/cmd/duohelm-gateway 可以直接导入 github.com/spf13/cobra（含其子路径）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/cli/...", "kernel/cmd/duohelm", "gateway/cmd/duohelm-gateway"},
			Forbidden: []string{extPrefix + "github.com/spf13/cobra/..."},
			Direct:    true,
		},
	},
	{
		ID:   ruleCharmScope,
		Desc: "只有 kernel/tui（含子包）可以直接导入 github.com/charmbracelet/ 下的库（bubbletea、lipgloss、bubbles 及其依赖）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/tui/..."},
			Forbidden: []string{extPrefix + "github.com/charmbracelet/..."},
			Direct:    true,
		},
	},

	// Issue #84 D3：零构建前端嵌入包与桌面外壳（设计见 docs/subsystems/desktop-shell.md）。
	{
		// web 是桌面外壳与后续网页远程管理共用的纯静态资源包，只允许标准库（embed、io/fs）：不依赖项目内任何包（含 gen、internal、kernel、gateway）、
		// 不依赖第三方库，也不得 import "C"（根模块无 CGO）。白名单以 nonStdlibPattern 表达，将来新增的包同样被覆盖。
		// 只检查直接 import（含测试文件）：标准库之外没有可展开的传递依赖。
		ID:   ruleWebStdlib,
		Desc: "web 只能依赖标准库（不得依赖项目内任何包、第三方库或 import \"C\"）",
		importClause: importClause{
			From:      []string{"web/..."},
			Forbidden: []string{nonStdlibPattern},
			Direct:    true,
		},
	},
	// Issue #85 G0a：显式非回环出站入口 internal/egress（与 #87 的更新下载共用）。
	{
		// egress 是项目里唯一允许按白名单连接非回环地址的出站入口，谁能导入它必须收口：只有内核网关客户端与更新下载，
		// 其他包（含 gateway 与全部根模块包）要出站只能经只连回环的 internal/netguard。
		// 独立模块 desktop/ 不在根模块扫描范围内（但 Go 的 internal 规则允许它导入根 internal/egress），同一条约束由 desktop_test.go 的 desktopRules 单独施加。
		// 只检查直接 import（含测试文件）：gatewayclient 与 update 的上游调用方（如 daemon）经它们间接使用 egress 是合法的，
		// 展开传递依赖会把这类合法依赖误报成违规；经任何其他中间包依赖 egress，那个中间包自己会被直接检查抓到。
		// Except 里 gatewayclient 与 update 是精确匹配（不含子包：子包要用 egress 得先改这条规则）；egress 自身及子包不受约束。
		// 目录不存在时 Except 照常生效；egress 目录本身消失则由 TestEgressRuleTargetExists 判失败，避免规则静默失效。
		ID:   ruleEgressScope,
		Desc: "只有 kernel/internal/gatewayclient 与 internal/update（含各自测试文件）可以直接导入 internal/egress（显式非回环出站入口；其余包只能经只连回环的 internal/netguard 出站）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/internal/gatewayclient", "internal/update", "internal/egress/..."},
			Forbidden: []string{"internal/egress/..."},
			Direct:    true,
		},
	},
	// Issue #85 G4b：跨机网关的架构守卫（设计见 docs/subsystems/gateway.md）。
	{
		// gwcrypto 是内核与网关共用的纯密码学原语：只用标准库（crypto/ecdsa、crypto/x509、crypto/tls、crypto/sha256、crypto/subtle），
		// 不引入任何第三方密码库、不使用 CGO，也不依赖生成契约（它不认识 gateway.proto，两端各自把契约字段交给它的原语）。
		// 项目内包只有测试辅助（internal/netguard、internal/testsandbox）会出现在测试文件里；对它们不做限制，所以目标不是 nonStdlibPattern 而是 nonInternalPattern：
		// 白名单口径是“标准库 + 根模块 internal/...”，其余一律禁止（Fail-Closed）——包括根模块的 web、独立模块 desktop/...、probes、gen 与将来新增的任何非 internal 顶层包，
		// 所以 gen/... 不必再单独列出。导入 kernel、gateway 的违规会被 R3 与本规则同时报告（两条规则各自成立，反例按 "R25+R3" 断言）。
		// 只检查直接 import（含测试文件）：项目内的测试辅助包自己的依赖由它们各自的规则与评审把关。
		ID:   ruleGwcryptoPure,
		Desc: "internal/gwcrypto 只能依赖标准库与根 internal 的其他包（目前仅 netguard、testsandbox），不得依赖第三方库、import \"C\"（CGO）、生成契约 gen 或 internal 之外的任何项目内包（web、desktop、kernel、gateway、probes 等；纯 Go 密码学原语，两端各自把契约字段交给它）",
		importClause: importClause{
			From:      []string{"internal/gwcrypto/..."},
			Forbidden: []string{nonInternalPattern},
			Direct:    true,
		},
	},
	{
		// gatewayclient 的依赖面固定为 store、audit、secrets、eventbus（持久化、审计、私钥、事件）加 egress、gwcrypto 与生成契约。
		// 只检查直接 import（含测试文件）：secrets 自己依赖 manifest 是合法的传递依赖，展开传递依赖会把它误报成违规。
		// kernel/cli、kernel/tui、kernel/client 在这里列出：内核内部包不得反向依赖客户端层（客户端经控制 API 与内核交互，daemon 不经过它们）。
		// gateway 由 R28（kernel 整体不得依赖 gateway）禁止，这里不重复列出。
		ID:   ruleGatewayclientScope,
		Desc: "gatewayclient 只依赖 store、audit、secrets、eventbus 与 internal/egress、internal/gwcrypto，不得依赖 config、scheduler、halt、api、manifest、supervisor、proctree、pluginipc 与 kernel 的客户端层 cli、tui、client",
		importClause: importClause{
			From: []string{"kernel/internal/gatewayclient/..."},
			Forbidden: []string{
				"kernel/internal/config/...", "kernel/internal/scheduler/...", "kernel/internal/halt/...", "kernel/internal/api/...",
				"kernel/internal/manifest/...", "kernel/internal/supervisor/...", "internal/proctree/...", "internal/pluginipc/...",
				"kernel/cli/...", "kernel/tui/...", "kernel/client/...",
			},
			Direct: true,
		},
	},
	{
		// 与 R17 同型的收口：网关客户端只在 daemon（kernel/cmd/duohelm）里汇合——急停下发、事件映射与控制 API 适配都在 daemon 完成。
		// Except 里 gatewayclient 带 "/..."（包自身与子包不受约束），kernel/cmd/duohelm 是精确匹配（它的子包不在豁免范围）。
		// 目录本身消失由 TestGatewayclientRuleTargetExists 判失败，避免规则静默失效。
		ID:   ruleGatewayclientOnly,
		Desc: "除 kernel/cmd/duohelm 与包自身外，任何包（含测试文件）不得直接依赖 kernel/internal/gatewayclient（它只在 daemon 里汇合）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/cmd/duohelm", "kernel/internal/gatewayclient/..."},
			Forbidden: []string{"kernel/internal/gatewayclient/..."},
			Direct:    true,
		},
	},
	{
		// R2 的反方向：内核与网关是两个独立部署的进程，共用代码只能放在根 internal、生成契约 gen/go 与 kernel/apistate（状态文件格式）里。
		// 内核任何包依赖 gateway/... 都意味着内核进程链接了网关实现，网关的兜底防线与失联保护就不再独立。检查传递依赖：经任何中间包也不行。
		ID:   ruleKernelNoGateway,
		Desc: "kernel 不得依赖 gateway（内核与网关是独立部署的进程，共用代码只放根 internal、生成契约 gen/go 与 kernel/apistate；与 R2 方向相反）",
		importClause: importClause{
			From:      []string{"kernel/..."},
			Forbidden: []string{"gateway/..."},
		},
	},
	{
		// 与 R8 对应的网关侧收口：网关托管真实插件进程只在 gateway/internal/host，其余网关包（含 cmd）不得直接触碰进程树与插件 IPC 原语。
		// 只检查直接 import：host 的上游（serve 装配）经 host 间接使用它们是合法的。
		ID:   ruleGatewayHostConfine,
		Desc: "网关内只有 gateway/internal/host（含子包）可以直接依赖 internal/proctree 与 internal/pluginipc（网关托管真实插件进程统一收口在 host）",
		importClause: importClause{
			From:      []string{"gateway/..."},
			Except:    []string{"gateway/internal/host/..."},
			Forbidden: []string{"internal/proctree/...", "internal/pluginipc/..."},
			Direct:    true,
		},
	},
	{
		// 网关内部分层（自底向上）：state（私有目录与持久化）← auth、guard（认证与兜底限额）← server（gRPC 服务端与安全状态机）← admin（本机管理服务）；
		// host（托管插件宿主）是叶子：它只经 server.Backend 的结构化接口与服务端对接，由 duohelm-gateway 的 serve 装配，所以既不依赖也不被其余包依赖。
		// 每一组来源与目标分开列出：把它们放进同一组会让每个包被禁止依赖自己的子包（与 R7 注释里的陷阱同理）。
		// 检查传递依赖：低层经任何中间包反向依赖高层都是违规。
		ID:   ruleGatewayLayers,
		Desc: "网关内部分层：state 不得依赖 auth、guard、server、admin、host；auth、guard 不得依赖 server、admin、host；server 不得依赖 admin、host；admin 不得依赖 host；host 是叶子，不得依赖 state、auth、guard、server、admin",
		importClause: importClause{
			From:      []string{"gateway/internal/state/..."},
			Forbidden: []string{"gateway/internal/auth/...", "gateway/internal/guard/...", "gateway/internal/server/...", "gateway/internal/admin/...", "gateway/internal/host/..."},
		},
		Also: []importClause{{
			From:      []string{"gateway/internal/auth/...", "gateway/internal/guard/..."},
			Forbidden: []string{"gateway/internal/server/...", "gateway/internal/admin/...", "gateway/internal/host/..."},
		}, {
			From:      []string{"gateway/internal/server/..."},
			Forbidden: []string{"gateway/internal/admin/...", "gateway/internal/host/..."},
		}, {
			From:      []string{"gateway/internal/admin/..."},
			Forbidden: []string{"gateway/internal/host/..."},
		}, {
			From:      []string{"gateway/internal/host/..."},
			Forbidden: []string{"gateway/internal/state/...", "gateway/internal/auth/...", "gateway/internal/guard/...", "gateway/internal/server/...", "gateway/internal/admin/..."},
		}},
	},
	// Issue #86 R4b：远程网页管理 kernel/internal/remote 的依赖边界（设计见 docs/subsystems/remote-web.md）。
	{
		// 与 R17、R27 同型的收口：远程服务只在 daemon（kernel/cmd/duohelm）里汇合——KernelService handler、急停与解锁等能力由 daemon 写适配器注入，
		// 客户端层（kernel/cli、kernel/tui、kernel/client）与网关（gateway）都不得导入它：远程管理的开关与设备管理只经本机回环控制 API 的 RemoteAdminService 到达 daemon，
		// 客户端与网关一旦直接链接 remote，就绕开了“远程端口只挂 KernelService”的结构性隔离。
		// Except 里 remote 带 "/..."（包自身与子包不受约束），kernel/cmd/duohelm 是精确匹配（它的子包不在豁免范围）。
		// 只检查直接 import（含测试文件）：daemon 经它的上游调用方间接依赖 remote 是合法的；经任何中间包依赖 remote，那个中间包自己会被直接检查抓到。
		// 目录本身消失由 TestRemoteRuleTargetExists 判失败，避免规则静默失效。
		ID:   ruleRemoteOnly,
		Desc: "除 kernel/cmd/duohelm 与包自身外，任何包（含测试文件、客户端 kernel/cli、kernel/tui、kernel/client 与 gateway）不得直接依赖 kernel/internal/remote（远程网页管理只在 daemon 里汇合）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/cmd/duohelm", "kernel/internal/remote/..."},
			Forbidden: []string{"kernel/internal/remote/..."},
			Direct:    true,
		},
	},
	{
		// remote 的依赖面固定为 store、audit、secrets（设备与配置持久化、同事务审计、密钥库锁定状态）加 web（嵌入的前端）、生成契约与根 internal 的辅助包（winacl、testsandbox）。
		// 它定义自己的小接口，由 daemon 写适配器接入：不得依赖 api、halt（R17 同时禁止）与 gatewayclient（R27 同时禁止），
		// 也不得依赖 config、scheduler、eventbus、manifest、supervisor、proctree、pluginipc 与客户端层 cli、tui、client（内核内部包不得反向依赖客户端层）。
		// 只检查直接 import（含测试文件）：secrets 自己依赖 manifest 是合法的传递依赖。已知限制：黑名单不含将来新增的包，由评审把关（与 R18 同型）。
		ID:   ruleRemoteScope,
		Desc: "remote 只依赖 store、audit、secrets、web、生成契约与根 internal 的辅助包，不得依赖 api、halt、gatewayclient、config、scheduler、eventbus、manifest、supervisor、proctree、pluginipc 与客户端层 cli、tui、client",
		importClause: importClause{
			From: []string{"kernel/internal/remote/..."},
			Forbidden: []string{
				"kernel/internal/api/...", "kernel/internal/halt/...", "kernel/internal/gatewayclient/...", "kernel/internal/config/...",
				"kernel/internal/scheduler/...", "kernel/internal/eventbus/...", "kernel/internal/manifest/...", "kernel/internal/supervisor/...",
				"internal/proctree/...", "internal/pluginipc/...", "kernel/cli/...", "kernel/tui/...", "kernel/client/...",
			},
			Direct: true,
		},
	},
	// Issue #87 P8.4b：打包与更新的依赖边界（设计见 docs/subsystems/packaging-update.md）。
	{
		// pyenv 是纯 Go、无 CGO 的环境准备库：只用标准库、go-toml（解析 duohelm.toml）与测试沙箱 internal/testsandbox。
		// 它只负责调用 uv 子进程，自己不联网（不得依赖 egress、netguard），不托管进程（不得依赖 proctree、pluginipc，R8），
		// 也不认识内核与网关（kernel、gateway 由 R3 同时禁止）；这些都靠白名单一并拒绝，将来新增的依赖必须先改本规则（Fail-Closed）。
		// 自身子包（internal/pyenv/...）的互相导入放行；只检查直接 import（含测试文件）：go-toml 自己的依赖由 go.mod 与评审把关。
		// 来源模式 internal/pyenv/... 在目录消失时会自行报“没有匹配到任何包”。
		ID:   rulePyenvPure,
		Desc: "internal/pyenv 只能依赖标准库、github.com/pelletier/go-toml/v2 与 internal/testsandbox（纯 Go 无 CGO；不得依赖 egress、netguard、proctree、pluginipc、update、kernel、gateway、gen、web 等其他任何包）",
		importClause: importClause{
			From:      []string{"internal/pyenv/..."},
			Forbidden: []string{nonStdlibPattern},
			Allow:     []string{"internal/pyenv/...", "internal/testsandbox/...", extPrefix + "github.com/pelletier/go-toml/v2/..."},
			Direct:    true,
		},
	},
	{
		// 环境准备只在命令入口汇合：kernel/cli（duohelm plugin setup）、daemon（--auto-setup-venv）与 duohelm-gateway 的入口。
		// kernel/internal 的任何包（尤其 supervisor：它永远不创建环境，缺环境直接 failed）、gateway/internal 与根 internal 的其他包都不得导入它，
		// 否则“环境准备与拉起分离”的边界会被悄悄打穿。Except 里 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway 是精确匹配（不含子包）。
		// 只检查直接 import（含测试文件）：入口的上游经入口间接使用它是合法的。目录消失时 R33 的来源模式会报“没有匹配到任何包”。
		// 独立模块 desktop/ 不在根模块扫描范围内、但 Go 的 internal 规则允许它导入 internal/pyenv，所以 desktop_test.go 的 desktopRules 对整个 desktop 模块单独禁止。
		ID:   rulePyenvOnly,
		Desc: "根模块内只有 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（均精确匹配，含测试文件）与 pyenv 自身可以直接导入 internal/pyenv（环境准备只在命令入口汇合，supervisor 与其余内部包不得创建环境）；独立模块 desktop/ 由 desktop_test.go 单独禁止",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"kernel/cli", "kernel/cmd/duohelm", "gateway/cmd/duohelm-gateway", "internal/pyenv/..."},
			Forbidden: []string{"internal/pyenv/..."},
			Direct:    true,
		},
	},
	{
		// update 与 updatecli 都是纯 Go、无 CGO，且不依赖任何外壳框架（三个二进制共用）：
		// update 只用标准库、golang.org/x/sys（Windows 文件替换与私有目录）、internal/egress（唯一的受控非回环出站，R24）与 internal/winacl；
		// updatecli 只在 update 之上接命令行，不再直接依赖 egress（出站只在 update.Downloader 里发生）。
		// 与 R33 同型的白名单：kernel、gateway、cobra、bubbletea、Wails 等一律拒绝（kernel、gateway 由 R3 同时禁止），新依赖必须先改本规则。
		// 自身子包（含 cmd/duohelm-sign）的互相导入放行；只检查直接 import（含测试文件）。
		// 来源模式 internal/update/... 与 internal/updatecli/... 在目录消失时会自行报“没有匹配到任何包”。
		ID:   ruleUpdatePure,
		Desc: "internal/update 只能依赖标准库、golang.org/x/sys、internal/egress、internal/winacl 与 internal/testsandbox，internal/updatecli 只能依赖标准库、internal/update 与 internal/testsandbox（纯 Go 无 CGO；不得依赖 kernel、gateway、gen、web、netguard、cobra、外壳框架等其他任何包）",
		importClause: importClause{
			From:      []string{"internal/update/..."},
			Forbidden: []string{nonStdlibPattern},
			Allow: []string{"internal/update/...", "internal/egress", "internal/winacl", "internal/testsandbox/...",
				extPrefix + "golang.org/x/sys/..."},
			Direct: true,
		},
		Also: []importClause{{
			From:      []string{"internal/updatecli/..."},
			Forbidden: []string{nonStdlibPattern},
			Allow:     []string{"internal/update", "internal/updatecli/...", "internal/testsandbox/..."},
			Direct:    true,
		}},
	},
	{
		// 更新能力只在命令入口汇合：update 只能被 updatecli、kernel/cli（update.go 的 check|apply 命令与 daemon 停机适配）与 duohelm-gateway 入口导入；
		// updatecli 只能被 kernel/cli、kernel/cmd/duohelm（注入内置更新源与版本）与 duohelm-gateway 入口导入。
		// kernel/internal（含 supervisor）、gateway/internal 与根 internal 的其他包不得自己下载或替换二进制，也不得绕过 updatecli 直接拼装更新编排。
		// 两组分开列出：把它们放进同一组会让 update 被禁止依赖自己的 cmd 子包（与 R7 注释里的陷阱同理）。
		// Except 里 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway 是精确匹配（不含子包），update、updatecli 自身带 "/..."（含子包）。
		// 只检查直接 import（含测试文件）。独立模块 desktop/ 不在根模块扫描范围内、但 Go 的 internal 规则允许它导入这两个包（还会经 update.Downloader 间接绕过 R24），
		// 所以 desktop_test.go 的 desktopRules 对整个 desktop 模块单独施加同一条约束；将来外壳接入更新入口时须先同步改本规则与 desktopRules。
		ID:   ruleUpdateOnly,
		Desc: "update 只能被 internal/updatecli、kernel/cli、gateway/cmd/duohelm-gateway 直接导入，updatecli 只能被 kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway 直接导入（kernel/cli、kernel/cmd/duohelm、gateway/cmd/duohelm-gateway 精确匹配，不含子包；internal/update、internal/updatecli 自身含子包；均含测试文件；独立模块 desktop/ 由 desktop_test.go 单独禁止；更新能力只在命令入口汇合）",
		importClause: importClause{
			From:      []string{"..."},
			Except:    []string{"internal/updatecli/...", "kernel/cli", "gateway/cmd/duohelm-gateway", "internal/update/..."},
			Forbidden: []string{"internal/update/..."},
			Direct:    true,
		},
		Also: []importClause{{
			From:      []string{"..."},
			Except:    []string{"kernel/cli", "kernel/cmd/duohelm", "gateway/cmd/duohelm-gateway", "internal/updatecli/..."},
			Forbidden: []string{"internal/updatecli/..."},
			Direct:    true,
		}},
	},
	{
		// runver（Issue #87 P8.2c）记录“上次运行的内核版本”并在版本变化时补写 kernel.updated 审计：它只依赖 store（单行表与写事务）与 audit（同事务审计），
		// 测试里用 internal/testsandbox；不得依赖 api、halt、config、supervisor 等其余包，也不得依赖 update 与 updatecli（更新由 CLI 发起，daemon 只凭版本变化确认；R1 的另一面）。
		// 与 R33 同型的白名单；自身子包放行；只检查直接 import（含测试文件）。
		// 第二组与 R17、R27、R31 同型的收口：只有 kernel/cmd/duohelm（精确匹配，不含子包）与 runver 自身可以直接导入它，更新审计只在 daemon 启动路径里写。
		// 第一组的来源模式在目录消失时会自行报“没有匹配到任何包”，所以第二组的禁止目标不需要再单独写“目标存在”测试。
		ID:   ruleRunverScope,
		Desc: "kernel/internal/runver 只能依赖标准库、kernel/internal/store、kernel/internal/audit 与 internal/testsandbox，且只有 kernel/cmd/duohelm（精确匹配，含测试文件）与 runver 自身可以直接导入它（更新审计只在 daemon 启动路径里写）",
		importClause: importClause{
			From:      []string{"kernel/internal/runver/..."},
			Forbidden: []string{nonStdlibPattern},
			Allow:     []string{"kernel/internal/runver/...", "kernel/internal/store", "kernel/internal/audit", "internal/testsandbox/..."},
			Direct:    true,
		},
		Also: []importClause{{
			From:      []string{"..."},
			Except:    []string{"kernel/cmd/duohelm", "kernel/internal/runver/..."},
			Forbidden: []string{"kernel/internal/runver/..."},
			Direct:    true,
		}},
	},
	{
		// 内置更新配置（Issue #151 U1）：internal/updatecli/builtin 存放按发布渠道写死的更新源白名单、默认清单地址与信任公钥，渠道名由 -ldflags 注入。
		// 它只依赖标准库、update（严格 SemVer 与公钥解析口径）与 updatecli（Env 类型），不得依赖任何其他包（尤其不得依赖 egress / netguard：它不联网）；
		// 且只有两个二进制入口 kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（精确匹配，不含子包）与自身可以直接导入它：
		// kernel/cli 与 updatecli 本身只消费入口装配好的 Env，不得自己读取内置常量，否则“信任集只能由入口在编译期装配”的边界会被悄悄打穿。
		// 第一组的来源模式在目录消失时会自行报“没有匹配到任何包”（第二组的禁止目标因此不需要再单独写“目标存在”测试）。
		// 独立模块 desktop/ 由 desktop_test.go 对 internal/updatecli/... 的禁止覆盖（桌面外壳不接更新入口，也不链接内置更新配置）。只检查直接 import（含测试文件）。
		ID:   ruleUpdateBuiltin,
		Desc: "internal/updatecli/builtin 只能依赖标准库、internal/update 与 internal/updatecli，且只有 kernel/cmd/duohelm、gateway/cmd/duohelm-gateway（均精确匹配，含测试文件）与 builtin 自身可以直接导入它（内置更新源与信任公钥只在二进制入口装配）",
		importClause: importClause{
			From:      []string{"internal/updatecli/builtin/..."},
			Forbidden: []string{nonStdlibPattern},
			Allow:     []string{"internal/update", "internal/updatecli", "internal/updatecli/builtin/..."},
			Direct:    true,
		},
		Also: []importClause{{
			From:      []string{"..."},
			Except:    []string{"kernel/cmd/duohelm", "gateway/cmd/duohelm-gateway", "internal/updatecli/builtin/..."},
			Forbidden: []string{"internal/updatecli/builtin/..."},
			Direct:    true,
		}},
	},
	{
		// barstore 只做本地存取：放在子包里是为了让行情基础包 marketdata 不依赖存储，它自己也不接审计、事件、调度与插件调用。
		// 与 R37 同型的白名单；自身子包放行；只检查直接 import（含测试文件）：白名单里的包各自的依赖由它们自己的规则与评审把关。
		ID:   ruleBarstoreScope,
		Desc: "kernel/internal/marketdata/barstore 只能依赖标准库、kernel/internal/store、kernel/internal/marketdata、kernel/internal/scheduler/civil 与 internal/testsandbox",
		importClause: importClause{
			From:      []string{"kernel/internal/marketdata/barstore/..."},
			Forbidden: []string{nonStdlibPattern},
			Allow: []string{"kernel/internal/marketdata/barstore/...", "kernel/internal/marketdata", "kernel/internal/store",
				"kernel/internal/scheduler/civil", "internal/testsandbox/..."},
			Direct: true,
		},
	},
	{
		// 历史行情入口的连接由 daemon 注入（不需要进程就能测试）；调度器以后经它取数，反向导入会成环。检查传递依赖。
		// scheduler 精确匹配：叶子子包 scheduler/civil 不会成环。
		ID:   ruleHistoryScope,
		Desc: "kernel/internal/marketdata/history 不得（直接或间接）依赖 kernel/internal/supervisor 与 kernel/internal/scheduler",
		importClause: importClause{
			From:      []string{"kernel/internal/marketdata/history/..."},
			Forbidden: []string{"kernel/internal/supervisor/...", "kernel/internal/scheduler"},
		},
	},
	{
		// Wails 需要 CGO 与系统 WebView，只能出现在独立模块 desktop/（它不属于根模块，扫描不进入）；根 go.mod 的 require 由 checkGoMod 检查。
		// 与 R15、R19、R20 同型：来源是整个根模块，目标是外部模块，只检查直接 import。
		ID:   ruleWailsScope,
		Desc: "根模块任何包不得直接导入 github.com/wailsapp/ 下的库（Wails 只能出现在独立模块 desktop/，根模块保持纯 Go 无 CGO）",
		importClause: importClause{
			From:      []string{"..."},
			Forbidden: []string{extPrefix + "github.com/wailsapp/..."},
			Direct:    true,
		},
	},
}

// violation 是一条违规。Rule 为规则 ID。
type violation struct {
	Rule string
	Msg  string
}

func (v violation) String() string { return v.Rule + ": " + v.Msg }

// extPrefix 标记“绝对 import 路径”模式：`ext:modernc.org/sqlite/...` 匹配外部模块，不再拼接根模块路径。
// 目标可以是外部模块是为了锁定第三方依赖的使用范围（R15）；来源模式不会用到它。
const extPrefix = "ext:"

// nonStdlibPattern 是特殊的目标模式：匹配任何不属于标准库的 import 路径（项目内包、第三方库与 cgo 的伪包 "C"）。
// 只用作 Forbidden，用来表达“只能依赖标准库”的白名单规则（R21）。
const nonStdlibPattern = "nonstdlib"

// nonInternalPattern 是特殊的目标模式：匹配任何既不是标准库、也不在根模块 internal/... 之内的 import 路径
// （第三方库、根模块 internal 之外的项目内包与根模块自身、名字与根模块相近的路径、cgo 的伪包 "C"、相对路径与空路径）。
// 只用作 Forbidden，用来表达“只能依赖标准库与根 internal 的其他包”的白名单规则（R25）。
const nonInternalPattern = "noninternal"

// isStdlibPath 判断 import 路径是否属于标准库：第一个路径段不含 "."（标准库路径不带域名，项目内包与第三方包都以域名开头）。
// 空路径、cgo 的伪包 "C"（不是标准库，会引入 CGO）与以 "." / ".." 开头的相对路径都算非标准库（Fail-Closed）。
func isStdlibPath(importPath string) bool {
	if importPath == "" || importPath == "C" {
		return false
	}
	first, _, _ := strings.Cut(importPath, "/")
	return !strings.Contains(first, ".")
}

// matchPattern 判断 importPath 是否匹配 pattern。
// 默认相对根模块（`kernel/cli/...`）；`...` 单独出现表示根模块的全部包；`ext:` 前缀表示绝对 import 路径；
// nonStdlibPattern 匹配全部非标准库路径。
func matchPattern(module, pattern, importPath string) bool {
	if pattern == nonStdlibPattern {
		return !isStdlibPath(importPath)
	}
	if pattern == nonInternalPattern {
		return !isStdlibPath(importPath) && !matchFull(module+"/internal/...", importPath)
	}
	if abs, ok := strings.CutPrefix(pattern, extPrefix); ok {
		return matchFull(abs, importPath)
	}
	if pattern == "..." {
		return matchFull(module+"/...", importPath)
	}
	return matchFull(module+"/"+pattern, importPath)
}

// matchFull 匹配完整 import 路径：以 `/...` 结尾时按路径段边界匹配前缀（`.../sqlite` 不匹配 `.../sqlitex`），否则精确匹配。
func matchFull(full, importPath string) bool {
	if prefix, ok := strings.CutSuffix(full, "/..."); ok {
		return importPath == prefix || strings.HasPrefix(importPath, prefix+"/")
	}
	return importPath == full
}

func matchAny(module string, patterns []string, importPath string) bool {
	for _, p := range patterns {
		if matchPattern(module, p, importPath) {
			return true
		}
	}
	return false
}

// checkImports 按规则表检查依赖图。来源范围为空时报告违规：范围没匹配到任何包说明规则已经形同虚设
// （目录改名、模式写错），这属于“未知”，不能当作“没有违规”。
func checkImports(g *graph, rules []importRule) []violation {
	var out []violation
	for _, r := range rules {
		for _, c := range r.clauses() {
			out = append(out, checkClause(g, r, c)...)
		}
	}
	return out
}

func checkClause(g *graph, r importRule, c importClause) []violation {
	var out []violation
	// 每个来源模式都必须至少匹配到一个包：只检查合集会让其中一个目录改名后静默失效。
	for _, pattern := range c.From {
		matched := false
		for p := range g.Pkgs {
			if matchPattern(g.Module, pattern, p) {
				matched = true
			}
		}
		if !matched {
			out = append(out, violation{r.ID, fmt.Sprintf("来源模式 %s 没有匹配到任何包，规则无法生效（%s）", pattern, r.Desc)})
		}
	}
	var sources []string
	for p := range g.Pkgs {
		if matchAny(g.Module, c.From, p) && !matchAny(g.Module, c.Except, p) {
			sources = append(sources, p)
		}
	}
	sort.Strings(sources)
	for _, src := range sources {
		for _, chain := range forbiddenChains(g, src, c.Forbidden, c.Allow, c.Direct) {
			out = append(out, violation{r.ID, fmt.Sprintf("%s（%s）", g.trim(chain), r.Desc)})
		}
	}
	return out
}

// forbiddenChains 从 src 出发广度优先搜索，返回到达每个被禁目标的最短依赖链。
// 被禁目标是命中 forbidden 且没有命中 allow 的 import；命中 allow 的 import 当作普通包继续展开（direct 为 true 时不展开）。
// 起点的边包含 src 自己的测试 import；之后只沿各包的生产代码 import 前进。命中目标后不再向下展开，避免噪音。
// direct 为 true 时只看起点自己的 import，不展开传递依赖。
func forbiddenChains(g *graph, src string, forbidden, allow []string, direct bool) []string {
	s := g.Pkgs[src]
	parent := map[string]string{}
	var queue, hits []string
	visit := func(from string, imports []string) {
		for _, imp := range imports {
			if imp == src {
				continue
			}
			if _, seen := parent[imp]; seen {
				continue
			}
			parent[imp] = from
			if matchAny(g.Module, forbidden, imp) && !matchAny(g.Module, allow, imp) {
				hits = append(hits, imp)
				continue
			}
			queue = append(queue, imp)
		}
	}
	visit(src, append(append([]string{}, s.Imports...), s.TestImports...))
	if direct {
		queue = nil
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		if p, ok := g.Pkgs[cur]; ok {
			visit(cur, p.Imports)
		}
	}
	sort.Strings(hits)
	var chains []string
	for _, h := range hits {
		var rev []string
		for n := h; n != src; n = parent[n] {
			rev = append(rev, n)
		}
		rev = append(rev, src)
		for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
			rev[i], rev[j] = rev[j], rev[i]
		}
		chains = append(chains, strings.Join(rev, " → "))
	}
	return chains
}

// trim 去掉依赖链里的模块路径前缀，让输出更短。
func (g *graph) trim(s string) string { return strings.ReplaceAll(s, g.Module+"/", "") }

// checkGoMod 检查根 go.mod 不得 require / replace 任何 probes/ 模块，也不得 require Wails（R23：Wails 只能在 desktop/ 独立模块里）。
// replace 的目标若是本地目录（没有版本号），路径里出现 probes 目录段也算（如 ./probes/x、../probes/x）。
func checkGoMod(mf *modFile) []violation {
	var out []violation
	isProbeModule := func(p string) bool { return matchPattern(mf.Module.Path, "probes/...", p) }
	for _, r := range mf.Require {
		if isProbeModule(r.Path) {
			out = append(out, violation{ruleNoProbes, fmt.Sprintf("go.mod 不得 require probes 模块：%s", r.Path)})
		}
		if strings.HasPrefix(r.Path, wailsModulePrefix) {
			out = append(out, violation{ruleWailsScope, fmt.Sprintf("go.mod 不得 require Wails 模块（只能出现在 desktop/ 独立模块里）：%s", r.Path)})
		}
	}
	for _, r := range mf.Replace {
		out = append(out, replaceViolations("go.mod", mf.Module.Path, r.Old.Path, r.New.Path, r.New.Version)...)
	}
	return out
}

// replaceViolations 检查一条 replace（go.mod 与 go.work 共用同一套判断，避免两处口径分叉）：
// 旧路径或新路径是 probes 模块，或本地目录目标的路径里出现 probes 目录段，都算违规。
// label 是出处（"go.mod" 或 "go.work"）。
func replaceViolations(label, module, oldPath, newPath, newVersion string) []violation {
	var out []violation
	isProbeModule := func(p string) bool { return matchPattern(module, "probes/...", p) }
	if isProbeModule(oldPath) {
		out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 replace probes 模块：%s", label, oldPath)})
	}
	if isProbeModule(newPath) {
		out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 replace 到 probes 模块：%s => %s", label, oldPath, newPath)})
	}
	if newVersion == "" && hasDirSegment(newPath, "probes") {
		out = append(out, violation{ruleNoProbes, fmt.Sprintf("%s 不得 replace 到 probes 目录：%s => %s", label, oldPath, newPath)})
	}
	return out
}

func hasDirSegment(p, seg string) bool {
	p = strings.ReplaceAll(p, "\\", "/")
	for _, s := range strings.Split(path.Clean(p), "/") {
		// Windows、macOS 默认的文件系统大小写不敏感，./Probes/x 与 ./probes/x 是同一个目录。
		if strings.EqualFold(s, seg) {
			return true
		}
	}
	return false
}
