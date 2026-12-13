# p9-cli-tui

探针 P9（[Issue #63](https://github.com/xiaoapple0/duohelm/issues/63) 的 M3.6）：内核 + CLI + TUI 这**一个纯 Go 二进制**（`CGO_ENABLED=0`），能否在**没有任何图形库的 Linux** 上，经 **SSH 会话**完成安装（复制二进制）、启动内核、状态查看、插件查看、急停与解除；TUI 能否在 SSH 分配的伪终端里正常渲染与操作。结论用来决定 [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 里“客户端形态：CLI 与 TUI”一行能否从“暂定，待 P9 验证”转为“已定”。

本探针与探针 PR 自身不修改该决策行：实测结论经 Maintainer 确认后，由 M3.7 回写（2026-12-13 已回写，见“实测结论”）。探针是手动运行的一次性程序：不进入默认 CI 与发布物，不访问外网（容器内除 `apt` 安装外只用回环），不使用任何凭证，数据目录、日志与 tmux 套接字都放在临时工作目录里。

## 目录结构

```text
main.go       入口：参数校验（非法输入退出码 2）、阶段编排、结果表与 Markdown 摘要
phases.go     阶段一（cli）与阶段二（tui）的编排：环境检查、daemon 拉起、实测数值、各 TERM 的场景
cliflow.go    CLI 全流程的判定（16 项）与 --json 文档的严格解析、jq 过滤式
tui.go        TUI 端到端场景：窗格抽象 pane、ssh -tt 登录 → 渲染 → H → R、y → q → 终端恢复（7 步）
tmux.go       pane 的 tmux 实现：独立 tmux 服务器（-L）、强制 UTF-8、send-keys / capture-pane
daemon.go     拉起与停止 duohelm daemon、/proc 里的 RSS 与共享库映射
static.go     debug/elf 静态链接核对、debug/buildinfo、Debian 图形库包名与图形环境变量
exec.go       外部命令执行（超时、退出码）、整行匹配、红底转义识别等小工具
result.go     结果表（PASS / FAIL / INFO / WARN / SKIP）与 Markdown 输出
*_test.go     单元测试：假内核、假窗格、手工构造的 ELF；e2e_test.go 是需要 P9_DUOHELM_BIN 的真实二进制用例
```

探针是独立模块 `github.com/xiaoapple0/duohelm/probes/p9-cli-tui`：只用标准库，不 import 根模块、不进 `go.work`，`kernel/archtest` 的规则 R4 / R5 机械检查这一点。工作流见 [probe-p9.yml](../../.github/workflows/probe-p9.yml)（仅 `workflow_dispatch`）。

## 运行方法

**驱动程序在容器（或任意 Linux 机器）内直接运行**：它自己调用 `duohelm`、`ssh localhost` 与 `tmux`。工作流只负责构建、准备容器与拷贝，所以在任意 Linux 本机上不经 Docker 也能复现。

### 方式一：手动触发工作流（推荐，三个运行位置里最接近“干净的无桌面机器”）

工作流文件合入默认分支后，在 GitHub 的 Actions 页选择 “Probe P9 (manual)” → Run workflow（命令行：`gh workflow run probe-p9.yml`）。它在 `ubuntu-latest` 上依次：

1. `CGO_ENABLED=0 go build ./kernel/cmd/duohelm`，在宿主机上记录大小并用 `file` / `ldd` 先留一份静态链接证据；探针自己的 `gofmt` / `go vet` / `go test` / `go test -race` / 固定版本 `golangci-lint`（`go test` 带 `P9_DUOHELM_BIN`，会用真实二进制跑一遍 CLI 全流程）；
2. 启动最小容器 `debian:12-slim`（不装任何 X11 / Wayland / GTK / WebKit 包），建普通用户 `probe`，把 `duohelm` 与以 `CGO_ENABLED=0` 编译的探针驱动拷进去，只额外装 `jq`；
3. **阶段一**（`p9 -phase cli -strict`）：以 `probe` 身份运行（见下“检查项”）；
4. 在同一容器里装 `openssh-server`、`openssh-client`、`tmux`（`--no-install-recommends`），启动 `sshd`，为 `probe` 生成一次性密钥并配置 `localhost` 免密登录；
5. **阶段二**（`p9 -phase tui -strict -terms xterm-256color,vt100,dumb -require-terms xterm-256color`）。

结果表与实测数值写进 Job Summary 与日志；镜像摘要、`duohelm` 大小等也记在 Summary 里。

### 方式二：任意 Linux 机器上手动运行

前置条件：Go 1.26.0；普通用户（以 root 运行时 `env.user` 为 FAIL）；阶段二还需要 `tmux`、`ssh`、本机 `sshd` 与**该用户到 `localhost` 的免密登录**（探针不会改你的 `~/.ssh`：`ssh -o BatchMode=yes localhost true` 必须已经能成功）；阶段一的完整判定还需要 `jq` 与 `dpkg-query`（非 Debian 系没有 `dpkg-query` 时“没有图形库包”一项是 SKIP，加 `-strict` 则是 FAIL）。

```sh
# 在仓库根目录构建被测二进制
CGO_ENABLED=0 go build -trimpath -o /tmp/duohelm ./kernel/cmd/duohelm

# 在 probes/p9-cli-tui/ 下构建并运行探针驱动
cd probes/p9-cli-tui
go test ./...                                   # 离线单元测试（假内核 + 假窗格 + 手工 ELF）
P9_DUOHELM_BIN=/tmp/duohelm go test ./...       # 另跑真实二进制的 CLI 全流程用例
CGO_ENABLED=0 go build -o /tmp/p9 .
/tmp/p9 -duohelm /tmp/duohelm -phase cli -strict
/tmp/p9 -duohelm /tmp/duohelm -phase tui -strict      # 需要上面的 tmux / ssh 前置条件
```

要在没有 Docker 的机器上得到与工作流相同的“最小环境”，用 `debootstrap` 或 `systemd-nspawn` 建一个 Debian 12 最小系统即可；探针本身只检查环境，不修改它。

### 参数

| 参数 | 默认 | 含义 |
|---|---|---|
| `-duohelm` | 必填 | 被测 `duohelm` 二进制路径 |
| `-phase` | `all` | `cli`、`tui` 或 `all` |
| `-strict` | 关 | 要求的外部工具（`dpkg-query`、`jq`、`tmux`、`ssh`）缺失记 FAIL 而不是 SKIP |
| `-terms` | `xterm-256color,vt100,dumb` | 阶段二依次测试的 `TERM` |
| `-require-terms` | `xterm-256color` | 失败会让探针失败的 `TERM`；其余 `TERM` 的失败只记 WARN |
| `-ssh-host` | `localhost` | 阶段二登录的主机 |
| `-work-dir` | 临时目录 | 给定时保留（含 `cli/daemon.log`、`tui/daemon.log`） |
| `-summary` | 无 | 把 Markdown 结果追加写到该文件 |
| `-timeout` | `15m` | 整次运行的总时限 |

退出码：`0` 全部通过（可有 INFO / WARN / SKIP）；`1` 至少一项 FAIL；`2` 参数错误（此时不运行任何检查、stdout 为空）。非 Linux 上直接以 `2` 拒绝。

### 检查项

判定：`PASS` 通过；`FAIL` 不通过；`INFO` 只记录数据；`WARN` 非必需 `TERM` 下观察到的偏差（如实记录，不影响退出码）；`SKIP` 没有运行（缺工具，或同一场景里前面的步骤已失败）。

**阶段一（cli）**

| ID | 检查 |
|---|---|
| `env.user` / `env.no-display` / `env.no-graphics-pkgs` | 非 root；没有 `DISPLAY` / `WAYLAND_DISPLAY`；`dpkg-query` 列出的包里没有 X11 / Wayland / GTK / Qt / WebKit / Cairo / Pango / Mesa / DRM / SDL 等图形栈的包 |
| `bin.static` / `bin.cgo` | `debug/elf`：无 `PT_INTERP`、无 `DT_NEEDED`；`debug/buildinfo`：`CGO_ENABLED=0` |
| `cli.daemon-up` | 普通用户启动 `duohelm daemon --plugins-dir <空目录>`，`status` 可用 |
| `daemon.no-so` | `/proc/<pid>/maps` 里没有任何 `.so` 映射 |
| `cli.version` … `cli.exit-2`（16 项） | `--version`；`status`；`plugin list`；`status --json`；`plugin list --json`；`halt --reason`；急停后 `status`（人类输出与 `--json`）；`resume` 无 `--yes`（非终端，必须退出码 2 且仍急停）；`resume --yes`；解除后 `status`；`audit verify`（人类输出与 `--json`）；`audit tail --json` 含 `kernel.halt` 与 `kernel.resume`；无内核的数据目录退出码 3；未知标志退出码 2 |
| `cli.jq` | 上述 `--json` 输出逐份经 `jq -e` 校验（`.halt.halted`、`.valid`、`.records[].action` 等） |
| `cli.daemon-stop` / `cli.after-stop` | `SIGTERM` 后 daemon 有序停机，退出码 0；停机后 `status` 退出码 3 |

**阶段二（tui），每个 `TERM` 一个全新的 tmux 服务器与一次全新的 `ssh -tt` 登录**

| ID（`tui[<TERM>].…`） | 检查 |
|---|---|
| `login` | `ssh -tt` 登录后远端 shell 的 `$SSH_CONNECTION` 非空（本地 shell 不会通过这项） |
| `render` | `LC_ALL=C.UTF-8 TERM=<term> duohelm tui` 的首屏出现标题、`已连接`、`未急停` 与快捷键栏；记录冷启动耗时 |
| `halt` | 按 `H`：状态栏出现 `HALTED 已急停` 且 `未急停` 消失；**同时用 CLI 独立读出内核确实已急停** |
| `highlight` | `capture-pane -p -e` 里是否有红底转义——**只记录（INFO），不作通过条件**（文字才是断言依据） |
| `resume` | 按 `R`：出现“确认解除急停”且仍显示 `HALTED 已急停`（只按 `R` 不会解除）；再按 `y`：`HALTED` 消失、出现 `未急停`；**CLI 读出内核确实已解除** |
| `quit` | 按 `q`：画面里不再有 TUI 的固定文字（备用屏幕已退出）；紧接着读到的 `$?` 是 0 |
| `restore` | `stty -a` 里 `icanon` 与 `echo` 都为开（终端模式已恢复）；窗格仍可输入命令并得到输出 |

另有 `tui.tmux`、`tui.ssh`、`tui.ssh-login`、`tui.ssh-pty`（`ssh -tt` 在没有本地终端时仍分配 `/dev/pts/N`）与 `tui.daemon-stop`。

### 实测数值（只记录，不判定）

`duohelm` 二进制大小；daemon 启动到 `status` 可用的耗时；daemon 空闲 RSS（就绪后 2 秒，`/proc/<pid>/status` 的 `VmRSS`）与跑完全流程后的峰值（`VmHWM`）；CLI 单次命令耗时（`status` 重复 5 次，含拨号与一次 RPC，取中位 / 最小 / 最大）；各 `TERM` 下的 TUI 冷启动耗时（键入命令 → 首屏，含 50 ms 轮询间隔与 tmux 调用开销，所以是上界）与急停状态栏是否带红底转义。

### 设计要点

- **只断言文字，不断言颜色**：`HALTED 已急停` 的出现与消失、退出后终端恢复是确定性断言（见 [CLI 与 TUI](../../docs/subsystems/cli-tui.md) 的状态栏契约）；颜色只作记录。
- **整行匹配，不用子串**：终端会回显键入的命令行，所以探测命令的输出标记（`P9SSH_ok`、`P9ALIVE_42`、`P9RC=0`、`P9TTY[echo icanon ]`）只在输出行里才会出现，断言用整行匹配；`${SSH_CONNECTION:+ok}` 在本地 shell 里展开为空，登录失败不会被误判成功。
- **屏幕与内核交叉核对**：屏幕上的“已急停 / 已解除”必须与 CLI 独立读出的内核状态一致，不能只信画面。
- **tmux 隔离**：每个 `TERM` 用独立的 tmux 服务器（`-L`）、`-f /dev/null`、`-u`（强制 UTF-8，否则 `capture-pane` 会把中文输出成下划线），去掉继承的 `TMUX` / `SSH_*` 环境；`capture-pane -p`（不带 `-a`）在窗格处于备用屏幕时截到的就是 TUI 画面，退出后截到的是 shell 的普通画面。
- **读不出来不等于通过**：ELF 解析失败、`/proc` 读取失败、JSON 解析失败、`capture-pane` 失败、核对内核状态失败都是 FAIL，不是“空”或“相等”。
- **失败即停**：同一场景里第一个 FAIL 之后的步骤记 SKIP（后续状态已不可信）；场景失败后探针会用 CLI 解除可能遗留的急停，避免影响下一个 `TERM`。

## 通过标准

1. 最小容器内**无需安装任何图形库**即可完成全部 CLI 操作：阶段一的所有检查（`env.*`、`bin.*`、`daemon.no-so`、`cli.*`）都是 PASS——静态链接、无图形库包、无共享库映射，`status` → `plugin list` → `halt` → `status`（确认急停）→ `resume --yes` → `audit verify` 全流程退出码与输出符合 M3.4 的约定（成功 0、用法错误 2、无法连接内核 3），`--json` 输出经 `jq -e` 校验；`SIGTERM` 后 daemon 有序停机（退出码 0）。
2. **SSH + tmux 下 TUI 可渲染、急停与解除可操作、退出后终端状态正常**：`-require-terms` 里的 `TERM`（默认 `xterm-256color`）的 `login`、`render`、`halt`、`resume`、`quit`、`restore` 六步全部 PASS，其中 `HALTED 已急停` 的出现与消失同时被屏幕与 CLI 核对。
3. 其余 `TERM`（`vt100`、`dumb`）、红底高亮、冷启动耗时、RSS、二进制大小**只记录**：它们的 WARN / INFO 不影响探针退出码，但必须如实写进“实测结论”，其中的问题要标明是否需要在 M3.7 之前另开 Issue 修复。
4. 探针退出码为 0，且没有 `-strict` 之外被悄悄跳过的必需检查（Job Summary 里不应有阶段一 / 二的必需项处于 SKIP）。

不通过的情形：任何一项必需检查 FAIL（退出码 1）；工作流里任一步骤失败；探针因总时限超时。

## 实测结论

**已于 2026-12-13 实测，全部必需检查通过，无遗留问题**（[工作流运行 49085661501](https://github.com/xiaoapple0/DuoHelm/actions/runs/49085661501)，`workflow_dispatch` 在 `main` 的 `902ceec` 上触发，约 2 分钟）。结论已经 Maintainer 确认，并据此把 [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 的“客户端形态：CLI 与 TUI”一行改为已定（已落地）。

### 实测环境

- 宿主：GitHub Actions `ubuntu-26.04` runner（内核 `7.0.0-1020-azure`，容器与宿主共享内核）；
- 容器：`debian:12-slim`（Debian GNU/Linux 12 bookworm），镜像 `debian@sha256:e67eeead736ff7bbe258ef088bff683635c561b1fcfefad0806c1df4ab49ce0e`；阶段一 91 个、阶段二 117 个已安装的包，无任何 X11 / Wayland / GTK / Qt / WebKit 等图形库包，`DISPLAY` / `WAYLAND_DISPLAY` 均未设置；
- 构建：Go 1.26.0 `linux/amd64`，`CGO_ENABLED=0`；
- 工具：`tmux 3.3a`、`OpenSSH_9.2p1`（`ssh -tt localhost`）、`jq-1.6`；
- `TERM`：`xterm-256color`（必需）、`vt100`、`dumb`（只记录）；普通用户 `uid=1000` 运行。

### 结果表

| 阶段 | 检查 | 结果 |
| --- | --- | --- |
| 一 | `env.*`（普通用户、无图形会话变量、无图形库包） | 3 项 PASS |
| 一 | `bin.static`、`bin.cgo`（无 `PT_INTERP` / `DT_NEEDED`、`CGO_ENABLED=0`）、`daemon.no-so`（`/proc/<pid>/maps` 无 `.so`） | 3 项 PASS |
| 一 | `cli.*`：daemon 启动、`--version`、`status`、`plugin list`、两份 `--json`、`halt`、急停后 `status`（文本与 JSON）、`resume` 无 `--yes` 被拒（退出码 2 且仍急停）、`resume --yes`、`audit verify`（文本与 JSON）、`audit tail --json` 含 `kernel.halt` 与 `kernel.resume`、`jq` 校验 5 份 `--json`、退出码 3（无内核）与 2（未知标志）、`SIGTERM` 有序停机、停机后 `status` 退出码 3 | 20 项 PASS（阶段一合计 PASS 26，FAIL / WARN / INFO / SKIP 均为 0） |
| 二 | `env2.*`、`tui.tmux`、`tui.ssh`、`tui.ssh-login`、`tui.ssh-pty`（`ssh -tt` 分配 `/dev/pts/N`）、`tui.daemon-stop` | 8 项 PASS |
| 二 | 三种 `TERM` 各自的 `login`、`render`、`halt`（按 `H`：`HALTED 已急停` 出现且内核真的已急停）、`resume`（按 `R` 再按 `y`：消失且内核已解除）、`quit`（退出码 0、画面不残留）、`restore`（规范模式 + 回显恢复、窗格仍可输入） | 18 项 PASS（阶段二合计 PASS 26，FAIL / WARN / SKIP 为 0，INFO 3） |

### 实测数值（只记录，不判定）

| 项 | 数值 |
| --- | --- |
| `duohelm` 二进制大小 | 32800419 字节（31.3 MiB） |
| daemon 启动到 `status` 可用 | 58 ms（含 50 ms 轮询间隔） |
| daemon 空闲 RSS（就绪后 2 秒，空插件目录） | 20.6 MiB |
| daemon RSS 峰值（跑完 CLI 全流程后，`VmHWM`） | 28.9 MiB |
| CLI 单次命令耗时（`status`，含拨号与一次 RPC，5 次） | 中位 4 ms，最小 3 ms，最大 4 ms |
| TUI 冷启动（键入命令 → 首屏，上界） | `xterm-256color` 57 ms，`vt100` 56 ms，`dumb` 56 ms |
| 急停状态栏红底转义（`capture-pane -p -e`） | `xterm-256color` 有；`vt100`、`dumb` 无（INFO） |

### 发现的问题

**没有需要在 M3.7 之前另开 Issue 的问题。** 唯一的观察是红底高亮在 `vt100` 与 `dumb` 下不出现：这与 TUI 契约一致（颜色仅是辅助，`HALTED 已急停` 固定文字在三种 `TERM` 下都出现并被断言，见 [CLI 与 TUI](../../docs/subsystems/cli-tui.md)），不是缺陷。

### 本 PR 之前在 Windows 上做过的验证（不能替代上面的 Linux 实测）

探针合入前在 Windows 11（Go 1.26.7）上做过：离线单元测试（假内核对 CLI 全流程注入 7 类缺陷、脚本化假窗格对 TUI 场景的 11 类缺陷、手工构造的 ELF 用例）、`P9_DUOHELM_BIN` 指向本机 `duohelm.exe` 的 16 项 CLI 检查全部 PASS、`--json` 的 5 个 jq 过滤式用 gojq 核对。

### 结论

无桌面 Linux 容器内不需要安装任何图形库即可完成安装后的全部 CLI 操作（状态、急停、解除、审计、有序停机），SSH + tmux 下 TUI 可渲染、可急停与解除、退出后终端恢复。“CLI 用 `cobra`，TUI 用 Bubble Tea，与内核同一二进制”的选择成立。

未覆盖（不属于本探针范围）：打包（deb、systemd 服务）属 M4；插件运行时（Python / `uv`）——平台阶段不要求，本探针用空插件目录；Windows 与 macOS 终端下的 TUI 渲染；容器镜像按 tag 引用、未按摘要固定（实际摘要记在 Job Summary 里）。
