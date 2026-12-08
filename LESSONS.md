<!-- reviewed-through: 1d9a42c64689bda5a597419de77b054249ed9e5f (2026-12-08 12:46 +0800) -->
# 合并工作教训库（Lessons from Merged Work）

DuoHelm 的日常开发、审查与演进由 Coding Agents 协同完成，人类 Maintainer 负责把控架构边界、产品决策、安全终审与规则升级。

每次夜间复盘审计（Nightly Audit，流程见 [Agent 运维操作手册](docs/agent-operations.md)）会回看当日合入的提交，专门排查三类问题：

- **当天或短期内再次返工的修复**（修漏 sibling、未追踪全路径、掩盖根因）；
- **本不该合入的变更**（范围外改动、破坏既有契约、跳过安全检查、陈旧树覆盖他人提交）；
- **验证过于薄弱的提交**（未手破复现、只跑局部测试、未在真实边界或沙箱下验证、遗留红测）。

在修改代码前必须先阅读本文件。每条教训固定包含：**规则、原因、精确证据（commit / PR / issue）以及出现天数（`Seen N×`）**。

## 演进与晋升机制

1. **三振晋升（3-Day Promotion）**：同一类失误在 **3 个不同日期** 的复盘中被记录（`Seen 3×`），必须从本文件的“活跃教训”晋升写入 [docs/code-standards.md](docs/code-standards.md)，并在本文件“已晋升至代码规范”中留档。
2. **规则代码化（Rule-to-Guard）**：> **当一条规则反复被遗漏时，把检查放到工作已经必经的路径上（When a rule keeps being missed, put its check where the work already runs）。**
   能做成静态扫描、结构校验、契约校验或单元测试守卫的规则，优先下沉到 `scripts/check-repo-guards.mjs` 或对应子包的自动化测试中，而不是无限拉长文本提示词。

## 记录模板

新增教训时请严格遵循以下格式：

```markdown
**<一句可执行的明确规则。>**
- 原因与场景：说明旧做法如何失效、为什么容易被忽略，以及正确的检查/实现方式。
- 证据：列出具体 commit SHA、PR 或 Issue 编号及日期。
- Seen 1× (YYYY-MM-DD).
```

---

## 活跃教训（Active Lessons）

**在 `.github/workflows/` 中覆盖第三方 Action 经 `GITHUB_ENV` 写入的环境变量时，单步骤应使用 step 级 `env`，跨后续多步骤应在其后步骤写入 `GITHUB_ENV`，并在 PR CI 日志中核验最终生效值，不得仅靠本地测目标命令推定 job 级 `env` 生效。**
- 原因与场景：GitHub Actions runner 会先合并 `GITHUB_ENV` 再应用当前步骤的 step 级 `env`，因此 `GITHUB_ENV` 的值会覆盖 job 级 `env`，但会被 step 级 `env` 或后续写入的 `GITHUB_ENV` 覆盖。`actions/setup-go` v7.1.0 经 `GITHUB_ENV` 导出 `GOTOOLCHAIN=local`，仅在本地验证 `GOTOOLCHAIN=local` 会失败、并假设 job 级 `env: GOTOOLCHAIN: auto` 能覆盖它，导致真实 PR CI 在 `buf lint` 步骤用 `go run` 启动 Task（`task@v3.55.0`）时因 Go 1.26.0 版本不足直接退出（Buf 本身尚未运行）。
- 证据：2026-12-05 PR #11（`f3aa9e1b` → `b20989a3`，CI 运行 `47534916507` 实测 `GOTOOLCHAIN` 仍为 `local`，改为在 `setup-go` 后写 `$GITHUB_ENV` 以覆盖后续全部 `$TASK` 步骤）。
- Seen 1× (2026-12-05).

**修改已归档子系统的真相源源码（如向 `scripts/check-repo-guards.mjs` 新增守卫）时，必须在同一 PR 同步更新 `docs/subsystems/` 对应契约文档。**
- 原因与场景：`AGENTS.md` 与 `docs/code-standards.md` 要求修改已归档子系统时同步更新契约文档，但仅改动仓库守卫脚本并同步了 `README.md` / `docs/code-standards.md` 时，容易遗漏 `docs/subsystems/agent-workflow.md`（其“单一真相源”与“重要约束”列出了 `check-repo-guards.mjs` 的全部检查项），导致子系统契约与实际守卫清单脱节。
- 证据：2026-12-06 PR #15（`81c432f2`，向 `scripts/check-repo-guards.mjs` 新增 `checkToolchainDocs` 守卫，同步了 `README.md` 与 `docs/code-standards.md`，未同步更新 `docs/subsystems/agent-workflow.md`）。
- Seen 1× (2026-12-06).

**Go 测试中避免为解析文本/配置而启动 `go` 子进程；确需在临时目录沙箱中调用 `go` 命令时，须在隔离配置内显式运行 `go telemetry off`（设置 `GOTELEMETRY=off` 环境变量无效），防止跨平台 `t.TempDir` 清理竞态。**
- 原因与场景：`go` 命令会在沙箱用户配置目录下写入 telemetry 文件（如 macOS 上的 `Library/Application Support/go/telemetry`），即使子进程退出也可能与 `t.TempDir` 的 `RemoveAll` 清理竞态并报 `directory not empty`，在 Windows 本地难以复现、在 macOS CI 间歇性爆红。实测 Go 工具链的 `GOTELEMETRY` 为只读设置，仅设环境变量 `GOTELEMETRY=off` 时 `go env GOTELEMETRY` 仍为 `local`，需在隔离配置目录内运行 `go telemetry off` 后才会生效；因此能用纯 Go 解析时优先不启 `go` 子进程。
- 证据：2026-12-06 PR #13（`85fa939a` → `4b13ce54`，`kernel/archtest` 调用 `go mod edit -json` 在 `macos-latest` CI 触发 `TempDir RemoveAll cleanup: ... telemetry: directory not empty`，改为测试内自解析 `go.mod` 后消除）。
- Seen 1× (2026-12-06).

**跨平台测试不得把宿主或 CI 的操作系统行为（文件共享模式、Unix socket 路径长度上限、进程退出与探活的先后时序）当作未经断言的前提；平台相关的测试前提必须用可注入的确定性桩构造，或在用例内显式检测并带原因 `t.Skip`，时序分歧须按“时序测试双向留余量，且通过注入延迟复现”注入延迟复现，不得仅凭源码推断放宽断言。**
- 原因与场景：开发机只有 Windows 时，POSIX 与 CI runner 的环境差异只在推送后暴露：本机 Windows 11 上 `share=0` 独占持有文件会令 `os.Open` 返回共享冲突，CI 的 Windows 磁盘却打开成功，测试前提不成立而爆红；macOS CI 的 pytest `tmp_path` 超过 UDS `sun_path` 104 字节上限导致 bind 失败；`-race` 下 proctree disarm watchdog 更慢，Health 连续失败先于“进程退出”到达阈值，端到端断言的日志路径不固定。前者已用注入 `*os.PathError{ERROR_SHARING_VIOLATION}` 的确定性测试取代对环境的依赖（正确做法）；后者的时序根因只是“依据源码的推断，没有在本地复现”，修复方式是把断言放宽为接受两种原因，与 [docs/code-standards.md](docs/code-standards.md) 第二节“时序测试……通过注入延迟复现”的要求不一致。需要 POSIX 实证时，可参照 `dfd1ce8`、`0a3342d`、`fe512dc` 的做法，用一次性临时分支经 `workflow_dispatch` 在三平台 CI 上先取得真实 Red 再推送修复。
- 证据：2026-12-07 PR #31（`db36868` → `7770e4e`，`TestWaitReadyFileRetriesWindowsSharingViolation` 等两个用例在 `windows-latest` CI 上前提不成立而失败，本机为绿）；2026-12-08 PR #33（`4a1dd85` → `02a505c`，macOS pytest UDS 路径超长、macOS 与 ubuntu `go test -race` 的崩溃 / Shutdown 端到端用例断言日志路径不固定，手破复现 `Not run`，时序根因标注为 `Not covered`）。
- Seen 2× (2026-12-07, 2026-12-08).

---

## 已晋升至代码规范（Moved to Code Standards）

以下规则作为 DuoHelm 项目启动阶段的初始工程基线直接写入 [docs/code-standards.md](docs/code-standards.md)（未经本仓库的 `Seen 3×` 流程）。今后 DuoHelm 在自身复盘中若发现某条基线规则不适用，可以按证据修订或降级：

- 修复必须覆盖所有同类 sibling，并端到端追踪全路径；
- 变更必须重算所有建立在旧假设上的下游逻辑与测试；
- 读取、解析或校验失败意味着 `unknown`，绝不等于 `empty`、`none` 或 `equal`；
- 强制手破复现（Red-before-Green），禁止写出在旧代码上也能通过的空壳测试；
- 主干红测即刻止血，禁止以 `fails the same on origin/main`、`passes alone`、`under load` 作为放行借口；
- Commit Body 作为不可抵赖的审计账本，且合入强制 `--match-head-commit`；
- 多 Agent 必须通过独立 `git worktree` 与仓库级 `suite.lock`（所有 worktree 共享）隔离并发冲突。

以下规则在夜间复盘中达到 `Seen 3×`（3 个不同日期），已晋升写入 [docs/code-standards.md](docs/code-standards.md)：

**合入 PR 前必须在 PR 评论中针对最终 `HEAD` 留存实跑命令与结果的书面审查记录，本地/会话内复核、Commit Body 与 PR 正文不能替代。**
- 原因与场景：本地 Advisor 复核、PR 正文或 Commit Body 不会在 GitHub PR 评论区留下审查者针对最终合入 `HEAD` 的实跑命令与结果记录。本区间 11 个已合入 PR 中仅 PR #6 留下了包含最终 SHA 与实跑结果的书面审查评论；其余 10 个横跨 3 个不同日期虽有 GitHub `APPROVED` 批准（且审批指向最终 head），但评审正文与 PR 评论均为空、缺命令与结果记录（其中 PR #10、#12、#13、#14 含评审后追加提交，PR #11/#12/#13 部分追加提交标注“未经独立复核”）。已在 [docs/code-standards.md](docs/code-standards.md) 第三节“PR 合入硬门槛”补充明确“本地复核、Commit Body 与 PR 正文不能替代 PR 评论中的审查记录”。
- 证据：2026-12-04 PR #2（`4242d609`）、PR #4（`5aff7899`，由 `equant88` 合入，缺审查评论）；2026-12-05 PR #9（`20a77bf7`）、PR #10（`d14947d1`，含评审跟进提交 `a143941f`）、PR #11（`d0851780`，含 `b20989a3` 未经独立复核）、PR #12（`f38c35d6`，含评审修复提交 `9a37e5ca` 未经独立复核）；2026-12-06 PR #13（`281b3906`，含审阅修复提交 `31de5391`、`2e227c9e` 未经独立复核）、PR #14（`89b35345`，含审阅修复提交 `7dae1ad1`）、PR #15（`717afed1`）、PR #16（`8f007a90`）。
- Seen 3× (2026-12-04, 2026-12-05, 2026-12-06).
- 晋升后复发（2026-12-06、2026-12-07，供人工决定是否下沉为机械守卫）：2026-12-06 PR #8（`00665db`，在本规则随 PR #19 合入之后合入）只有作者回应评审意见的评论引用了最终 HEAD，其后仅有正文为空的 `APPROVED` 评审，缺审查者针对最终 HEAD 的终审记录；2026-12-07 PR #26（`6cef980`）、PR #27（`2cf735a`，最终 HEAD 为 merge-from-main 提交）、PR #28（`f6ba07b`，改动 `.github/workflows/`，属 [docs/contributors.md](docs/contributors.md) 熔断范围）均无任何 PR 评论，仅有正文为空的 `APPROVED` 评审；PR #30 的 Agy 终审评论针对 `0a3342d`，其后追加 merge-from-main 提交 `3683051`（2026-12-07 20:01 +0800）并以该 SHA 合入，最终 HEAD 没有审查记录。本区间共合入 14 个 PR（#8、#19、#21、#22、#24–#28、#30–#34），其余 9 个（#19、#21、#22、#24、#25、#31、#32、#33、#34）均有引用最终 head SHA 的 PR 评论。

**编写静态守卫或自写配置/语法解析器时，提交前必须对绕过路径与真实工具语义做对抗性排查，确保未知与异常写法一律 fail-closed，且文档与报错文案不得超出守卫实际检查范围。**
- 原因与场景：初稿容易把“键存在、字面匹配或无错误返回”当成合规，或在自写解析器中沿用宿主语言标准库语义而与真实工具分叉——例如 Windows 入口路径大小写敏感导致守卫静默退出 0、`http.Client{Transport: nil}` 被放行并写入“合规”夹具、目录 `go.mod` 与非不存在类 `os.Stat` 错误被吞成跳过条件、`.gitattributes` 行尾注释与 `[!...]` 字符类与真实 `git` 语义相反、`go.work` 未按所在目录解析相对路径、规则文案把黑名单写成白名单、报错推荐的 `grpc.WithContextDialer(netguard.DialContext)` 签名无法编译。编写守卫/解析器时必须按对手视角逐项构造大小写、相对路径基准、显式零值/空值、异常语法与真实工具交叉对照用例，并核对文案与真实检查口径一致。
- 证据：2026-12-05 PR #10（`0e90bcfb` → `a143941f`，`scripts/check-generated.mjs` 入口大小写与 CRLF；同类点 `scripts/nightly-audit.mjs` 仍留待后续修复）、PR #12（`8e49fa02` → `9a37e5ca`，`netguard` 放过显式 `Transport: nil` 且注释/报错 gRPC 签名不符）；2026-12-06 PR #13（`85fa939a` / `4b13ce54` → `31de5391`、`2e227c9e`，`kernel/archtest` 四处盲区/fail-closed 缺口与 R1 文案过严）、PR #14（`3a3fb292` → `7dae1ad1`，`probes` 守卫三处漏报与 `.gitattributes` / README 围栏解析分叉）；2026-12-07 PR #24（`6398a37` → `1a8b69a`、`14d0847`：`scripts/generate-proto.mjs` 的 `declaresService` 正则要求 `{` 与 `service Name` 同行，另起一行写 `{` 时判为“无 service”而不再期望 `*_grpc.pb.go` / `*_pb2_grpc.py`，生成完整性检查 fail-open；`checkUvWorkflows` 已按 job 判定但报错仍写 “the workflow has no step”，文案超出检查口径；`1a8b69a` 另修复 uv 工作流守卫绕过口与 conftest 环境变量前缀清理大小写敏感）；2026-12-08 PR #34（`6fc25f1` → `fe512dc`：`discoverPlugins` 用跟随链接的 `os.Stat` 判断 `duohelm.toml` 是否存在，悬空符号链接得到 `ErrNotExist` 被当作“没有清单”静默跳过，与 `manifest.Load` 用 `Lstat` 拒绝符号链接的口径分叉，fail-closed 被绕开）。
- Seen 4× (2026-12-05, 2026-12-06, 2026-12-07, 2026-12-08). 已在 [docs/code-standards.md](docs/code-standards.md) 第一节新增“守卫与自写解析器提交前必须做对抗性绕过排查”一行（含“同一对象的多个判定点必须使用同一口径”）。

**改动 Go 代码或文档注释后，必须在本地提交前运行与 CI 相同固定版本的 `golangci-lint`（`task lint`），不得仅凭 `go vet` 和 `go test` 提交再靠 PR CI 试错；改动涉及带构建约束（`//go:build`）或平台后缀的文件时，还须按 CI 覆盖的每个 `GOOS` 分别运行同版本 `golangci-lint`。**
- 原因与场景：`go vet` 与 `go test` 覆盖不到 `errcheck` 与 `staticcheck` 规则（例如测试里未显式处理的 `Close`/`Write`/`Setenv` 返回值、注释续行以 `go:` 开头触发 `SA9009`、可化简布尔表达式触发 `QF1001`）。提交前跳过固定版本 `golangci-lint` 会把本可在本地拦截的告警拖到推送后连续追加修复提交（对比：PR #14 在提交前运行固定版本 `golangci-lint` 即当场拦截了 2 处 `QF1001`）。2026-12-07 的复发说明仅在本机（Windows）跑 `task lint` 仍不够：带 `//go:build unix` 的测试文件在 Windows 目标下不会被编译与检查，告警同样拖到 PR CI 的 ubuntu 任务才暴露（对比：同区间的 `dfd1ce8`、`0a3342d`、`ffae9a0` 已按 `GOOS=linux` / `GOOS=darwin` 交叉运行固定版本 `golangci-lint`，可作为正确做法）。
- 证据：2026-12-05 PR #12（`66478031`、`8e49fa02`、`13649401` → 补提交 `6ce62732`，新增测试文件报出 16 处 `errcheck`）；2026-12-06 PR #13（`85fa939a` → `fef6906e` 修复 `SA9009`，`4b13ce54` → `7e696b0d` 修复 `QF1001`，两次均因本地未跑 `golangci-lint` 而在 PR CI 报红）；2026-12-07 PR #25（`1c9b99e` 新增 `kernel/internal/manifest/load_unix_test.go`（`//go:build unix`）→ 补提交 `ffdc07b`，CI 运行 `47783575076` 的 ubuntu lint 报 2 处 `errcheck`，提交 body 自认“本地只跑了 Windows 的 lint，这是验证盲区”）。
- Seen 3× (2026-12-05, 2026-12-06, 2026-12-07). 已在 [docs/code-standards.md](docs/code-standards.md) 第三节第 3 项补充本地固定版本 `golangci-lint` 与按 `GOOS` 交叉 lint 的要求。

---

## 已固化为机械守卫（Promoted to Guard Tests）

以下规则已由 [scripts/check-repo-guards.mjs](scripts/check-repo-guards.mjs) 与 [scripts/check-commit-messages.mjs](scripts/check-commit-messages.mjs) 机械强制执行（CI 与本地必跑）：

- 必需治理文档（`CLAUDE.md`、`AGENTS.md`、`LESSONS.md`、`docs/code-standards.md`、`docs/subsystems/README.md`、`docs/contributors.md`、`docs/agent-operations.md`、`.github/pull_request_template.md`）不得缺失；
- `CLAUDE.md` 必须同时注入 `@AGENTS.md` 与 `@LESSONS.md`；
- `LESSONS.md` 必须维护有效的 `<!-- reviewed-through: ... -->` 审计水位线标记；
- 治理与设计文档中的相对 Markdown 链接不得断链；
- `docs/subsystems/` 下的每份子系统设计文档必须在 `docs/subsystems/README.md` 登记索引；
- 会在 push 到 `main` 时运行的 CI 工作流，`cancel-in-progress` 只能是 `false` 或引用 ref / 事件类型的条件表达式，确保主干能产出完整绿构建作为发布锚点；
- PR 中每个非合并提交的 subject 必须是 `<area>: <行为变化>`（描述部分用中文书写，至少含一个汉字），body 必须包含 `Not run` / `Not tried` / `Not covered` 披露行；
- PR 标题须满足与 subject 相同的格式与中文要求（[.github/workflows/pr-title.yml](.github/workflows/pr-title.yml)，标题被编辑时重跑）。
