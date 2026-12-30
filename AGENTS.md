# 编码 Agent 协作指引（Notes for Coding Agents）

本仓库采用 **Agent-Native 自动化开发 + 强工程护栏（Human-on-the-loop）** 协作模式。所有参与开发的 Coding Agent 在改动代码或文档前，必须遵循以下入口索引与硬性纪律。

## 必读文档索引

1. **子系统设计与架构契约**：修改任何已归档子系统前，先阅读 [子系统设计参考](docs/subsystems/README.md) 并核对其中链接的源码实现；准备或审查 PR 时，必须按该页规则同步更新契约文档并说明语义变更。
2. **代码与验证规范**：所有实现、测试、提交与合入均须满足 [代码与验证规范](docs/code-standards.md)。
3. **持续演进教训库**：修改代码前先阅读 [LESSONS.md](LESSONS.md)，避开近期合入工作中暴露过的返工点、验证盲区与回归模式。
4. **外部 PR / Issue 代码安全与贡献者治理**：审查任何社区或外部 PR，或评估公开 Issue 正文/评论中未获人类 Maintainer 明确授权作者附带的补丁、脚本与复现代码前，必须先阅读 [贡献者与 PR 安全规则](docs/contributors.md)，严格执行“先查害、再执行（Look for harm first）”（公开 Issue 正文与评论的作者信任边界无启用条件，详见 [Agent 运维操作手册](docs/agent-operations.md) 第三节）。
5. **自动化运维与并发协作 SOP**：执行多 Agent 并行开发、全量测试互斥锁、读取公开 Issue 与 Issue 认领、夜间复盘审计（Nightly Audit）或防 TOCTOU 合入时，遵循 [Agent 运维操作手册](docs/agent-operations.md)。

## 不可妥协的六条核心纪律

1. **独立 Worktree 隔离**：严禁在主工作目录或其他会话的 checkout 中开发、暂存或清理文件。每次任务使用独立 worktree（可用 `scripts/new-worktree.sh` 或 `scripts/new-worktree.ps1` 创建），提交后必须执行 `git show --stat HEAD` 确认仅包含本次目标文件。
2. **强制手破复现（Red-before-Green）**：任何修复或守卫必须配套自动化测试，且在提交前先回退修复（或反向破坏守卫目标）运行该测试，确认出现对应行为的真实 `FAIL`（编译失败或 `skip` 不算），再恢复代码跑绿。
3. **全路径与同类点（Sibling）排查**：修复一处问题时必须全仓搜索相同模式、分支、报错文案与调用方，一并修复；端到端追踪从输入到状态落盘和副作用的完整路径。
4. **零污染沙箱与离线测试**：测试必须在隔离的临时目录与受控环境变量下运行，不得读写宿主机真实配置或凭证，不得访问外网，且测试启动的任何子进程、定时器或后台任务必须在测试结束前彻底退出。
5. **Commit Body 即审计账本**：验证记录不得只停留在对话记录或临时备注中。每个提交的 body 必须写清根因、同类排查范围、手破复现证据、运行的完整命令与结果，并诚实披露 `Not run` / `Not tried`。提交 subject 与 PR 标题统一为 `<area>: <中文行为描述>`（`<area>` 小写 ASCII、冒号半角），由 `check-commit-messages.mjs` 与 `.github/workflows/pr-title.yml` 机械强制，详见 [代码与验证规范](docs/code-standards.md) 第五节。
6. **把软提示词固化为硬守卫**：当一条规则反复被遗漏时，不要只靠加长提示词，而是将其下沉为本地与 CI 必跑的机械守卫测试（Guard Tests）。

## 启用条件（Activation conditions）

部分章节针对多人协作、外部贡献或发布阶段，在仓库达到相应规模前无需执行。这些章节开头以 **启用条件：…** 标注：条件满足前 Agent 可跳过该节；无法判断条件是否满足时，按已启用处理。未标注启用条件的规则始终有效。

## 本地必跑守卫检查

提交或推送前，本地只运行守卫、静态检查与**受本次改动影响的测试**；全量测试与跨平台构建由 PR CI 运行，**CI 未全绿不得合入**：

```sh
node scripts/check-repo-guards.mjs
node scripts/check-commit-messages.mjs origin/main..HEAD
task fmt:check
task vet
task lint
task test:affected
```

以上命令需要 Node.js ≥ 22、Git ≥ 2.31（详见 [README.md](README.md)）。只改 `docs/` 下或仓库根目录的 Markdown 时，前两条即可；其他目录的 Markdown（如迁移登记、探针 README）有测试会读，仍要运行 `task test:affected`。`task` 没有安装时的调用方式、各任务的含义与全部工具版本见 [README.md](README.md) 的“环境要求与工具链”。

- **`task test:affected` 的范围由脚本计算，不靠 Agent 自己判断**（[scripts/test-affected.mjs](scripts/test-affected.mjs)）：相对 `origin/main` 合并基点的全部改动（含未提交文件）所在的 Go 包 + 直接导入它们的包 + 全仓扫描守卫（`archtest`、`netguard`），以及 `scripts/`、`packaging/`、`web/`、`proto/`、Python、`desktop/` 各自对应的检查；经子进程或读文件产生的依赖登记在脚本的 `HIDDEN_GO` 与 `SCRIPT_READS` 里。认不出归属的文件会改跑根模块全部 Go 测试、`desktop/internal` 测试与全部脚本测试（不含 Python 与前端）。`desktop/` 的主程序（`desktop/cmd`）只由 PR CI 测试；探针（`probes/`）自身的测试也不在 PR CI 里，改动后要在探针目录手动运行。先看范围可加 `-- --dry-run`。
- **不在本地重复跑全量**：`task test`、`node --test "scripts/*.test.mjs"`、`task py:test` 等全量命令仍可手动运行（例如排查只在全量下出现的问题），但不是提交前的必需步骤。提交 body 如实写明跑了哪些命令，并写 `Not run: 全量测试，由 PR CI 运行`；不需要等 CI 结束再推送，也不需要事后改写提交。
- **CI 失败要在同一个 PR 里修好**：从失败日志定位根因，本地用定向测试复现并修复后再推送。同一类漏测反复出现时，扩大 `test-affected.mjs` 的选取规则，不要退回人工判断。
- `lint` 必须留在本地：CI 只在 Linux 上对根模块运行它，看不到 Windows 与 macOS 专用文件；改到这类文件时按 [代码与验证规范](docs/code-standards.md) 第三节用对应的 `GOOS` 再跑一次。
- 选中的包包含 sim-echo 端到端测试（直接启动 `plugins/sim-echo/.venv`，测试本身离线）时，新 worktree 里须先运行 `task py:sync-plugins`（即 `uv sync --frozen --directory plugins/sim-echo`），否则这组测试会失败而不是跳过；插件、`sdk/python` 或 `gen/python` 的依赖声明、`uv.lock` 有改动时也要重新运行，否则测到的仍是旧版本的依赖。
- `task test` 本身不加套件锁（直接运行 `go test ./...`）；本地多会话并行跑全量时，在最外层经 `scripts/with-suite-lock.sh` / `.ps1` 运行（如 `bash scripts/with-suite-lock.sh -- task test`，PowerShell 用 `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/with-suite-lock.ps1 -- task test`），套件锁只在最外层加一次，严禁嵌套（嵌套会等到超时）。`task test:affected` 同样不加锁，范围小，通常不需要加锁。
- 改动 `proto/` 或 `gen/` 时，`task test:affected` 已包含 `buf:lint`、`buf:breaking` 与 `generate:check`；其中 `generate:check` 要求 `gen/` 没有未提交的改动，所以要在提交后、推送前运行；`gen/go/` 与 `gen/python/` 是纯生成目录，只能经 `task generate`（`scripts/generate-proto.mjs`）更新，禁止手工修改。
- Python 命令经 `uv run --frozen` 运行，需要 Taskfile 固定版本的 `uv`；`task generate` 与 `task generate:check` 也依赖它（先 `uv sync --frozen --directory sdk/python`，详见 README）。
- 在 Linux 或 macOS 上，涉及并发、协程或定时器的改动在推送前另跑 `CGO_ENABLED=1 go test -race ./...`；CI 在这两个平台上运行它，Windows 暂不运行。
- Go / Python 栈的命令与 Node 守卫是三个彼此独立的入口，不要互相替代。
