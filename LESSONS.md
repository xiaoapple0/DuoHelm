<!-- reviewed-through: 6ce526b2f544ab15635da28442a47fd38afcd761 (2026-12-04 09:33 +0800) -->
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

### 返工与同类点排查

**对会发布或移动状态的 CI/工具特性，首次合入前一次性枚举失败模式（残缺产物、陈旧/同名伪造输入、中途崩溃、重试恢复），不要逐个报错逐个修。**
- 原因与场景：夜间审计工作流在约 3 小时内连续 8 次返工（先加 key 与 token，再改跳过条件，再拆读写权限，再防补丁改水位线，再改"只在完整审计后推进水位线"，再改"只恢复已验证的单个结果提交、缺补丁不算无发现、忽略同名 fork PR"）。每次修复只堵住上一轮暴露的路径；bce66c2 修复的三个路径（只检查 tip~1..tip、缺 changes.patch 当作无发现、fork 同名分支误判）在第一版就已存在。套锁脚本同理：78ebdef、a2324b2、d0b9528 逐个修补，随后 6dc86da 因“按 PID 猜测所有权”的设计缺陷整体重写。合入前应把“输入缺失=unknown”“同类入口（bash / PowerShell）”“崩溃后状态”列成清单逐项覆盖。
- 证据：02d5e74、b21610b、2248f82、076da16、c0545d0、7fdcd65、bce66c2、be96806（2026-12-03 20:49–23:45 +0800）；78ebdef、a2324b2、d0b9528、6dc86da、4cb17e1、6c9a775（同日 20:35–2026-12-04 00:09）；并发守卫 65cc5cc→4e136ea（先放过反向条件表达式）。
- Seen 1× (2026-12-04).

### 验证盲区

**跨 shell / 跨平台的脚本，每个入口都要在其真实运行环境下被测试覆盖；测试自身必须能因目标缺陷而失败，并且失败时也必须能干净退出。**
- 原因与场景：bash 版套锁已正确回退，PowerShell 5.1 版却因 `2>$null` + `$ErrorActionPreference='Stop'` 抛错，并且数组被语句输出展开、`$LASTEXITCODE` 泄漏，同类问题分两次提交才补全（a2324b2、d0b9528）。测试方面：slug 拒绝测试只断言 `status != 0`，在 bash 无法启动时也为绿（b6f4e53，手破复现显示旧测试 false green）；隔离测试依赖 spec reporter 的样式，本地绿、CI 的 ubuntu 与 windows 均红（e15ddf3，CI run 47138043814）；清理钩子按注册顺序执行，断言失败后遗留持锁进程使整个 node --test 挂起（aa7066e）。
- 证据：a2324b2、d0b9528、b6f4e53、e15ddf3、aa7066e（2026-12-03 21:01–2026-12-04 00:09 +0800）。
- Seen 1× (2026-12-04).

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

---

## 已固化为机械守卫（Promoted to Guard Tests）

以下规则已由 [scripts/check-repo-guards.mjs](scripts/check-repo-guards.mjs) 与 [scripts/check-commit-messages.mjs](scripts/check-commit-messages.mjs) 机械强制执行（CI 与本地必跑）：

- 必需治理文档（`CLAUDE.md`、`AGENTS.md`、`LESSONS.md`、`docs/code-standards.md`、`docs/subsystems/README.md`、`docs/contributors.md`、`docs/agent-operations.md`、`.github/pull_request_template.md`）不得缺失；
- `CLAUDE.md` 必须同时注入 `@AGENTS.md` 与 `@LESSONS.md`；
- `LESSONS.md` 必须维护有效的 `<!-- reviewed-through: ... -->` 审计水位线标记；
- 治理与设计文档中的相对 Markdown 链接不得断链；
- `docs/subsystems/` 下的每份子系统设计文档必须在 `docs/subsystems/README.md` 登记索引；
- 会在 push 到 `main` 时运行的 CI 工作流，`cancel-in-progress` 只能是 `false` 或引用 ref / 事件类型的条件表达式，确保主干能产出完整绿构建作为发布锚点；
- PR 中每个非合并提交的 subject 必须是 `<area>: <行为变化>`，body 必须包含 `Not run` / `Not tried` / `Not covered` 披露行。
