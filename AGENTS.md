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

在提交或推送前，至少运行仓库级机械守卫、全部守卫与助手脚本测试，并检查本分支提交信息（随项目技术栈扩展，需一并运行对应语言的全量测试与静态检查）：

```sh
node scripts/check-repo-guards.mjs
node --test "scripts/*.test.mjs"
node scripts/check-commit-messages.mjs origin/main..HEAD
```

以上命令需要 Node.js ≥ 22、Git ≥ 2.31（详见 [README.md](README.md)）。

仓库已有 Go 代码、`buf` 契约与 Python（`sdk/python/`）代码，Go 与 Python 栈的检查同样必跑，不得只跑自己改到的包。命令经 `Taskfile.yml` 的任务入口运行（`task` 没有安装时的调用方式、各任务的含义与全部工具版本见 [README.md](README.md) 的“环境要求与工具链”）：

```sh
task fmt:check
task vet
task lint
task test
task buf:lint
task generate:check
task py:lint
task py:typecheck
task py:test
task web:test
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
```

- `task test` 本身不加套件锁（直接运行 `go test ./...`）；本地多会话并行跑全量时，在最外层经 `scripts/with-suite-lock.sh` / `.ps1` 运行（如 `bash scripts/with-suite-lock.sh -- task test`，PowerShell 用 `powershell -NoProfile -ExecutionPolicy Bypass -File scripts/with-suite-lock.ps1 -- task test`），套件锁只在最外层加一次，严禁嵌套（嵌套会等到超时）。它包含 sim-echo 端到端测试（直接启动 `plugins/sim-echo/.venv`，测试本身离线），新 worktree 里须先运行 `task py:sync-plugins`（即 `uv sync --frozen --directory plugins/sim-echo`），否则这组测试会失败而不是跳过。
- 改动 `proto/` 或 `gen/` 时另跑 `task buf:breaking`（默认对比 `origin/main`）；`gen/go/` 与 `gen/python/` 是纯生成目录，只能经 `task generate`（`scripts/generate-proto.mjs`）更新，禁止手工修改。
- Python 命令经 `uv run --frozen` 运行，需要 Taskfile 固定版本的 `uv`；`task generate` 与 `task generate:check` 也依赖它（先 `uv sync --frozen --directory sdk/python`，详见 README）。
- 在 Linux 或 macOS 上，涉及并发、协程或定时器的改动在推送前另跑 `CGO_ENABLED=1 go test -race ./...`；CI 在这两个平台上运行它，Windows 暂不运行。
- Go / Python 栈的命令与 Node 守卫是三个彼此独立的入口，不要互相替代。
