<!-- reviewed-through: 45dedb39107d738675e27864e6433e24d82d3067 (2026-12-22 19:30 +0800) -->
# 合并工作教训库（Lessons from Merged Work）

DuoHelm 的日常开发、审查与演进由 Coding Agents 协同完成，人类 Maintainer 负责把控架构边界、产品决策、安全终审与规则升级。

每次夜间复盘审计（Nightly Audit，流程见 [Agent 运维操作手册](docs/agent-operations.md)）会回看当日合入的提交，专门排查三类问题：

- **当天或短期内再次返工的修复**（修漏 sibling、未追踪全路径、掩盖根因）；
- **本不该合入的变更**（范围外改动、破坏既有契约、跳过安全检查、陈旧树覆盖他人提交）；
- **验证过于薄弱的提交**（未手破复现、自己挑测试跑而没有按 `task test:affected` 的范围运行、未在真实边界或沙箱下验证、遗留红测）。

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

**不得推送 body 为占位草稿的提交（如“草稿，待全量验证后重写”）再由后续提交“补全验证记录”；每个提交的 body 必须在推送时就是该提交自身的完整审计账本。**
- 原因与场景：`check-commit-messages.mjs` 只检查 subject 格式与 `Not run` / `Not tried` / `Not covered` 披露行是否存在，一行“Not run: 全量验证”就能让占位 body 机械过关。`6188812` 是 M3.2a 的主体提交（新增 `kernel/apistate`、`kernel/internal/api`、archtest R16 与契约文档，约 20 个文件），body 只有“草稿，待全量验证后重写”与“Not run: 全量验证”两行，推送后 CI 才暴露 `apistate.Read` 的 `os.SameFile` 缺陷；作者因不改写已推送历史，在修复提交 `a59b10b` 的 body 里写下整个 M3.2a 的根因、手破复现与验证记录，并声明“两个提交合起来才是完整改动，以本提交 body 为准”。`git blame` 落到 `6188812` 的任何一行都找不到它的审计记录，违背“每个提交的 body 必须写清根因、同类排查范围、手破复现证据、运行的完整命令与结果”。正确做法：推送前写好完整 body（必要时 `git commit --amend`），写明本地跑过的检查；全量测试由 PR CI 运行，按 [AGENTS.md](AGENTS.md) 写 `Not run: 全量测试，由 PR CI 运行` 即为完整披露，不算占位；这条可考虑在 `check-commit-messages.mjs` 中机械拒绝“草稿”“待…重写”“TODO”等占位措辞。
- 2026-12-22 的复发形式不同：body 内容完整，但推送时全量测试还没有结果，只能如实写“仍在运行”，结论事后补在 PR 评论里，提交自身的账本始终缺这一项。
- 证据：2026-12-12 PR #71（`6188812` 占位 body → `a59b10b` 补写 M3.2a 账本）；2026-12-22 PR #172（`a8acfb6` 的 body 写明“全量 task test 在提交时仍在本机运行，没有结果”），PR #165（`6b56ae8`）、PR #171（`4dfd908`）同样在全量测试结束前提交。
- Seen 2× (2026-12-12, 2026-12-22).

**用脚本批量写入文档时，替换必须用函数式回调或经过转义的替换串，并在提交前逐个文件复核 `git diff`；不得只靠 `check-repo-guards` 判断文档完好。**
- 原因与场景：JS 的 `String.prototype.replace(字符串, 字符串)` 会展开替换串中的 `$&`、`` $` ``、`$'` 等特殊模式。文档里一旦写入正则（如 `^[a-z0-9_][a-z0-9_.-]*$`），结尾的 `` $` `` 就会被展开成“匹配位置之前的全部文本”。`d8bebe8` 因此把根 README 前 21 行重复插入到 secrets 条目中间。仓库守卫只检查链接与索引，不检查内容重复，该损坏两轮独立审核才发现（阻塞项），由 `8d2d755` 从 `origin/main` 重新生成并逐行 diff 复核后修复。
- 证据：2026-12-09 PR #55（`d8bebe8` → `8d2d755`，Agy 独立审核 #1 / #2 均列为阻塞项；`8d2d755` 的 Not tried 记录了“为 README 内容重复新增机械守卫”留待后续评估）；2026-12-14 PR #98（`6b0a95c` → `f0227b1`：替换串拼接错误，把 JS 箭头函数字面量 `()=>'` 写进根 README 第 14 行，并把 `KernelService` 条目与它的说明拆开；两份 Agy 审核均列为阻塞项，仓库守卫没有报错）。
- Seen 2× (2026-12-09, 2026-12-14).

**本机无法运行 `-race`（Windows 无 cgo 工具链）时，新增或修改含 goroutine 的测试替身或测试辅助，必须先经一次性分支在 Linux / macOS 跑 `go test -race` 取得结果再推送 PR；`WaitGroup.Add` 一类登记必须在被测代码启动的 goroutine 之外完成，或用信号保证它 happens-before `Wait`。**
- 原因与场景：`keyring_test.go` 的 `fakeKeyring` 在 `keyringStore.call` 启动的 goroutine 里执行 `inflight.Add(1)`。超时或取消用例在调用方拿到返回后就结束，此时 Cleanup 的 `inflight.Wait()` 可能与尚未执行的 `Add` 并发，`-race` 报 DATA RACE。本机无法 `-race`，该问题直到 PR CI 的 ubuntu 与 macOS 任务才暴露，只能追加修复提交，Red 只能引用 CI 运行（`22cb0fc` 的 Not tried 自认没有先在一次性分支上取得 `-race` 结果）。同一 PR 的 `95d00c7`、`a262ed4` 已用一次性分支经 workflow_dispatch 在 ubuntu 上先取得真实 Red 与 Green，可以作为正确做法。
- 证据：2026-12-09 PR #57（`0b2061f` → CI 运行 `48299515906` 的 `TestKeyringTimeoutUnresponsiveBackend/respectCtx=false`、`TestKeyringCallerContext` DATA RACE → `22cb0fc`）。
- Seen 1× (2026-12-09).

**改动打包脚本、发布工作流或探针工作流后，必须在最终 HEAD 上等对应的 `workflow_dispatch` 试跑（Release Package 的 `dry_run`、Probe P8）全部结束且成功，再合入；试跑“尚未结束”或已失败时不得合入。**
- 原因与场景：这些工作流不在 PR 的必跑 CI 里，PR 全绿不代表打包能成功，缺陷只有真实 runner 能暴露。2026-12-20 的打包流水线合入后才第一次实跑：Probe P8 运行 `50584812710` 因内置 Python 的 `share/terminfo` 含仅大小写不同的条目而失败，Release Package 运行 `50588126491` 又因基线容器缺 `file`、DMG 封装吞掉 `hdiutil` 报错而失败，当天连补两个 PR。2026-12-22 的 PR #166 正文写明试跑 `50983460312` “开 PR 时尚未结束，结果以该运行为准”，该运行在 13:51 (+0800) 以失败结束（Windows runner 没有 `unzip`），PR 仍在 13:57 合入，`main` 上的发布流程随即被阻塞，只能另开 Issue #169 修复。正确做法见 PR #172：在最终提交 `a38bf49` 上试跑成功（运行 `51034177904`）后才合入。
- 证据：2026-12-20 PR #148（`9276b4d`）、PR #149（`d5a27e5`）均为合入后补修；2026-12-22 PR #166（`d227173`）→ PR #172（`a8acfb6`）。
- Seen 2× (2026-12-20, 2026-12-22).

**修复 Windows 文件共享冲突时，必须把同一文件的读取、删除、重命名覆盖、备份改名与失败回滚一并排查，重试放进生产代码的共用函数；测试替身里不得用手写重试绕过生产缺陷。**
- 原因与场景：Go 的 `os.Open` 在 Windows 上不带 `FILE_SHARE_DELETE`，只要有并发读取，删除与重命名覆盖都会以 `ERROR_SHARING_VIOLATION` 或 `ERROR_ACCESS_DENIED` 失败。`46ca38d` 在测试替身 `stopSoon` 里手写 200 次重试，掩盖了生产函数 `apistate.RemoveFile` 的同一缺陷；`5bd63ac` 修复删除时，同类排查只搜了 `os.Remove`，漏掉同一个包里 `WriteFile` 的 `os.Rename`，三天后才由 `6b56ae8` 补上，期间内核崩溃后重新拉起会偶发失败。`internal/update/install_archive.go` 的 `rollbackLocked` 在所审 HEAD 上仍是不重试的 `os.Rename`，`9f24851` 已披露 `TestApplyArchiveSmokeFailureRollsBackToOldBinary` 的相关失败，但没有对应 Issue。
- 证据：2026-12-19 PR #136（`46ca38d` → `5bd63ac`）；2026-12-22 PR #165（`6b56ae8`，Issue #164）。
- Seen 2× (2026-12-19, 2026-12-22).

**URL 路径或查询串里带一次性令牌时，凡是会输出 URL 的位置（请求日志、拒绝日志、`*url.Error`、探针报告）都必须先脱敏，并用捕获真实输出的测试断言令牌不出现。**
- 原因与场景：令牌放在路径里时，泄露不需要显式打印令牌，记录 `r.URL.Path` 或原样返回 HTTP 客户端错误就够了，按“令牌”“token”搜索日志调用找不到这类位置。`9726f33` 的 `Security.Guard` 拒绝 `/pair/<token>` 请求时把原始路径写入 Warn 日志，此时令牌尚未消费、仍然有效；次日的探针 P10 又直接返回 `*url.Error`，其文本含完整配对链接，会写进报告与 `-summary`。两处都由审核发现。
- 证据：2026-12-18 PR #119（`9726f33` → `54f3d34`，新增 `TestGuardRejectLogRedactsPairToken`）；2026-12-19 PR #133（`272d5d4` → `27e8d5c`，新增 `redactURLError` 与 `TestTransportErrorRedactsPairToken`）。
- Seen 2× (2026-12-18, 2026-12-19).

**持锁时不得调用会同步等待其他线程的回调；包内有两把以上的锁时，必须写明唯一的加锁顺序，提交前逐个核对持锁期间的调用是否反向取锁，并用带超时的确定性用例覆盖。**
- 原因与场景：[docs/code-standards.md](docs/code-standards.md) 第一节已有“锁内绝不阻塞”，但两次缺陷都藏在间接调用里，只看加锁的函数本身发现不了。`windowCtl.Show` 持有 `c.mu` 调用 `raise`，后者经 `InvokeSync` 等待 UI 线程，而 UI 线程上的 `WindowClosing` 钩子要取同一把锁，外壳会永久卡死；`gatewayclient` 的 `syncClients` 按 `m.mu` → `c.mu` 取锁，`Client.connect` 却在持有 `c.mu` 时经 `isClosed` 取 `m.mu`。两处都由审核发现，修复都先用带超时的用例取得真实 Red。
- 证据：2026-12-14 PR #95（`ccf2a0c` → `77b0290`）；2026-12-15 PR #107（`b927884` → `9a6195d`）。
- Seen 2× (2026-12-14, 2026-12-15).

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
- 晋升后复发（2026-12-08，`1d9a42c..3246210` 区间复盘）：PR #41 的 Agy 终审针对 `9c7bda3`，其后追加 merge-from-main 提交 `f700d81` 并以该 SHA 合入（由 `xiaoapple0` 合入），最终 HEAD 没有审查记录，与 PR #30 同型；PR #40（`8b5e218`，仅新增 `LICENSE`，由 `xiaoapple0` 合入）合入前没有任何审查评论，唯一评论“同意加MIT协议”发于合入之后（2026-12-09）。本区间共合入 20 个 PR（#35、#37–#48、#52–#55、#57–#59），其余 18 个均有引用最终 HEAD SHA 的 `## [Agy 终审]` 终审评论。两例均为“终审后再 merge-from-main”或 Maintainer 直接合入，可考虑在合入流程中机械比对终审 SHA 与最终 HEAD。
- 2026-12-11 至 2026-12-13（`3246210..89e7b4f` 区间复盘）未见复发：本区间合入的 19 个 PR（#64–#82）均有引用最终 HEAD SHA 的 PR 评论或评审，且各有一条终审评论。
- 晋升后复发（2026-12-18 至 2026-12-22，`89e7b4f..45dedb3` 区间复盘）：PR #121（`ca7d882`，2026-12-18）与 PR #145（`5d7d0fa`，2026-12-20）的两份 Agy 审核均为 CHANGES_REQUESTED，修复后只有作者的处理摘要，没有审查者针对最终 HEAD 的终审，其中 #145 的摘要也只到 `ff96dd2`；PR #165（`ba65fa4`，2026-12-22）唯一的审核针对 `6b56ae8`，结论写明 macOS CI 为红、“暂不建议合入”，其后追加两次 merge-from-main 即合入；PR #166（`d227173`，2026-12-22）没有任何评论，正文自述“未经独立复核”，且改动了 `.github/workflows/release-package.yml`。#121、#145、#166 由 `xiaoapple0` 合入，#165 由 `equant88` 合入。正面例子：PR #163 在 merge-from-main 之后针对新 HEAD `d5d5c8c` 补了审查记录。

**编写静态守卫或自写配置/语法解析器时，提交前必须对绕过路径与真实工具语义做对抗性排查，确保未知与异常写法一律 fail-closed，且文档与报错文案不得超出守卫实际检查范围。**
- 原因与场景：初稿容易把“键存在、字面匹配或无错误返回”当成合规，或在自写解析器中沿用宿主语言标准库语义而与真实工具分叉——例如 Windows 入口路径大小写敏感导致守卫静默退出 0、`http.Client{Transport: nil}` 被放行并写入“合规”夹具、目录 `go.mod` 与非不存在类 `os.Stat` 错误被吞成跳过条件、`.gitattributes` 行尾注释与 `[!...]` 字符类与真实 `git` 语义相反、`go.work` 未按所在目录解析相对路径、规则文案把黑名单写成白名单、报错推荐的 `grpc.WithContextDialer(netguard.DialContext)` 签名无法编译。编写守卫/解析器时必须按对手视角逐项构造大小写、相对路径基准、显式零值/空值、异常语法与真实工具交叉对照用例，并核对文案与真实检查口径一致。
- 证据：2026-12-05 PR #10（`0e90bcfb` → `a143941f`，`scripts/check-generated.mjs` 入口大小写与 CRLF；同类点 `scripts/nightly-audit.mjs` 仍留待后续修复）、PR #12（`8e49fa02` → `9a37e5ca`，`netguard` 放过显式 `Transport: nil` 且注释/报错 gRPC 签名不符）；2026-12-06 PR #13（`85fa939a` / `4b13ce54` → `31de5391`、`2e227c9e`，`kernel/archtest` 四处盲区/fail-closed 缺口与 R1 文案过严）、PR #14（`3a3fb292` → `7dae1ad1`，`probes` 守卫三处漏报与 `.gitattributes` / README 围栏解析分叉）；2026-12-07 PR #24（`6398a37` → `1a8b69a`、`14d0847`：`scripts/generate-proto.mjs` 的 `declaresService` 正则要求 `{` 与 `service Name` 同行，另起一行写 `{` 时判为“无 service”而不再期望 `*_grpc.pb.go` / `*_pb2_grpc.py`，生成完整性检查 fail-open；`checkUvWorkflows` 已按 job 判定但报错仍写 “the workflow has no step”，文案超出检查口径；`1a8b69a` 另修复 uv 工作流守卫绕过口与 conftest 环境变量前缀清理大小写敏感）；2026-12-08 PR #34（`6fc25f1` → `fe512dc`：`discoverPlugins` 用跟随链接的 `os.Stat` 判断 `duohelm.toml` 是否存在，悬空符号链接得到 `ErrNotExist` 被当作“没有清单”静默跳过，与 `manifest.Load` 用 `Lstat` 拒绝符号链接的口径分叉，fail-closed 被绕开）。
- Seen 4× (2026-12-05, 2026-12-06, 2026-12-07, 2026-12-08). 已在 [docs/code-standards.md](docs/code-standards.md) 第一节新增“守卫与自写解析器提交前必须做对抗性绕过排查”一行（含“同一对象的多个判定点必须使用同一口径”）。
- 晋升后复发（2026-12-08、2026-12-09，均在 PR 内被评审拦下、未带缺陷合入，供人工决定是否需要更强的提交前检查）：2026-12-08 PR #43（`d8c1915` → `3dffe1e`：eventbus 时间守卫用单个字符串变量记 `time` 的本地名，多别名导入时先导入的别名可绕过；文档写“只有 `systemClock` 可读系统时间”，实际是整个 `clock.go` 文件豁免，文案超出检查口径；已核对照抄该守卫的 audit、scheduler 均已用 map 收集本地名）；2026-12-09 PR #48（`9bc6448` → `670ad50`：自写规格解码沿用 `encoding/json` 语义，缺字段取零值、键名大小写不敏感、重复键取末值；`GetRun` / `FindRun` / `ListRuns` 与 `Get` / `Delete` 对非法标识符口径分叉）；2026-12-09 PR #57（`0b2061f` → `95d00c7`：`TestDefaultTestsNeverTouchRealKeyring` 只禁两个标识符，`newPlatformKeyring`、直接构造平台后端、`"keyring"` 字符串字面量均可绕过，注释超出检查口径）。
- 晋升后复发（2026-12-11 至 2026-12-13，`3246210..89e7b4f` 区间复盘，均在 PR 内被审核或 CI 拦下、未带缺陷合入）：2026-12-11 PR #64（`6f71428` → `1ee14f6`：探针自写 `api.json` 解析用 `dec.More()` 判断尾部内容，多余的 `}` / `]` 被放过，端口用 `strconv.Atoi` 放过 `+43210` 与前导零）；2026-12-12 PR #69（`66df61e` → `a5a6851`：文档与注释声称强制 `protoc-gen-connect-go` 与 `connectrpc.com/connect` 同版本，守卫只把二者各自与 README 核对，二者一起漂移时静默通过，文案超出检查口径）、PR #71（`6188812` → `f673830`：Token 校验沿用 `base64.RawURLEncoding.Strict()` 语义，标准库静默忽略 `\r` / `\n`，带换行的 Token 通过 Fail-Closed 校验）、PR #73（`fb9857c` → `ff24c34`：api 的 `checkReason` 只查长度，halt 的 `validateText` 另拒控制字符，同一对象两处判定口径分叉）；2026-12-13 PR #76（`9be0e1c` → `1f60c7a`：CLI 的 `checkDataDir` 把显式 `--data-dir ""` 当作未设置而回退默认目录，与 daemon 用 `fs.Visit` 拒绝显式空串的口径分叉）。
- 晋升后复发（2026-12-14 至 2026-12-20，`89e7b4f..45dedb3` 区间复盘，均在 PR 内被审核或 CI 拦下）：2026-12-14 PR #101（`50bcd0d`，JSON `null` 与条目重复键）、PR #104（`ad87c35`，Unix 上放行 `C:x.json`）、PR #106（`51008f5`，R24 漏掉独立的 desktop 模块）；2026-12-18 PR #114（`546280e`，R25 口径）、PR #124（`d38cd3e`，base64 解码忽略换行，与 PR #71 同型）；2026-12-19 PR #126（`d42a3e3`，显式空参数，与 PR #76 同型）、PR #137（`363248c`，`plugin.id` 口径与 BOM）、PR #142（`0985225`，状态文件不可读被当作内核未运行）；2026-12-20 PR #146（`4a22116`，脚本入口路径大小写，与 PR #10 同型）、PR #150（`e036e41`，R34 / R36 再次漏掉 desktop 模块，与 PR #106 同型）。其中四处与已记录的缺陷同型，说明新写守卫时没有对照本条已有证据；PR #10 留下的同类点 `scripts/nightly-audit.mjs` 的 `isMain` 在所审 HEAD 上仍区分大小写。

**改动 Go 代码或文档注释后，必须在本地提交前运行与 CI 相同固定版本的 `golangci-lint`（`task lint`），不得仅凭 `go vet` 和 `go test` 提交再靠 PR CI 试错；改动涉及带构建约束（`//go:build`）或平台后缀的文件时，还须按 CI 覆盖的每个 `GOOS` 分别运行同版本 `golangci-lint`。**
- 原因与场景：`go vet` 与 `go test` 覆盖不到 `errcheck` 与 `staticcheck` 规则（例如测试里未显式处理的 `Close`/`Write`/`Setenv` 返回值、注释续行以 `go:` 开头触发 `SA9009`、可化简布尔表达式触发 `QF1001`）。提交前跳过固定版本 `golangci-lint` 会把本可在本地拦截的告警拖到推送后连续追加修复提交（对比：PR #14 在提交前运行固定版本 `golangci-lint` 即当场拦截了 2 处 `QF1001`）。2026-12-07 的复发说明仅在本机（Windows）跑 `task lint` 仍不够：带 `//go:build unix` 的测试文件在 Windows 目标下不会被编译与检查，告警同样拖到 PR CI 的 ubuntu 任务才暴露（对比：同区间的 `dfd1ce8`、`0a3342d`、`ffae9a0` 已按 `GOOS=linux` / `GOOS=darwin` 交叉运行固定版本 `golangci-lint`，可作为正确做法）。
- 证据：2026-12-05 PR #12（`66478031`、`8e49fa02`、`13649401` → 补提交 `6ce62732`，新增测试文件报出 16 处 `errcheck`）；2026-12-06 PR #13（`85fa939a` → `fef6906e` 修复 `SA9009`，`4b13ce54` → `7e696b0d` 修复 `QF1001`，两次均因本地未跑 `golangci-lint` 而在 PR CI 报红）；2026-12-07 PR #25（`1c9b99e` 新增 `kernel/internal/manifest/load_unix_test.go`（`//go:build unix`）→ 补提交 `ffdc07b`，CI 运行 `47783575076` 的 ubuntu lint 报 2 处 `errcheck`，提交 body 自认“本地只跑了 Windows 的 lint，这是验证盲区”）。
- Seen 3× (2026-12-05, 2026-12-06, 2026-12-07). 已在 [docs/code-standards.md](docs/code-standards.md) 第三节第 3 项补充本地固定版本 `golangci-lint` 与按 `GOOS` 交叉 lint 的要求。
- 晋升后复发（2026-12-19，`89e7b4f..45dedb3` 区间复盘）：PR #133（`27e8d5c` → `aba06a4`）的 lint 问题落在独立模块 `probes/p10-remote-web`，根模块的 `task lint` 不扫描 `probes/*` 与 `desktop/`，改动这些模块时须进入各自目录运行同版本 `golangci-lint`。

**跨平台测试不得把宿主或 CI 的操作系统行为（文件共享模式、Unix socket 路径长度上限、文件原子替换语义、进程退出与探活的先后时序、异步取消与事件到达顺序）当作未经断言的前提；平台相关的测试前提必须用可注入的确定性桩构造，或在用例内显式检测并带原因 `t.Skip`，时序分歧须按“时序测试双向留余量，且通过注入延迟复现”注入延迟复现，不得仅凭源码推断放宽断言。**
- 原因与场景：开发机只有 Windows 时，POSIX 与 CI runner 的环境差异只在推送后暴露：本机 Windows 11 上 `share=0` 独占持有文件会令 `os.Open` 返回共享冲突，CI 的 Windows 磁盘却打开成功，测试前提不成立而爆红；macOS CI 的 pytest `tmp_path` 超过 UDS `sun_path` 104 字节上限导致 bind 失败；`-race` 下 proctree disarm watchdog 更慢，Health 连续失败先于“进程退出”到达阈值，端到端断言的日志路径不固定（修复方式是把断言放宽为接受两种原因，时序根因只是“依据源码的推断”）。2026-12-12 的复发集中在控制 API：`TestStreamContext` 在 `Shutdown` 返回后立即用 `select/default` 断言流 context 已取消，而取消经 `context.AfterFunc` 在独立 goroutine 中异步进行，本机调度够快、ubuntu 失败；daemon 端到端测试假定订阅后的第一条事件必是 `seq=1` 的 `kernel.halt`，`windows-latest` CI 上 stub 插件的启动期 `plugin.state` 先到，另一用例假定 Upsert / Reload / Resume 在 1.5 s 内完成；`apistate.Read` 用 `os.SameFile` 比较 `Lstat` 与已打开句柄，把 POSIX 上合法的原子重命名误判为 `ErrInvalid`，该用例在 Windows 不编译、只有 CI 能暴露；探针工作流用 `node --test web/`，本机 Node 26 递归找测试文件、CI 的 Node 22 把目录当模块路径而失败。值得照做的修复：`803cb61` 与 `c559ceb` 都先在回调或适配器里注入延迟取得稳定 Red，再改测试；需要 POSIX 实证时参照 `dfd1ce8`、`0a3342d`、`fe512dc` 与 M3.2a 的 `tmp/m3.2a-posix-red-20261212` 一次性分支，经 `workflow_dispatch` 在三平台 CI 上先取得真实 Red 再推送修复。
- 证据：2026-12-07 PR #31（`db36868` → `7770e4e`，`TestWaitReadyFileRetriesWindowsSharingViolation` 等两个用例在 `windows-latest` CI 上前提不成立而失败，本机为绿）；2026-12-08 PR #33（`4a1dd85` → `02a505c`，macOS pytest UDS 路径超长、macOS 与 ubuntu `go test -race` 的崩溃 / Shutdown 端到端用例断言日志路径不固定，手破复现 `Not run`，时序根因标注为 `Not covered`）；2026-12-12 PR #65（`c7d6c87` → `7585d7b`，CI 运行 `48917428690` 的 Node 22 失败）、PR #71（`6188812` → `a59b10b`，CI 运行 `48965829876` 的 ubuntu / macOS `TestConcurrentReadersNeverSeePartialFile` 失败；→ `803cb61`，`workflow_dispatch` 运行 `48966506975` 的 ubuntu `TestStreamContext` 失败）、PR #75（`96cb597` → `c559ceb`，CI 运行 `48989285141` 的 `windows-latest` 首条事件为 `plugin.state`，`c559ceb` 自认 macOS 与 ubuntu 失败日志未逐行核对）。
- Seen 3× (2026-12-07, 2026-12-08, 2026-12-12). 已在 [docs/code-standards.md](docs/code-standards.md) 第二节新增“平台相关的测试前提必须构造或断言”一行。
- 晋升后复发（2026-12-15 至 2026-12-22，`89e7b4f..45dedb3` 区间复盘）：2026-12-15 PR #109（`c86da47`）；2026-12-18 PR #114（`958780e`）、PR #120（`d87d544`）、PR #125（`2ee8c6d`）；2026-12-19 PR #126（`f6cb622`）、PR #141（`fd77a2a`）；2026-12-20 PR #145（`ff96dd2` → `5d7d0fa`，同一用例连修两次）、PR #153（`fc2c835`）；2026-12-22 PR #163（`939cfc5`）、PR #171（`4dfd908`）。多数修复先注入延迟取得真实 Red 再改测试，做法正确；但 PR #141 的 Red 只能引用 PR CI 运行 `50485823433`，body 自认没有先经一次性分支取得。

**接入或落地改变了某个子系统的现状时，必须按语义措辞（如“尚无调用方接入”“目前没有调用方”“属 M2.x”“尚未实现”）与里程碑编号同时全仓搜索过期陈述，改完后重跑同一组搜索，并在 Commit Body 写明剩余命中数或逐条列出保留的例外；不得只声称“已 grep”。**
- 原因与场景：只按里程碑编号或单一措辞搜索时，同一事实的其他写法会漏网，过期的“尚无调用方接入”等陈述就会合入 `main`，后续 PR 还要反复返工。`5b9de16` 的 body 声称已“grep M2.8b / M2.8 全仓，更新所有未来时表述”，但 `docs/decisions/platform-tech-stack.md` “密钥存储”行与 `docs/subsystems/secrets.md` 开头两处字面包含 `M2.8b` 的“没有调用方接入”仍未更新（`secrets.md` 本身就在该提交的改动里），根 README 的 audit / eventbus / secrets 三处同类陈述由评审后的 `47bfc20` 补改；`0b835e9` 声称已搜索“调用方接入”，仍漏掉 `docs/subsystems/README.md` 调度与密钥库两行的“尚无调用方接入”，以及 `secrets.md` 开头，推送后经 Advisor 复核才由 `77bf74d` 补改。2026-12-12 的 `96cb597`（M3.3）body 写明搜索词含 `daemon 装配` 与 `M3.3`、“改完后重跑同一组搜索，剩余命中均为保留的例外”，但 `docs/subsystems/eventbus.md` `kernel.halt` 一行字面包含两者的“目前没有 daemon 装配（M3.3）”仍未更新并随 PR #75 合入 `main`，次日 M3.7 的 `a8f3ef1` 才补改；说明即使列出了搜索词，若没有逐条核对每个命中，同样会漏。2026-12-13 的 `9be0e1c`（M3.4a，新增 `kernel/client` 与 `kernel/cli`）漏改根 README 第 14 行“客户端尚未实现”，由评审后的 `1f60c7a` 补改。可以参照 `77bf74d` 与 `425b0d5` 的做法：用 `go list` 核对真实 import 关系，按搜索词逐项列出剩余命中数并逐条说明保留原因。
- 证据：2026-12-09 PR #58（`5b9de16` → `47bfc20`；过期陈述随该 PR 合入 `main`）；2026-12-11 PR #59（`0b835e9` 才更正 `platform-tech-stack.md`，同一提交又漏改两处，由 `77bf74d` 补改）；2026-12-12 PR #75（`96cb597`，eventbus.md 的过期陈述随该 PR 合入 `main`，2026-12-13 PR #82 的 `a8f3ef1` 补改）；2026-12-13 PR #76（`9be0e1c` → `1f60c7a`）。
- Seen 4× (2026-12-09, 2026-12-11, 2026-12-12, 2026-12-13). 已在 [docs/code-standards.md](docs/code-standards.md) 第一节新增“落地或接入后必须清理全仓过期陈述”一行。
- 晋升后复发（2026-12-14、2026-12-19，`89e7b4f..45dedb3` 区间复盘）：2026-12-14 PR #105（`83e0580`）；2026-12-19 PR #135（`7b71527`）、PR #143（`738d783`，前一提交的 body 声称已搜索，仍有遗漏）。均由审核后的跟进提交补改。

**探针或检查程序判定 PASS 前，必须断言真实测量确实发生、被测对象集合完整且正确（地址非空且合法、进程集合含全部被拉起的实例、采样不混入其他进程），并保留子步骤的真实退出码；“什么都没测到”“对象缺失”或退出码被吞时一律判 FAIL / ERROR。**
- 原因与场景：探针的结论会写进 README 与技术选型决策，判定口径一旦 fail-open，错误数字或假通过就会被当成实测证据。`check71` 的清理判定只核对内核进程，等待后仍存活的外壳不计入；`check72` 只按运行期间每秒轮询到的 `api.json` 记录回收内核，最后一个晚于末次轮询被拉起的内核（pid 21319）漏回收，自身的 7.2-cleanup 却报“全部已退出”，判定与事实分叉；7.2-3 在内核未就绪时页面拿到空 `kernelAddr`，三次 fetch 因 URL 非法在发出前就抛 TypeError，被当成“被拒”，一次真实请求都没发就 PASS，`check72` 也只采信页面上报的 `blocked`；`docker-matrix.sh` 用 `docker run ... || echo` 吞掉容器退出码，只靠 grep `FAIL` 判败，镜像拉取失败或脚本提前中止会静默返回 0；macOS 上 `memsample.Tree` 无条件并入全部 `com.apple.WebKit.*` 进程，纯 Go 内核的内存被记成 47.5 MB 写进 README（实为 4.4 MB）。这些都要靠审核或 CI 才发现。正确做法见 `683e7f5`（verdict 要求上报合法 `kernelAddr`，否则 FAIL）、`ed2aad9`（外壳退出后清理前再读一次 `api.json`，kill 可注入并有确定性测试）、`3111cbd`（累计 rc，新增只算真实进程树的 `TreeOnly`）。2026-12-19 的探针 P10 再次出现同类缺口：HTTPS 兑换返回 303 但没有签发 Cookie 时，`c2.plaintext-no-consume` 仍判 PASS，随后提前 return，`c2.nonloop-guards` 与 `c2.nonloop-risk` 两项从报告里无声消失；HSTS 校验包在 `err == nil && Status == 200` 里，请求失败就跳过校验并判 PASS。`27e8d5c` 改为失败判 FAIL、没有执行的检查显式登记为 SKIP 并附原因。
- 证据：2026-12-11 PR #64（`6f71428` → `1ee14f6`，check71 cleanup 未计入存活外壳）；2026-12-12 PR #65（`c7d6c87` → `ed2aad9`，CI 运行 `48917712599` 的 ubuntu 任务抓到残留 `mock-daemon`；→ `683e7f5`，7.2-3 空地址假通过，Agy 审核 #1 / #2 阻塞项）、PR #66（`fb25107` → `3111cbd` / `3ee4e11`，docker-matrix 吞退出码与 macOS 内存口径混入 WebKit，两份 Agy 审核均为 CHANGES_REQUESTED）；2026-12-19 PR #133（`272d5d4` → `27e8d5c`）；2026-12-20 PR #147（`440ca96` → `af2736a`：P8 用无路径分段边界的字符串前缀判断“解释器来自内置 Python”，`/a/python-other` 会被当成 `/a/python` 的子目录而假通过；`af2736a` 对不存在的路径仍处理不当，由 `4afe4c6` 再修）。
- Seen 4× (2026-12-11, 2026-12-12, 2026-12-19, 2026-12-20). 已在 [docs/code-standards.md](docs/code-standards.md) 第二节新增“探针与检查程序判 PASS 前必须证明测过”一行。

**每次合入后必须核对 `main` 的 push CI 直到全部结束：真实 FAIL 当天建 Issue 并写明用例与运行编号；被取消或未获得 runner 的任务必须重跑到有结果，不得当作通过。打发布 tag 前，目标提交的全部 CI 必须已经跑绿。**
- 原因与场景：“主干红测即刻止血”是初始基线，但 PR 合入后没有人回看 push CI，失败只留在 Actions 页面。`89e7b4f..45dedb3` 区间内 `main` 的 push CI 失败 22 次。其中 6 次是真实用例失败：2 次分别到 7 天后和 2 天后才建 Issue（#164、#168），其余 4 次按测试名检索不到 Issue，也没有找到以它们为目标的修复提交。另外 16 次是 macOS 任务约 15 分钟后被取消、没有执行失败步骤，且均停留在第 1 次尝试，没有重跑。`ef72383` 的 body 还记录了 `TestShutdownCLIEndToEnd` 本地失败、“单独重跑通过”，没有关联 Issue，而同一用例当天也在 `main` 上失败。所审 HEAD `45dedb3` 自身的 Python CI 即属被取消；tag `v0.1.0-alpha.2` 在 2026-12-22 19:43 (+0800) 推到该提交时，Go CI 与 Python CI 都还没有结束。
- 证据：2026-12-15 `937fe3b`（运行 `49463589564`，`TestEnsureRelaunchesAfterStaleState`，2026-12-22 才建 Issue #164）；2026-12-18 `d432475`（运行 `50290100988`，`TestJobConfiguration`，未见 Issue）；2026-12-19 `d894110`（运行 `50434111150`，`TestRemoteE2EShutdownClosesRemoteStreams`，未见 Issue）、`e93097f`（运行 `50440268912`，`TestDaemonGatewayPairHaltResumeAndOrderlyShutdown`，未见 Issue）；2026-12-20 `195f958`（运行 `50549202625`，`TestDownloadCancelMidBodyDeletesTempFile`，2026-12-22 才建 Issue #168）；2026-12-22 `0454a4d`（运行 `51010954132`，`TestShutdownCLIEndToEnd`，未见 Issue）、`45dedb3`（运行 `51046260925` 被取消，发布运行 `51048816709`）。
- Seen 5× (2026-12-15, 2026-12-18, 2026-12-19, 2026-12-20, 2026-12-22). 已在 [docs/code-standards.md](docs/code-standards.md) 第二节“主干上的红测是立刻要修的 Bug”一行补充合入后的核对动作，并在“发布门槛”写明打 tag 的先后顺序。
- 现行做法（#187）：经 PR 合并、且能证明 PR 已在相同代码上通过全部必需检查的提交，`main` 上只由 `main.yml` 运行 macOS ARM 检查与缓存更新。合入后照上面的要求核对这次 `main.yml` 运行；打 tag 前另外手动触发 `main.yml` 跑全部检查，精简运行的绿色不能作为发布依据。

---

## 已固化为机械守卫（Promoted to Guard Tests）

以下规则已由 [scripts/check-repo-guards.mjs](scripts/check-repo-guards.mjs) 与 [scripts/check-commit-messages.mjs](scripts/check-commit-messages.mjs) 机械强制执行（CI 与本地必跑）：

- 必需治理文档（`CLAUDE.md`、`AGENTS.md`、`LESSONS.md`、`docs/code-standards.md`、`docs/subsystems/README.md`、`docs/contributors.md`、`docs/agent-operations.md`、`.github/pull_request_template.md`）不得缺失；
- `CLAUDE.md` 必须同时注入 `@AGENTS.md` 与 `@LESSONS.md`；
- `LESSONS.md` 必须维护有效的 `<!-- reviewed-through: ... -->` 审计水位线标记；
- 治理与设计文档中的相对 Markdown 链接不得断链；
- `docs/subsystems/` 下的每份子系统设计文档必须在 `docs/subsystems/README.md` 登记索引；
- 会在 push 到 `main` 时运行的 CI 工作流（含它们经 `uses: ./.github/workflows/*.yml` 直接或间接调用的工作流），`cancel-in-progress` 只能是 `false` 或引用 ref / 事件类型的条件表达式，保证主干上的运行不会被后续推送取消；
- PR 中每个非合并提交的 subject 必须是 `<area>: <行为变化>`（描述部分用中文书写，至少含一个汉字），body 必须包含 `Not run` / `Not tried` / `Not covered` 披露行；
- PR 标题须满足与 subject 相同的格式与中文要求（[.github/workflows/pr-title.yml](.github/workflows/pr-title.yml)，标题被编辑时重跑）。
