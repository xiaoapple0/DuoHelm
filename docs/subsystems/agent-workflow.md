# Agent 自动化开发与守卫体系（Agent Workflow & Repository Guards）

本参考文档描述 DuoHelm 的 Agent 自动化开发治理框架、四级记忆演进闭环与仓库级机械守卫子系统的当前实现契约。

## 职责与边界

- **负责**：
  - 为所有 Coding Agent 提供统一的上下文入口与强制行为边界；
  - 维护“夜间复盘审计 → 教训沉淀 → 规范晋升 → 机械守卫”的自适应工程演进闭环；
  - 提供社区 PR 与公开 Issue（正文及评论）的作者信任边界、静态危害熔断规则与人类在环（Human-on-the-loop）声誉治理框架；
  - 通过零依赖自动化守卫脚本与 CI 工作流，把关键治理不变量固化为必过检查；
  - 提供多 Agent 并发所需的本地 Worktree 隔离与全量测试互斥锁辅助脚本。
- **不负责**：
  - 具体业务代码的技术栈构建、语言级测试框架与部署流水线（随后续子系统引入时按 [代码与验证规范](../code-standards.md) 扩展）；
  - 自动拉黑贡献者或绕过人类 Maintainer 执行高风险权限操作。

## 单一真相源（Source of Truth）

| 领域 | 真相源路径 |
| --- | --- |
| Agent 统一上下文注入入口 | [CLAUDE.md](../../CLAUDE.md) |
| Agent 路由索引与核心硬纪律 | [AGENTS.md](../../AGENTS.md) |
| 夜间复盘教训库与晋升台账 | [LESSONS.md](../../LESSONS.md) |
| 代码、测试、提交与合入规范 | [docs/code-standards.md](../code-standards.md) |
| 子系统架构契约总索引 | [docs/subsystems/README.md](README.md) |
| 社区 PR / 外部 Issue 代码安全熔断与贡献者治理 | [docs/contributors.md](../contributors.md) |
| Agent 运维、公开 Issue 信任边界与并发协作 SOP | [docs/agent-operations.md](../agent-operations.md) |
| 仓库级机械守卫实现与自测（含工具链版本同步：Go / buf / golangci-lint / task / uv / Python 固定包与 `uv.lock`） | [scripts/check-repo-guards.mjs](../../scripts/check-repo-guards.mjs)、[scripts/check-repo-guards.test.mjs](../../scripts/check-repo-guards.test.mjs) |
| Go（含 `protoc-gen-go-grpc` 与 `protoc-gen-connect-go` 产物）与 Python 契约统一生成入口及自测 | [scripts/generate-proto.mjs](../../scripts/generate-proto.mjs)、[scripts/generate-proto.test.mjs](../../scripts/generate-proto.test.mjs)、[scripts/check-generated.mjs](../../scripts/check-generated.mjs) |
| Go / Python / 桌面外壳（`desktop/` 独立模块）三平台与 lint CI | [.github/workflows/go.yml](../../.github/workflows/go.yml)、[.github/workflows/python.yml](../../.github/workflows/python.yml)、[.github/workflows/desktop.yml](../../.github/workflows/desktop.yml)、[Taskfile.yml](../../Taskfile.yml) |
| 提交信息审计账本守卫 | [scripts/check-commit-messages.mjs](../../scripts/check-commit-messages.mjs)、[scripts/check-commit-messages.test.mjs](../../scripts/check-commit-messages.test.mjs) |
| 受影响测试的选取规则及自测 | [scripts/test-affected.mjs](../../scripts/test-affected.mjs)、[scripts/test-affected.test.mjs](../../scripts/test-affected.test.mjs) |
| 助手脚本行为测试 | [scripts/helper-scripts.test.mjs](../../scripts/helper-scripts.test.mjs) |
| 多 Agent Worktree 与测试锁脚本 | [scripts/new-worktree.sh](../../scripts/new-worktree.sh)、[scripts/new-worktree.ps1](../../scripts/new-worktree.ps1)、[scripts/with-suite-lock.sh](../../scripts/with-suite-lock.sh)、[scripts/with-suite-lock.ps1](../../scripts/with-suite-lock.ps1) |
| GitHub 协作模板与守卫 CI | [.github/pull_request_template.md](../../.github/pull_request_template.md)、[.github/workflows/ci.yml](../../.github/workflows/ci.yml)、[.github/workflows/pr-title.yml](../../.github/workflows/pr-title.yml) |
| `main` 的 CI 入口、PR 结果复用判定与缓存更新 | [.github/workflows/main.yml](../../.github/workflows/main.yml)、[scripts/main-ci-scope.mjs](../../scripts/main-ci-scope.mjs)、[scripts/main-ci-scope.test.mjs](../../scripts/main-ci-scope.test.mjs) |
| 夜间复盘审计自动化 | [.github/workflows/nightly-audit.yml](../../.github/workflows/nightly-audit.yml)、[scripts/nightly-audit.mjs](../../scripts/nightly-audit.mjs)、[scripts/nightly-audit.test.mjs](../../scripts/nightly-audit.test.mjs) |

## 主运行时路径

1. **Agent 会话启动路径**：Coding Agent 加载 `CLAUDE.md` → 注入 `AGENTS.md` 与 `LESSONS.md` → 按任务定位 `docs/subsystems/` 与 `docs/code-standards.md`。
2. **本地隔离开发路径**：执行 `scripts/new-worktree.sh` / `.ps1` 创建独立 worktree → 完成实现与手破复现测试 → 执行 `node scripts/check-repo-guards.mjs`、`node scripts/check-commit-messages.mjs origin/main..HEAD`、格式与静态检查，以及 `task test:affected`（范围由 [scripts/test-affected.mjs](../../scripts/test-affected.mjs) 按改动计算；全量由 PR CI 运行，确需在本地跑全量时在最外层经 `scripts/with-suite-lock.*` 加一次锁，严禁嵌套） → 核对 `git show --stat HEAD` 并写入含验证账本的 commit body。
3. **CI 守卫路径**：提交 PR 时触发 `.github/workflows/ci.yml`（`main` 上由 `main.yml` 在全部模式下调用，见下文“main 上的 CI”） → 在 ubuntu-latest 与 windows-latest 上运行 `check-repo-guards.mjs`、全部 `scripts/*.test.mjs`（含 bash / PowerShell 助手脚本行为测试；CI 设置 `DUOHELM_REQUIRE_SHELLS=bash,powershell`，缺少任一 shell 即失败而不是跳过）与逐个文件的 `bash -n`；PR 另运行 `check-commit-messages.mjs <base>..<head>`，只检查本 PR 引入的提交（subject 的 `<area>: ` 之后必须含中文）；`.github/workflows/pr-title.yml` 在 PR 创建、同步、重开与**标题被编辑**时运行 `check-commit-messages.mjs --pr-title "$PR_TITLE"`，对标题施加同一规则（标题只经环境变量传入，不插值进命令行）。夜间复盘自动生成的提交与 PR 标题同样是中文模板（`scripts/nightly-audit.mjs`），且生成的提交信息在推送前会过同一守卫。`main` 上每个提交单独成并发组且 `cancel-in-progress` 求值为 false，主干上的运行不会被后续推送取消；PR 按分支成组，新 push 取消旧运行。
4. **夜间复盘路径**：`.github/workflows/nightly-audit.yml` 在 `main` 上定时触发 → `scripts/nightly-audit.mjs gate` 校验水位线（可解析、是 `main` HEAD 的祖先）并判断是否有新提交、是否只需补开 PR → Claude 审查区间提交并更新 `LESSONS.md` / `docs/code-standards.md`，写出审计摘要 → `package` 拒绝越界修改与缺失摘要 → 不运行 Claude 的 publish job 复核补丁、推进水位线、运行守卫，推送按区间命名的分支并开复盘 PR → Maintainer 审查合入。未配置 `ANTHROPIC_API_KEY` 时整条路径空转成功。

## main 上的 CI（main.yml）

`main` 的规则集要求 PR 合并前更新到最新 `main`，所以经 PR 合并的提交与 PR 最后测过的代码相同。`main.yml` 是 `main` 推送与手动触发的唯一入口，有两种模式：

- **精简模式**（`reuse` job 的输出 `verified` 严格等于 `'true'`）：`go.yml`、`desktop.yml`、`python.yml` 带 `macos_arm64_only: true` 调用，只跑 PR 没覆盖的 macOS ARM `Go test`、`Go race`、桌面与 Python；`ci.yml`、`Go lint and buf` 与汇总检查 `Go build and test` 不运行（汇总检查必须跳过，否则没跑的 Windows 会显示为通过）；另跑七个 `Cache only:` job。没跑的检查由 Job Summary 逐项列出。
- **全部模式**（其他任何情况，含 `reuse` 失败或输出为空）：四个工作流跑全部检查，不跑缓存 job。手动触发必定是全部模式。

`scripts/main-ci-scope.mjs` 判定 `verified`，以下全部成立才为真：事件是推送到 `main`；恰好一个已合并、目标是本仓库 `main`、`merge_commit_sha` 等于本次提交的 PR；本次提交与 PR head 的 git tree 相同；推送前的 `main` 是 PR head 的祖先；head 上 `pull_request` 事件的 `ci` / `go` / `desktop` / `python` 运行每一次都成功（`pr-title` 只看最新一次）；14 项必需检查逐个存在且结论为 `success`。查不到 PR 或请求失败时共试 4 次、间隔 15 秒；接口异常、字段缺失、列表不全一律 `verified=false` 并以 0 退出。必需检查清单是脚本里的常量，增删或改名检查时要同步更新（测试与工作流文件核对，规则集本身不在仓库里，无法自动核对）。已知局限：API 不提供 PR 运行当时的目标分支。

**缓存更新**：PR 只能读自己和 `main` 的缓存，缓存按键先存先得、命中后不再保存。精简模式下 Linux / Windows 检查不在 `main` 上运行，由 `Cache only:` job 写入 `setup-go` 与 golangci-lint 的缓存（macOS 缓存仍由照常运行的 ARM 检查写入）。`setup-go` 未命中时才执行填充命令，内容必须覆盖来源 job 用到的每一种编译产物：普通与 `-race`、`CGO_ENABLED` 不同取值互不通用；`go run` 调用的工具各有自己的下载与编译产物，其中 `go.yml` 的 `lint` 用到的三个 protoc 生成插件只有 `$TASK generate:check` 会编译。**改动来源 job 的编译、测试或 `$TASK` 步骤时要同步改 `main.yml`**；`main-ci-scope.test.mjs` 按平台核对工作流里写出的命令。测试在运行时自行构建的程序（目前是端到端测试里 `CGO_ENABLED=0` 构建的 `duohelm` 与 `duohelm-gateway`）在工作流里看不到，新增时要人工补进填充命令和测试清单。缓存 job 不运行测试用例，所以 PR 不再能复用 `main` 留下的 Go 测试结果缓存；只改 `proto/buf.gen.yaml` 或 `Taskfile.yml` 里的工具版本不会改变缓存键，新版本要等键变化后才进缓存。

## 状态转换（规则演进生命周期）

```text
返工/缺陷发现（Nightly Audit / PR 审查）
  -> 记录到 LESSONS.md（活跃教训，Seen 1×）
  -> 在 3 个不同日期再次出现（Seen 3×）
  -> 晋升写入 docs/code-standards.md（移入 LESSONS.md 已晋升区）
  -> 若规则仍易被漏掉且可机械判定
  -> 固化为 scripts/check-repo-guards.mjs 或语言级 Guard Test（移入已固化区）
```

## 重要约束

- **零外部依赖**：仓库级守卫脚本仅使用 Node.js 内置模块（`node:fs`、`node:path`、`node:test`、`node:assert`），避免引入脆弱的前端/脚本依赖链。
- **失败闭环（Fail-Closed）**：守卫脚本遇到缺失必需文档、损坏链接、未登记子系统文档、`LESSONS.md` 缺少审计水位线、`main` 分支误配 `cancel-in-progress`（含被 `push` 到 `main` 的入口经本地 `uses:` 直接或间接调用的工作流；调用目标不存在或 `uses` 的值不在同一行也算失败；不跟进 `owner/repo/…@ref` 形式的调用），README 工具链表与真源（`go.mod`、`Taskfile.yml`、`sdk/python/pyproject.toml`、`uv.lock`、CI 工作流）不一致或某个真源无法识别（含 `uv` 版本在 `setup-uv` / `pip install` 中缺失、写法未知、未固定到 `Taskfile.yml` 的 `UV_VERSION`（`pip install` 只接受精确的 `uv==<UV_VERSION>`，`uv===`、`uv=`、范围写法与同一行里任何一个不合规的 `uv` 都失败；`setup-uv` 带引号或大小写不同也照常检查；`${{ env.UV_VERSION }}` 必须在同一 job 里有读取 `Taskfile.yml` 并写入 `GITHUB_ENV` 的步骤，别的 job 里的读取步骤不算），以及 `grpcio` 与 `grpcio-tools` 版本不一致，或 Connect 生成器 `protoc-gen-connect-go`（`proto/buf.gen.yaml`）与运行库 `connectrpc.com/connect`（`go.mod`，仅认 v1 模块路径）的版本与 README 表不一致，或二者彼此不等（显式比对，即使两边各自与 README 一致也会报错）；用 `astral.sh/uv/**/install.sh|ps1` 安装脚本装 uv；其他工作流里的 `task@版本` 与 `go.yml` 不同），或 PR 中提交信息缺少 `<area>: ` subject（或其描述不含中文）/ `Not run` 披露、PR 标题不满足同一格式时，必须输出明确错误路径并以非零状态码退出。
- **沙箱与并发安全**：守卫自测在操作系统临时目录创建隔离夹具并清理，不修改工作区文件、不访问网络。测试启动的子进程统一使用 `scripts/test-support.mjs` 构造的环境：清除全部 `GIT_*` / `DUOHELM_*` 变量，`HOME`、`USERPROFILE`、`APPDATA`、`LOCALAPPDATA`、`XDG_*` 与 git 全局/系统配置指向夹具；`scripts/test-isolation.test.mjs` 以指向另一座仓库的 `GIT_DIR` 运行这些测试并断言该仓库不变。`with-suite-lock` 的锁由操作系统持有（Windows 为可继承的独占文件句柄，其他系统为 `flock`；bash 与 PowerShell 两种入口使用同一把锁），被包装的命令及其子进程继承它：持有者全部退出（包括崩溃）即自动释放，只杀包装脚本不会让两套测试重叠；锁文件内容只是诊断信息，超时时打印（细则见 [Agent 运维操作手册](../agent-operations.md) 第二节）。套件锁只由最外层调用方加一次，严禁嵌套：这是软约束，脚本不做嵌套检测，只在第一行等锁输出与超时信息里附带嵌套加锁提示；构建/测试任务（`task test`）不再自带锁，也没有 `test:unlocked`。
- **CLI 入口判断**：`scripts/` 与 `packaging/` 的 CLI 入口统一经 [scripts/lib/direct-run.mjs](../../scripts/lib/direct-run.mjs) 判断是否直接运行，`argv[1]` 与模块路径两侧都解析真实路径，经目录联接或符号链接运行与经真实路径运行行为一致，不会跳过主流程静默退出 0；由 [scripts/direct-run.test.mjs](../../scripts/direct-run.test.mjs) 锁定。夜间复盘只快照 `scripts/`，所以 `scripts/` 的非测试脚本不得 import 该目录之外的文件（`*.test.mjs` 不受此限）。

- **macOS CI 的机器**：`go.yml`、`python.yml`、`desktop.yml` 的 macOS 检查在 PR 上使用 `macos-15-intel`（amd64），避免 `macos-latest`（arm64）容量不足时排队超时被取消；`main.yml` 与手动运行仍使用 `macos-latest`。检查名称始终是 `(macos-latest)`，与 `main` 规则集的必需检查一致。因此只在 arm64 上出现的问题要到合入后的 `main.yml` 运行才能发现，合入后须核对这些结果。
- **Go 检查的汇总作业**：`go.yml` 的 `test`（`Go test`）与 `race`（`Go race`）并行运行，本身不是必需检查；`main` 规则集要求的 `Go build and test (<平台>)` 由 `required` 作业给出，任一平台失败、被取消或被跳过时三个检查都失败；`main.yml` 的精简模式下该作业跳过。新增或拆分 Go 作业时必须加入 `required` 的 `needs` 与结果判断，否则它失败也不会阻止合入。
- **插件端到端夹具与 CI 前置步骤**（M1.8）：`kernel/internal/supervisor/e2e_simecho_test.go` 直接启动 `plugins/sim-echo/.venv` 里的解释器，测试本身离线。因此 `go.yml` 的 `test` 作业（三平台）与 `race` 作业在 `go test` 之前先装固定版本 uv（版本读自 `Taskfile.yml` 的 `UV_VERSION`，由 `check-repo-guards.mjs` 的 uv 版本检查覆盖）并执行 `uv sync --frozen --directory plugins/sim-echo`；本地同理（`task py:sync-plugins`），`.venv` 缺失时这组测试以“请先执行 uv sync”直接失败，不会跳过。`python.yml` 另对 `plugins/sim-echo`、`plugins/baostock` 与 `plugins/eltdx` 运行 `uv lock --check`，并运行 `task py:check-baostock`（在 `plugins/baostock` 自己的环境里导入锁定版本的 baostock，只检查不连接服务器）；各插件的 pytest 用例跑在 `sdk/python` 的环境里，不依赖插件自己的 `.venv`。`plugins/sim-echo/uv.lock` 的 `grpcio` / `protobuf` 目前与 `sdk/python/uv.lock` 同版本，但 `check-repo-guards.mjs` 只核对 `sdk/python` 的锁文件，两份锁文件的版本一致性暂无机械守卫。`plugins/eltdx` 依赖的 eltdx 只许个人使用，CI 只核对它的锁文件、不安装；真实库检查是本地任务 `task py:check-eltdx`。

## 失败与兼容行为

- 当某文档链接指向不存在的相对路径时，`check-repo-guards.mjs` 报告具体文件、行号与目标路径并失败退出；外部 `http(s)://` 链接不在离线守卫中发起网络请求（遵循测试零外网规则）。
- 当 `docs/subsystems/` 下（含任意层级子目录）新增 `.md` 文件却未写入 `docs/subsystems/README.md` 表格时，守卫直接失败并指出漏登记文件相对 `docs/subsystems/` 的路径；登记链接按相对索引页的规范化路径比对（`nested/a.md` 与 `./nested/a.md` 等价），不同目录下的同名文件需各自登记，只有顶层 `README.md` 本身免登记。

## 验证命令

```sh
node scripts/check-repo-guards.mjs
node --test "scripts/*.test.mjs"
node scripts/check-commit-messages.mjs origin/main..HEAD
```
