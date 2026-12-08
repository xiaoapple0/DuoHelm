# p3-secret-store

探针 P3（[Issue #36](https://github.com/xiaoapple0/duohelm/issues/36) M2.1a / M2.1b）：内核 `secrets` 包要把 API Key 等密钥存进操作系统自带的密钥库（Windows 凭据管理器、macOS 钥匙串、Linux Secret Service），而发布的是 `CGO_ENABLED=0` 的纯 Go 单二进制。用哪个实现？本探针在三个平台上实测四个候选（前三个是系统密钥库，第四个是没有可用系统密钥库时的兜底）：

1. **`99designs/keyring` v1.2.2**（`keyring99`）：只允许各平台的系统后端（wincred / keychain / secret-service），不让它静默退回 `file` 或 `pass`。
2. **`zalando/go-keyring` v0.2.8**（`gokeyring`）。
3. **自研薄封装**（`native`）：Windows 直接调 `advapi32`（`CredWriteW` / `CredReadW` / `CredDeleteW`，经 `golang.org/x/sys/windows`）；Linux 用 `godbus/dbus/v5` 直接说 Secret Service 协议；macOS 本探针只做**路径评估**、没有实现（见结论里的“macOS 自研路径评估”）。
4. **口令加密文件**（`passfile`，P3（二））：`golang.org/x/crypto/argon2` 的 Argon2id 从口令派生 32 字节密钥，`golang.org/x/crypto/chacha20poly1305` 的 XChaCha20-Poly1305 逐条加密。三平台通用、纯本地、不碰系统密钥库；文件格式、条目 AAD、校验块与 kdf 上下限与 Issue #36 的 M2.6 规格一致，M2.6a 将按同一设计落地。目标：单次解锁 ≤ 1 秒、内存参数不低于 64 MiB。

本页的**最终推荐方案**见“实测结论”末尾的“推荐方案”。本探针**不修改** [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md)：结论须经 Maintainer 确认后再回写“密钥存储”行。

探针是手动运行的一次性程序：不进入默认 CI 与发布物，不使用任何真实凭证（口令文件候选的口令由进程内随机生成，不经命令行、环境变量或文件）。系统密钥库候选**只**在服务名 `DuoHelm Probe P3` 下写入条目名以 `duohelm-probe-` 开头的测试条目（值是随机标记加填充，不是凭据），结束前全部删除并回读确认；不读取、不枚举任何其他条目。唯一的例外是 `-mode locked`：它要先写哨兵条目、再把密钥库锁住，锁住后探针无法再删除它们。这只会发生在一次性 runner 上（有 `P3_ALLOW_LOCK=1` 闸门，见下）：macOS 的临时钥匙串随工作流清理一并删除，Linux 的哨兵留在一次性会话的 login 钥匙环里，随 runner 销毁。

## 运行方法

前置条件：Go（版本见 [go.mod](go.mod)，与根模块一致，**无 CGO**）。探针是独立模块、不在 `go.work` 里，所有命令都在本目录下运行。

```sh
CGO_ENABLED=0 go run .                       # 在真实机器上跑全部候选的全部检查项（-mode normal）
CGO_ENABLED=0 go run . -candidates native    # 只跑部分候选：keyring99 / gokeyring / native
go run . -require gokeyring,native           # 这些候选出现任何 FAIL 就非 0 退出（默认候选的 FAIL 只记录、不影响退出码）
go run . -summary result.md                  # 同时把 Markdown 结果表追加写到文件
go run . -op-timeout 10s                     # 单次密钥库调用的超时，超过即判“挂起”（默认 10 秒）
go run . -mode sweep                         # 只按固定条目清单清理残留（探针崩溃后用）
CGO_ENABLED=0 go run . -mode passfile        # 候选 4：口令加密文件的功能检查 + Argon2id 解锁耗时网格（纯本地，约半分钟）
```

`-mode` 取值：

| 模式 | 含义 | 在哪里能运行 |
|---|---|---|
| `normal` | 全部检查项（默认）；结束后每个候选再跑一次 `sweep` 确认无残留 | 三平台；Linux 需要一个正在运行的 Secret Service |
| `nobus` | 模拟没有 D-Bus 会话：去掉 `DBUS_SESSION_BUS_ADDRESS` / `DISPLAY` / `WAYLAND_DISPLAY` / `XDG_RUNTIME_DIR` | 仅 Linux（其他平台 `SKIP`） |
| `locked` | 先在密钥库里写一个哨兵条目、再**锁住密钥库**，然后看各候选的行为 | 仅 Linux / macOS 的一次性 runner，见下 |
| `sweep` | 只清理残留 | 三平台 |
| `passfile` | 候选 4：口令加密文件的功能检查与解锁耗时网格；**任何 `FAIL` 都使退出码非 0**，不接受 `-candidates` / `-require`（给出即退出码 2） | 三平台；只在临时目录里读写，不碰系统密钥库 |

> **`locked` 会真的锁住密钥库，没有 UI 就解不开**，所以有硬闸门：必须设置 `P3_ALLOW_LOCK=1`，macOS 另需 `P3_KEYCHAIN` 指向**专门建的临时钥匙串**（探针不会去锁你的登录钥匙串）；Linux 上它锁的是当前会话的默认集合，所以只能在一次性会话（CI runner、容器）里用。不满足条件时探针直接以退出码 2 拒绝。Windows 没有可从外部锁定的密钥库，`locked` 在那里是 `SKIP`。**不要在开发机的真实桌面会话里设 `P3_ALLOW_LOCK=1`。**

其他环境变量（一般不用设）：`P3_KEYRING99_COLLECTION`（99designs 的 Secret Service 集合名，默认 `login`）；`P3_ROLE` / `P3_CANDIDATE` / `P3_MODE` / `P3_MARKER` / `P3_OP_TIMEOUT` 是探针父子进程之间的内部约定，不要手设。

退出码：`0` 通过；`1` 探针自身出错（清理失败、子进程异常退出）、`-require` 里的候选出现 `FAIL`，或 `-mode passfile` 出现任何 `FAIL`；`2` 参数错误或 `locked` 闸门拒绝。

测试（单元测试 + 端到端用例，纯本地、离线；系统密钥库候选用内存假实现，不触碰任何真实密钥库；口令文件只在 `t.TempDir` 里读写，且不断言任何墙钟耗时）：

```sh
go test -count=1 ./...
```

提交前的静态检查（根目录的任务不覆盖探针模块，需在本目录单独运行，并分别用 `GOOS=linux|darwin|windows` 各跑一遍，因为平台相关文件带构建标签）：

```sh
gofmt -l .
go vet ./...
go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.15.0 run --config ../../.golangci.yml ./...
```

### 三平台手动实测（GitHub Actions）

手动触发 [`Probe P3 (manual)`](../../.github/workflows/probe-p3.yml)（只有 `workflow_dispatch`，没有 `push` / `pull_request` 触发器）。三个平台的 runner 都是一次性机器，但仍按真实使用方式准备与清理临时密钥库：

- Linux：安装 `gnome-keyring`，`dbus-run-session` 起一个临时会话总线与 Secret Service（[ci/linux-session.sh](ci/linux-session.sh)），先在已解锁的默认集合上跑全部检查项，最后锁住集合跑 `locked`；另在安装前、安装后、以及“用空 tmpfs 盖住 `/run/user/UID`”三种条件下各跑一次 `nobus`。
- macOS：`security create-keychain` 建临时钥匙串并临时设为默认，先跑 `normal`、再锁住它跑 `locked`；结束时恢复原默认钥匙串与搜索列表并删除临时钥匙串。
- Windows：凭据管理器随 runner 的登录会话自带，无需准备；探针结束前自行清理，工作流再用 `cmdkey /list` 核对无残留。
- 三平台共同的一步：`-mode passfile`（口令加密文件，纯本地，放在各平台准备步骤之前；任何检查项 `FAIL` 都使该步骤失败，所以“三平台通过”由 CI 状态机械给出，不靠人读日志）。

结果打印在日志与 Job Summary 里，由人工回写本页。注意：GitHub 只允许触发**默认分支上已存在**的工作流文件，所以 PR 合入前，本次实测是在一条一次性分支上用本工作流的内容覆盖已登记的 `probe-p1.yml` 后触发的（与 P2 的做法相同，那条分支不属于本 PR，实测后已删除）；合入后可直接触发 `Probe P3 (manual)`。M2.1b 时该工作流已在默认分支上，所以直接用 `gh workflow run probe-p3.yml --ref <分支>` 在功能分支上触发（运行的是该分支上的工作流文件）。

### 探针做了什么

同一个可执行文件按环境变量重入：父进程负责编排、报告与泄漏采样；对每个候选另起一个子进程运行检查项。这样候选库的 `init`、崩溃、挂起都不会拖垮父进程，父进程还能在子进程运行期间每隔几毫秒采样一次进程表（Unix 用 `ps -axww -o pid=,args=`，Windows 用 Toolhelp 快照取后代进程），在所有进程的命令行里找密钥值的原文、base64 与十六进制三种形式。每个密钥库调用都有超时，超时本身就是被量化的“挂起”发现。检查项：

| 检查项 | 内容 |
|---|---|
| `cgo-off` | 用 `debug.ReadBuildInfo` 核实本二进制确实是 `CGO_ENABLED=0` 构建 |
| `avail` | 候选在本平台、本构建下能打开（99designs 的 macOS 后端需要 CGO，纯 Go 构建下注册不上） |
| `get-missing` / `delete-missing` | 读 / 删不存在的条目：能否得到**可区分**的“不存在”错误（读取返回 `(nil, nil)` 或无法区分的普通错误都判 FAIL） |
| `crud` | 写、读、覆盖、删、删后再读 |
| `size-2KiB` / `size-4KiB` / `size-limit` | 2 KiB、4 KiB 值；并按阶梯（1024…65536 字节）实测，找到上限时二分到精确字节 |
| `name-*` | 中文、空格、`:/`、`\`、`"`、`'`、`$%`、`&\|`、`*?<>`、`=;,.`、表情、日文与重音、200 字符长名各一个条目名：往返与删除 |
| `name-case` | 条目名是否区分大小写（只差大小写的两个名字是否互不覆盖） |
| `value-utf8` / `value-binary` | 含中文、表情的值；含全部 256 种字节的二进制值 |
| `load` | 30 轮写读删（1 KiB 值） |
| `leak-errors` | 本次所有错误信息里有没有密钥值 |
| `leak-log` / `leak-stderr` | 标准库 `log`、99designs 调试日志、子进程 stderr 里有没有密钥值 |
| `leak-argv` | 采样进程表，所有命令行里有没有密钥值（至少 5 轮采样才判定，否则只记 INFO） |
| `cleanup` | 本进程写入过的每个条目名都已删除并回读确认不存在 |
| `unavailable-*` / `locked` | 无 D-Bus 会话（`nobus`）、密钥库被锁（`locked`）时，打开 / 写 / 读是**快速返回错误**（5 秒内，PASS）、慢速失败（FAIL）还是**挂起**（FAIL）；`locked` 的读取另有哨兵条目：条目确实存在却被报告为“不存在”判 FAIL |

#### 候选 4（`-mode passfile`）的检查项

`passfile` 不起子进程、没有“挂起”问题，所以在本进程内运行；复用上表中的 `cgo-off`、`avail`、`get-missing`、`crud`、`size-*`、`name-*`、`value-*`、`cleanup`、`leak-errors`，另有：

| 检查项 | 内容 |
|---|---|
| `roundtrip` | 写入、关闭、用同一口令重新打开（重新派生密钥）、读回一致 |
| `wrong-passphrase` / `-empty` / `-empty-pass` | 含条目的文件、**空库（只有校验块）**用错误口令被拒；含条目的文件用空口令被拒 |
| `tamper-ciphertext` / `-tag` / `-nonce` | 翻转条目密文、认证标签、nonce 的一个比特：读取被拒，且不返回任何数据 |
| `tamper-nonce-length` / `tamper-check-nonce-length` | nonce 被截短：必须报“损坏”而不是 panic（`chacha20poly1305` 的 `Open` 对错误长度的 nonce 会 panic） |
| `tamper-swap-id` | 把条目 b 的密文整条挪到 id a 下被拒（AAD 是条目 id） |
| `tamper-check-block` / `-salt` / `-time` / `-memory` / `-threads` | 校验块被改，或盐 / `kdf` 参数在合法范围内被改：按口令错误拒绝（密码学上与错口令无法区分） |
| `tamper-version` / `tamper-alg` | `version` 不是 1、`alg` 不是 `argon2id`：按“损坏”拒绝 |
| `bounds` / `bounds-before-argon2` | `memory_kib`、`time`、`threads`、盐长度越界：按“损坏”拒绝，且**拒绝发生在运行 Argon2 之前**（用 Argon2 调用计数证明，不靠墙钟；`threads=0` 时 `argon2.IDKey` 本身会 panic） |
| `malformed` | 空文件、非 JSON、被截断、缺 `kdf`、`null`：按“损坏”报错，不 panic、不当成空库 |
| `perm-0600` | POSIX：新建文件权限为 0600，改成 0644 后打开被拒；Windows 没有 POSIX 权限位，`SKIP` 并写明原因 |
| `leak-file` / `leak-tamper-errors` | 落盘的字节与全部错误文本里没有口令与条目值（原文 / base64 / 十六进制） |
| `kdf-m<内存>-t<time>-p<threads>` | 解锁耗时网格：内存 64 / 128 / 256 MiB × time 1 / 2 / 3 × threads 1 / 2 / 4，每个组合预热 1 次再计 5 次，报告最小 / 中位 / 最大；“解锁”是读文件 + Argon2id 派生 + 校验块解密的整个 `openPassFile`。只记 `INFO` |
| `kdf-target` | 推荐参数（代码里的 `recommendedKDF`）在本平台的最大解锁耗时 ≤ 1 秒才 `PASS` |
| `known-limits` | `INFO`：已知且不防护的项（见“没有覆盖的内容”） |

## 通过标准

一个候选在一个平台上“通过”，要求下面各条都成立（对应 `PASS` / `FAIL` 判定；`INFO` 只记录数据、不判定）：

1. **纯 Go 可用**：`CGO_ENABLED=0` 构建后，在该平台真机或 runner 上能打开并完成 CRUD（`cgo-off`、`avail`、`crud` 为 PASS）。
2. **可区分的“不存在”**：读不存在的条目返回能与其他故障区分的错误（`get-missing` 为 PASS）。
3. **值大小**：2 KiB 与 4 KiB 的值都能往返一致（`size-2KiB`、`size-4KiB` 为 PASS）。达不到的，如实记录精确上限（`size-limit`），由选型决定能否接受。
4. **条目名**：中文与全部列出的特殊字符名都能往返并删除（全部 `name-*` 为 PASS）。大小写是否敏感只记录（`name-case`）。
5. **不泄漏**：错误信息、日志、子进程 stderr、进程命令行里都没有密钥值（`leak-*` 为 PASS）。命令行泄漏以源码证据为主、采样为佐证：采样不到不等于不会泄漏。
6. **清理干净**：探针写入的每个条目都已删除并确认不存在（`cleanup` 与 `sweep` 为 PASS）。
7. **故障时快速失败**：没有 D-Bus 会话或密钥库被锁时，每个调用在 5 秒内返回错误，**不挂起**、也**不把“被锁定”误报成“条目不存在”**（`unavailable-*` 为 PASS）。

口令加密文件（`passfile`）在一个平台上“通过”，要求：

- 写入 / 读取 / 覆盖 / 删除 / 读不存在 / 2 KiB 与 4 KiB / 条目名 / 重新打开往返全部 `PASS`；
- **错误口令被拒**（含空库与空口令）、**密文被篡改被拒**（密文、标签、nonce、nonce 截短、挪到别的 id、校验块、盐与 `kdf` 参数、`version` / `alg`），被拒时不返回部分数据、不 panic；
- 越界的 `kdf` 参数在运行 Argon2 之前被拒；残缺文件按“损坏”报错；POSIX 上权限比 0600 更宽被拒（Windows 带原因 `SKIP`）；
- 落盘字节与错误文本里没有口令与条目值；
- 推荐的 Argon2id 参数：内存 ≥ 64 MiB，且本平台最大单次解锁耗时 ≤ 1 秒（`kdf-target` 为 `PASS`）。

整体判断：某平台上至少要有一个候选满足第 1–7 条（第 3 条的上限差异需结合真实用途判断），该平台才算有可用的系统密钥库方案。

## 实测结论

### 实测环境

系统密钥库三个候选的数据取自 CI 运行 48013463222（M2.1a）；**口令加密文件（候选 4）的数据取自 CI 运行 [48019503898](https://github.com/xiaoapple0/DuoHelm/actions/runs/48019503898)**（`workflow_dispatch`，分支 `task/issue-36-m2.1b-20261208-161104`，代码提交 `439870b`，三平台全部成功，每个平台的“口令加密文件（候选 4，三平台）”步骤与单元测试步骤均为成功）。下表补充了 runner 的镜像与核数（Argon2id 的耗时与核数直接相关）：

| 平台 | runner 镜像 | 架构 / 核数 | Go（CI） |
|---|---|---|---|
| Linux | `ubuntu26` 20261129.15.1 | amd64 / `NumCPU=4` | 1.26.0 |
| macOS | `macos-26-arm64` 20261130.0538.1 | arm64 / `NumCPU=5` | 1.26.0 |
| Windows | `win25-vs2026` 20261129.326.1 | amd64 / `NumCPU=4` | 1.26.0 |

**依赖已升级、系统密钥库结论已复核**：M2.1b 新增 `golang.org/x/crypto` 使探针模块的 `golang.org/x/sys`（v0.48.0 → v0.50.0）与 `golang.org/x/term`（v0.3.0 → v0.48.0）随之升级，而自研封装与 99designs 用到它们。为确认 M2.1a 的结论不受影响，把运行 48013463222 与 48019503898 中三个系统密钥库候选的全部 289 行（候选 / 模式 / 检查项 / 判定）逐行比对：**判定列完全一致**（PASS 210、FAIL 10、INFO 54、SKIP 15，FAIL 均为 M2.1a 已记录的发现）；耗时等数值以 48013463222 为准。下面“系统密钥库”各表的环境如下（含 M2.1a 当时的细节）：

| 平台 | 环境 | Go |
|---|---|---|
| Windows | 本机 Windows 11 Pro 10.0.26300；CI：Windows Server 2025（`windows-2025-vs2026` 镜像 20261129.326） | 1.26.0 |
| Linux | CI：Ubuntu 26.04.1 LTS（`ubuntu-latest`，amd64），`gnome-keyring-daemon` 50.0，`dbus-run-session` 起的临时会话 | 1.26.0 |
| macOS | CI：macOS 26.7.2（`macos-latest`，镜像 `macos-26-arm64` 20261130.0538，arm64），`security create-keychain` 建的临时钥匙串 | 1.26.0 |

全部以 `CGO_ENABLED=0` 构建。CI 运行：[48013463222](https://github.com/xiaoapple0/DuoHelm/actions/runs/48013463222)（三平台全部成功；这是 M2.1a 最终代码的一轮，下表与下文系统密钥库的数据都取自它，Windows 另与本机运行一致）。此前三轮不作数据来源：48008753877、48009826331 暴露的是工作流与探针自身的问题（`p3.exe` 路径、Linux 无 UI 时建不出 login 钥匙环）；48010841481 曾得出“99designs/keyring 被锁时把已存在的条目报告为不存在”，后来查明那是探针的错：哨兵条目由自研封装的属性（service / account）写入，而 99designs 按自己的 profile 属性查找，本来就看不到它。改为让每个候选经自己的接口写哨兵后（本轮），该项为 PASS——这个结论已撤回。

### 对比总表

`✓` 通过，`✗` 失败，括号内是具体数据。

| 检查 | 平台 | `keyring99` | `gokeyring` | `native` |
|---|---|---|---|---|
| `CGO_ENABLED=0` 可用 | Windows | ✓ | ✓ | ✓ |
| | Linux | ✓ | ✓ | ✓ |
| | macOS | **✗**（macOS 后端需要 CGO；纯 Go 构建只剩 `pass` / `file`，等于没有系统后端） | ✓（经 `/usr/bin/security`） | 未实现（仅评估） |
| CRUD + 可区分的“不存在” | Windows / Linux | ✓ | ✓ | ✓ |
| | macOS | — | ✓ | — |
| 值大小上限 | Windows | **2560 字节**（4 KiB ✗） | **2560 字节**（4 KiB ✗） | **2560 字节**（4 KiB ✗） |
| | Linux | ≥ 65536 字节（4 KiB ✓） | ≥ 65536 字节（4 KiB ✓） | ≥ 65536 字节（4 KiB ✓） |
| | macOS | — | **3003 字节**（4 KiB ✗） | — |
| 中文与特殊字符条目名 | Windows / Linux | 全部 ✓ | 全部 ✓ | 全部 ✓ |
| | macOS | — | `a\b` **✗**、`a'b` **✗**（见下） | — |
| 条目名大小写 | Windows | 不区分 | 不区分 | 不区分 |
| | Linux / macOS | 区分 | 区分 | 区分 |
| 错误 / 日志 / stderr 无密钥值 | 三平台 | ✓ | ✓ | ✓ |
| 命令行无密钥值（采样） | Windows | ✓（无子进程） | ✓（无子进程） | ✓（无子进程） |
| | Linux | ✓ | ✓ | ✓ |
| | macOS | — | ✓（密钥值走 stdin） | — |
| 清理干净 | 三平台 | ✓ | ✓ | ✓ |
| 单次调用平均耗时（30 轮写读删，1 KiB） | Windows | 16 ms | 15 ms | 15 ms |
| | Linux | 8 ms | 9 ms | 6 ms |
| | macOS | — | 77 ms | — |
| 无 D-Bus 会话（真·无总线） | Linux | 后端不注册，`avail` 判“不可用”，快速返回 | 快速失败（0 ms） | 快速失败（0 ms） |
| 密钥库被锁（`locked`） | Linux | 写、读快速失败 ✓（14 ms） | 写、读快速失败 ✓（13–15 ms） | 写、读快速失败 ✓（13–14 ms，提示被取消） |
| | macOS | — | 写、读都**挂起 > 10 秒 ✗** | — |

### Windows（凭据管理器）

- 三个候选都是进程内 `advapi32` 调用，不起子进程；CRUD、可区分的“不存在”、中文与全部特殊字符条目名、二进制值、清理全部通过，30 轮写读删平均每轮约 15 ms。
- **值上限是 2560 字节**（`CRED_MAX_CREDENTIAL_BLOB_SIZE` = 5 × 512），2561 字节起 `CredWriteW` 返回 `The stub received bad data.`；三个候选一致，4 KiB 的值存不进去。
- **条目名不区分大小写**，而且只差大小写的两个名字会各占一条凭据、读到的却总是同一条：写 `…case-AbC` 与 `…case-aBc` 后，读两者都得到后写的值。清理时要重复删除直到读不到为止（探针的 `purge` 就是这样做的）。产品里条目名必须规范化为小写之类的单一形式，不能靠大小写区分两个密钥。
- 没有可从外部锁定的密钥库，`locked` 为 `SKIP`；没有“无 D-Bus”问题。

### Linux（Secret Service，gnome-keyring 50.0）

- 三个候选全部检查项通过，包括 4 KiB 与 64 KiB 的值、全部特殊字符名；30 轮写读删平均每轮 6–9 ms。无子进程，命令行没有泄漏面。
- `99designs/keyring` 的 Linux 后端在包 `init()` 里就去连接 `dbus.SessionBus()`，连不上时**静默不注册** Secret Service 后端，之后 `Open` 得到 `ErrNoAvailImpl`（“Specified keyring backend not available”）；它用的是旧的 godbus v0 库。调用方必须把 `ErrNoAvailImpl` 当作“无系统密钥库”处理。
- **真·无会话总线**（空 tmpfs 盖住 `/run/user/UID` 再运行）：`go-keyring` 与自研封装都在 0 ms 内失败，错误是 `exec: "dbus-launch": executable file not found`——godbus 在找不到总线时会尝试 `dbus-launch` 自动启动，runner 上没装它所以立即失败；装了 `dbus-x11` 的机器上这条路径会尝试自动拉起一个总线，行为不同，本次**未测**。
- 只清掉环境变量**不等于**没有总线：安装 `gnome-keyring` 之后，清掉 `DBUS_SESSION_BUS_ADDRESS` / `XDG_RUNTIME_DIR` 的 `nobus` 对照里 godbus 仍然连到了 `/run/user/UID/bus` 并得到“Object does not exist”之类的快速错误。所以“无 D-Bus”场景要用真的没有总线的环境来测，本探针为此专门加了 tmpfs 盖住的一步。
- **密钥库被锁**（先**经每个候选自己的接口**写哨兵条目，再锁默认集合）：三个候选的写与读都在 13–15 ms 内返回错误——`99designs/keyring` 是 `Cannot create an item in a locked collection` / `Cannot get secret of a locked object`，`go-keyring` 是 `failed to unlock correct collection`，自研封装是 `交互提示被取消`——符合“快速失败”，也都没有把“被锁”误报成“不存在”。注意哨兵必须各写各的：不同候选在同一个密钥库里用不同的属性（自研封装用 service + account，`go-keyring` 用 service + username，`99designs` 用自己的 profile），别人写的条目它看不到，读不到并不是误报；本探针第一版就在这里犯过错（见上面的 CI 运行说明）。
- 本次没有测真实桌面上的“解锁对话框”：runner 没有 UI，被锁时 Secret Service 的 Prompt 无法显示，自研封装对 Prompt 设了有界等待并按“被取消”快速返回。真实桌面上会弹窗并阻塞到用户操作，产品里需要把“可能等待用户”与“该超时了”分开处理。
- 只测了 gnome-keyring 一个实现；KWallet（Secret Service 兼容层）、KeePassXC 等其他实现未测。

### macOS（钥匙串）

- **`99designs/keyring` 在 `CGO_ENABLED=0` 下不可用**：它的 macOS 后端依赖 CGO（Security.framework 的 C 接口），纯 Go 构建里这个后端不存在，可用后端只有 `pass` 与 `file`（探针里 `avail` 判 FAIL）。对本项目的无 CGO 发布约束来说，它在 macOS 上等于出局。
- **`zalando/go-keyring` 在 macOS 上通过 `/usr/bin/security -i` 工作**：`Set` 用 `add-generic-password -U -s <服务> -a <账号> -w go-keyring-base64:<base64 值>`，命令经**标准输入**（`-i` 交互模式）送进去，所以密钥值不会出现在任何进程的命令行里（进程表采样 202 轮：只看到 `security -i`、`security delete-generic-password -s … -a …` 这类不含值的命令行）；`Get` 用 `find-generic-password -s … -wa <账号>`，`Delete` 用 `delete-generic-password`，命令行里只有服务名与账号。代价与已测出的问题：
  - **值上限 3003 字节**：`security -i` 一行命令有约 4096 字节上限，base64 编码加前缀后留给值的只有 3003 字节（3003 成功、3004 失败，错误 `data passed to Set was too big`）；4 KiB 的值存不进去；另外超长时它在 `cmd.Start()` 之后才检查长度并直接返回 `ErrSetDataTooBig`，没有关闭 stdin 也不 `Wait`，会留下一个等待输入的 `security` 子进程直到本进程退出（源码阅读所得，探针未单独验证该子进程的残留）。
  - **条目名里的反斜杠会被静默改名**：`a\b` 写入“成功”，读回却是“不存在”——**推测（源码阅读，未单独验证）**：v0.2.8 用 `shellescape.Quote`（POSIX shell 的引号规则）拼命令，而 `security -i` 用自己的解析器，两者对反斜杠与引号的理解可能不同，于是存成了别的名字（探针 `name-反斜杠` FAIL）。
  - **条目名里的单引号让写入失败**：`a'b` 的 `Set` 返回 `exit status 2`（`name-单引号` FAIL，推测同一原因）。其余特殊字符、中文、表情、200 字符长名都正常。
  - 每次调用起一个子进程，30 轮写读删平均 77 ms，约为 Windows / Linux 的 5–13 倍，对“偶尔读写密钥”的用法可以接受。
- **密钥库被锁时，`go-keyring` 的写与读都挂起 10 秒以上仍不返回**（探针强制放弃；推测是 `security` 在等一个无头 runner 上永远不会出现的授权对话框，未单独验证）。哨兵条目由 `go-keyring` 自己的接口写入，所以读取挂起不是“找不到”的问题。产品里必须给每次调用加超时并杀掉子进程，否则会卡死内核。
- 用的是临时钥匙串、runner 无 UI：真实登录钥匙串首次访问时的授权弹窗、Touch ID、“始终允许”这类交互行为**没有测**。

### 自研薄封装

- **Windows**：约 120 行（`native_windows.go`），`CredWriteW` / `CredReadW` / `CredDeleteW` / `CredFree`，`TargetName` 为 `<服务>:<账号>`、持久性 `CRED_PERSIST_LOCAL_MACHINE`，`ERROR_NOT_FOUND` 映射为可区分的“不存在”。行为与另外两个候选一致（同一套系统调用），好处是能自己决定错误文案与值上限的报告方式，没有第三方依赖。
- **Linux**：约 225 行（`native_linux.go`），`godbus/dbus/v5` 的 Secret Service 协议（`OpenSession`（plain）→ 默认集合别名 → `Unlock`（有界 Prompt 等待）→ `CreateItem` / `SearchItems` / `GetSecret` / `Delete`），每个调用带 context 超时。比 `go-keyring` 的优势是：读不存在返回精确的“不存在”（`SearchItems` 无结果）、被锁时按“提示被取消”快速失败、超时可控；劣势是要自己维护协议细节（会话、别名、Prompt）。
- **macOS 自研路径评估**（未实现，只给判断）：
  1. **`/usr/bin/security -i` 加自己的转义**：沿用 `go-keyring` 的路线（命令走 stdin，值不进命令行），但自己负责条目名的引号转义（解决 `\`、`'` 两个问题），并给每次调用加超时与进程树清理（解决 `locked` 挂起）。值上限受限于 `security -i` 的命令行长度（约 3 KB）。成本低（几十行），风险是依赖 `security` 命令行的输出格式与退出码，且每次调用起子进程。
  2. **purego 或直接调 Security.framework**（`SecItemAdd` / `SecItemCopyMatching` / `SecItemDelete`，经 `dlopen` 与 Objective-C 运行时，不需要 CGO）：没有子进程、没有命令行长度限制、能区分 `errSecItemNotFound` 与 `errSecInteractionNotAllowed`（被锁），长期最干净；成本是要手写 CoreFoundation 类型的绑定（`CFDictionary` / `CFData` / `CFString`），引入 `purego` 依赖（或 `//go:linkname` 之类的黑魔法），**本探针没有实现与实测**，只能说这条路在纯 Go 下可行、工作量明显大于方案 1。

### 命令行泄漏的源码证据

采样只能佐证，不能证明“不会泄漏”，所以以源码为准：

- `go-keyring` macOS 的 `Set` 把整条 `add-generic-password … -w <值>` 写入 `security -i` 的 stdin，进程命令行里只有 `security -i`（v0.2.8 `keyring_darwin.go`：`exec.Command("/usr/bin/security", "-i")` 后经 `StdinPipe` 写命令；探针采样与之一致）。探针仍同时检查原文、base64 与十六进制三种形式，因为 `security` 对多行或非 ASCII 的值会返回十六进制，go-keyring 自己先 base64 再存。
- `go-keyring` 与 `99designs/keyring` 在 Windows 上走 `CredWriteW`，在 Linux 上走 D-Bus，都不起子进程。
- 自研封装在 Windows / Linux 上同理；macOS 方案 1 沿用 stdin 的做法。

### 口令加密文件（候选 4）

**功能检查：三平台全部通过。** CI 运行 48019503898 的 `-mode passfile`：Linux 与 macOS 为 PASS 58 / FAIL 0 / SKIP 0，Windows 为 PASS 57 / FAIL 0 / SKIP 1（`perm-0600`：Windows 没有 POSIX 权限位，探针写明原因后跳过）。该步骤任何 FAIL 都会使其退出码非 0，所以三个平台的 job 成功即等于全部通过。

| 验收项 | Windows | Linux | macOS |
|---|---|---|---|
| `CGO_ENABLED=0` 构建并运行（`cgo-off`、`avail`） | ✓ | ✓ | ✓ |
| 写入 / 读取 / 覆盖 / 删除 / 读不存在得到可区分的错误（`crud`、`get-missing`） | ✓ | ✓ | ✓ |
| 写入后关闭、同口令重新打开读回（`roundtrip`） | ✓ | ✓ | ✓ |
| **错误口令被拒**（含空库、空口令） | ✓ | ✓ | ✓ |
| **密文被篡改被拒**（密文 / 标签 / nonce / nonce 截短 / 挪到别的 id） | ✓ | ✓ | ✓ |
| 校验块、盐、`kdf` 参数被改按口令错误拒绝；`version` / `alg` 不符按损坏拒绝 | ✓ | ✓ | ✓ |
| 越界 `kdf` 参数在 Argon2 之前被拒（9 个用例，Argon2 调用计数增量为 0） | ✓ | ✓ | ✓ |
| 残缺文件按损坏报错、不 panic（`malformed`） | ✓ | ✓ | ✓ |
| POSIX 权限 0600，0644 被拒（`perm-0600`） | SKIP（无 POSIX 权限位） | ✓ | ✓ |
| 值大小：2 KiB、4 KiB、到 64 KiB 阶梯（`size-*`） | ✓（至少到 64 KiB 无上限；对比系统凭据管理器的 2560 字节） | ✓ | ✓ |
| 中文与 13 类特殊字符条目名、200 字符长名 | 全部 ✓ | 全部 ✓ | 全部 ✓ |
| 条目名大小写 | 区分 | 区分 | 区分 |
| 落盘字节、错误文本无口令与条目值 | ✓ | ✓ | ✓ |

与系统密钥库方案相比：口令文件**没有 2560 / 3003 字节的值上限**、条目名不受后端转义限制、不依赖桌面会话、不会因“被锁”而挂起；代价是要有一个口令（M2.6a 经 `Options.PassphraseFile` 读取），且解锁要付出一次 Argon2id 派生的耗时（见下）。

**Argon2id 解锁耗时**（“解锁”= 读文件 + Argon2id 派生 + 校验块解密；每个组合预热 1 次、计时 5 次，下表为 CI 运行 48019503898 的 中位 / 最大；`threads` 为并行度，runner 为 4–5 核）：

| 内存 | time | threads | Linux（中位 / 最大） | macOS（中位 / 最大） | Windows（中位 / 最大） |
|---|---|---|---|---|---|
| 64 MiB | 1 | 1 | 35 / 36 ms | 50 / 51 ms | 35 / 38 ms |
| 64 MiB | 1 | 2 | 23 / 25 ms | 25 / 25 ms | 18 / 22 ms |
| 64 MiB | 1 | 4 | 15 / 16 ms | 13 / 14 ms | 14 / 15 ms |
| 64 MiB | 2 | 1 | 70 / 71 ms | 94 / 97 ms | 68 / 69 ms |
| 64 MiB | 2 | 2 | 40 / 45 ms | 50 / 52 ms | 39 / 39 ms |
| 64 MiB | 2 | 4 | 30 / 30 ms | 28 / 29 ms | 27 / 29 ms |
| 64 MiB | 3 | 1 | 105 / 122 ms | 149 / 156 ms | 102 / 107 ms |
| 64 MiB | 3 | 2 | 57 / 57 ms | 80 / 80 ms | 56 / 64 ms |
| 64 MiB | 3 | 4 | 44 / 44 ms | 45 / 48 ms | 40 / 41 ms |
| 128 MiB | 1 | 1 | 75 / 99 ms | 108 / 109 ms | 74 / 75 ms |
| 128 MiB | 1 | 2 | 42 / 45 ms | 55 / 57 ms | 41 / 44 ms |
| 128 MiB | 1 | 4 | 32 / 33 ms | 31 / 34 ms | 30 / 30 ms |
| 128 MiB | 2 | 1 | 151 / 153 ms | 214 / 221 ms | 148 / 170 ms |
| 128 MiB | 2 | 2 | 81 / 85 ms | 129 / 136 ms | 81 / 83 ms |
| 128 MiB | 2 | 4 | 62 / 70 ms | 83 / 86 ms | 59 / 61 ms |
| 128 MiB | 3 | 1 | 222 / 224 ms | 336 / 339 ms | 226 / 228 ms |
| 128 MiB | 3 | 2 | 127 / 133 ms | 164 / 173 ms | 125 / 130 ms |
| **128 MiB** | 3 | 4 | 94 / 96 ms | 87 / 105 ms | 90 / 104 ms |
| 256 MiB | 1 | 1 | 158 / 205 ms | 204 / 234 ms | 155 / 160 ms |
| 256 MiB | 1 | 2 | 88 / 94 ms | 108 / 127 ms | 89 / 97 ms |
| 256 MiB | 1 | 4 | 67 / 69 ms | 57 / 81 ms | 74 / 85 ms |
| 256 MiB | 2 | 1 | 328 / 332 ms | 435 / 483 ms | 306 / 314 ms |
| 256 MiB | 2 | 2 | 169 / 170 ms | 217 / 225 ms | 166 / 179 ms |
| 256 MiB | 2 | 4 | 127 / 131 ms | 109 / 110 ms | 118 / 135 ms |
| 256 MiB | 3 | 1 | 480 / 492 ms | 685 / 710 ms | 462 / 464 ms |
| 256 MiB | 3 | 2 | 251 / 258 ms | 347 / 362 ms | 260 / 275 ms |
| 256 MiB | 3 | 4 | 191 / 194 ms | 173 / 232 ms | 177 / 193 ms |

读数：

- **27 个组合在三个 runner 上都低于 1 秒**；最慢的是 256 MiB / time 3 / threads 1（Linux 492 ms、Windows 464 ms、macOS 710 ms，最大值）。1 秒目标不构成约束，真正的取舍是“内存硬度 vs 小内存机器与慢机器”。
- 耗时与线程数近似反比：`threads` 从 1 增到 4，耗时降到约 1/2.5–1/4（核数 ≥ 4 时）；在核数少于 `threads` 的机器上会退化，但 `threads` 不影响正确性，只影响耗时与攻击者的并行成本。
- 内存与 `time` 各自线性放大耗时。macOS arm64 在单线程时比两个 amd64 runner 慢约 1.5 倍。
- 测的是 runner 级硬件；真实用户机器（低功耗笔记本、小内存 VPS、容器 cgroup 限制）**没有测**，所以选了相对 1 秒预算留有约 9 倍 runner 余量的组合（见推荐方案）。

**已知且不防护**（探针 `known-limits` 输出）：删除条目 / 把整个文件回滚到旧版本不会被发现（只有条目级与校验块认证，没有整文件版本号或链）；口令错误与“`kdf` 在合法范围内被篡改”在密码学上无法区分，都报口令错误；探针未做目录 `fsync`，也不处理多进程并发写。这些是 M2.6a 的设计取舍，须在 `docs/subsystems/secrets.md` 里写明。

### 系统密钥库选型（暂定，待 Maintainer 确认）

本节是 M2.1a 的系统密钥库建议；最终推荐方案（含口令文件的 Argon2id 参数）见下一节。本页只记录探针结论，**未修改** [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md)。

| 平台 | 建议 | 理由 |
|---|---|---|
| Windows | 自研薄封装（`advapi32`），或 `go-keyring` 也可 | 三者行为一致；自研只有约 120 行、无额外依赖、错误可控；`go-keyring` 同样无 CGO、无子进程 |
| Linux | 自研薄封装（`godbus` v5）；`go-keyring` 也可 | 三个候选在 Linux 上实测都通过全部检查项（含被锁时快速失败）。选自研的理由是工程性的、不是测出来的缺陷：读不存在返回精确错误；Prompt 有界等待、每个调用带超时；用新的 godbus v5；没有 `99designs/keyring` 那种包 `init()` 里连接 D-Bus、连不上就静默不注册后端的隐式行为 |
| macOS | 自研 `security -i`（stdin，自带转义与超时）起步；真有需要再评估 purego + Security.framework | `99designs/keyring` 无 CGO 不可用；`go-keyring` 的 `\`、`'` 条目名问题与被锁挂起需要自己的外壳才能规避，不如自己写一层薄封装 |

对应的约束与风险：

- **`99designs/keyring` 不建议采用**：macOS 在 `CGO_ENABLED=0` 下不可用（唯一的硬伤）；Linux / Windows 上实测没有问题，但既然 macOS 要另写，三平台用同一层自研封装更统一，还能避开它依赖旧 godbus v0 与 `init()` 隐式连接 D-Bus。
- **值长度上限按最小平台取**：Windows 2560 字节、macOS（`security -i`）3003 字节、Linux 无实际限制。M2.6 的密钥值长度校验应取 **2560 字节** 作为统一上限（API Key 通常只有几十到几百字节，余量充足）；4 KiB 级别的值（如证书、长令牌）不能存进 Windows 凭据管理器，要么拆分、要么存加密文件。
- **条目名规范化**：Windows 不区分大小写，macOS（经 `security`）里 `\`、`'` 有问题，所以密钥条目名应限定为 `[a-z0-9._-]` 一类的安全字符集，不要依赖中文名或特殊字符，也不要靠大小写区分。
- **每次调用都要有超时**，且超时后要能放弃（macOS 被锁时 `security` 子进程要杀掉）；“库不可用 / 被锁 / 条目不存在”三者必须分成三个不同的错误，由上层决定是提示用户解锁，还是由用户显式改用口令加密文件（退路的实测见上一节“口令加密文件（候选 4）”；M2.6 规定不静默退回）。

### 推荐方案（最终，**须经 Maintainer 确认后回写** [docs/decisions/platform-tech-stack.md](../../docs/decisions/platform-tech-stack.md) 的“密钥存储”行）

内核 `secrets` 包提供两个**显式选择**的后端（M2.6 规定不静默退回）：

| 平台 | 系统密钥库后端 | Go 库 | 口令加密文件后端（用户显式选择，无桌面 / 无系统密钥库时） |
|---|---|---|---|
| Windows | 凭据管理器 | 自研薄封装：`golang.org/x/sys/windows` 调 `advapi32` 的 `CredWriteW` / `CredReadW` / `CredDeleteW`（约 120 行）；`zalando/go-keyring` 行为一致、可作备选 | `golang.org/x/crypto/argon2` + `golang.org/x/crypto/chacha20poly1305`（`NewX`） |
| Linux | Secret Service（gnome-keyring 等） | 自研薄封装：`github.com/godbus/dbus/v5` 直接说 Secret Service 协议（约 225 行，每个调用带超时、Prompt 有界等待）；`zalando/go-keyring` 可作备选 | 同上 |
| macOS | 钥匙串 | 自研薄封装：调 `/usr/bin/security -i`，命令经 stdin（值不进命令行）、自己做条目名转义、每次调用带超时并杀掉子进程；真有需要再评估 purego + Security.framework（**本探针未实现、未实测**，工作量明显大于前者） | 同上 |

- **不采用 `99designs/keyring`**：macOS 在 `CGO_ENABLED=0` 下没有钥匙串后端（唯一硬伤），既然 macOS 要另写，三平台用同一层自研封装更统一，并避开它依赖旧 godbus v0 与 `init()` 里隐式连接 D-Bus。
- **`zalando/go-keyring` 不直接用于 macOS**：值上限 3003 字节、条目名含 `\` 或 `'` 会被静默改名 / 写失败、密钥库被锁时读写挂起 10 秒以上。
- **口令加密文件的 Argon2id 参数建议：内存 128 MiB（`memory_kib = 131072`）、`time = 3`、`threads = 4`，盐 32 字节随机，派生 32 字节密钥。** 依据：
  - 目标是单次解锁 ≤ 1 秒、内存 ≥ 64 MiB：该组合在三个 runner 上最大解锁耗时为 Linux 96–97 ms、Windows 94–104 ms、macOS 105–115 ms（网格与 `kdf-target` 两次独立计时；`kdf-target` 三平台 PASS），相对 1 秒预算约有 9 倍余量（runner 数据）；
  - 比 RFC 9106 的低内存档（64 MiB / 3 / 4）多一倍内存硬度，又比 256 MiB 更适合小内存机器（256 MiB / 3 / 4 在 runner 上最大 193–232 ms，也满足目标，若 Maintainer 更看重抗破解硬度可上调；256 MiB / 3 / 1 最慢 710 ms，已接近预算，不建议单线程配 256 MiB）；
  - 参数写在文件的 `kdf` 里并绑定进校验块 AAD，以后可以调整而不改格式；打开时按 M2.6 规格的上下限（`time` 1–10、`memory_kib` 65536–1048576、`threads` 1–16、盐 16–64 字节）在运行 Argon2 之前校验，实测越界参数被拒时 Argon2 调用数为 0。
- **文件格式与 M2.6 规格一致且已实测**：JSON，`version` / `kdf` / `check`（首次创建即写入，空库也能发现错误口令）/ `entries`；条目 XChaCha20-Poly1305，AAD 为条目 id；校验块 AAD 按固定字段顺序拼出，绑定 `version` 与 `kdf` 全部参数；探针的实现按“同目录临时文件 + `fsync` + 原子重命名”写入、POSIX 权限 0600（**崩溃一致性与原子性本身未实测**，只测了权限与读写往返）。M2.6a 落地时还要处理的实测发现：`chacha20poly1305.Open` 对错误长度的 nonce 会 panic、`argon2.IDKey` 对 `threads=0` 会 panic，都必须在调用前先校验；Windows 上没有 0600，需另行决定 ACL 策略。
- **值长度上限（两个后端统一）**：系统密钥库里 Windows 2560 字节、macOS（`security -i`）3003 字节、Linux 无实际限制；口令文件无限制。内核对所有后端取 **2560 字节** 作统一上限，使同一份密钥在两个后端间可互换（API Key 通常只有几十到几百字节）。
- **条目名（待 Maintainer 决定）**：系统密钥库里应只用 `[a-z0-9._-]` 一类的安全字符，不依赖中文名 / 特殊字符 / 大小写区分（Windows 凭据名不区分大小写，macOS 经 `security` 的 `\` 与 `'` 有问题）。**但这与 M2.6 规定的校验冲突**：`manifest.ValidateIdentifier`（`^[A-Za-z0-9_][A-Za-z0-9_.-]*$`）接受大写，于是只差大小写的两个 id（如 `OpenAI` 与 `openai`）按规格都合法，在 Windows 系统密钥库里会互相覆盖，在口令文件里却是两个条目，两个后端的行为不一致。M2.6a / M2.6b 需要 Maintainer 在“落盘前统一小写化”“拒绝只差大小写的 id”“接受差异并写进文档”中选一个。
- **每个系统密钥库调用必须带超时并能放弃**；“库不可用 / 被锁 / 条目不存在”必须是三个不同的错误。

### 没有覆盖的内容（诚实披露）

- **只在一次性 runner 上实测**：没有 GUI 登录会话，所以真实桌面上的解锁 / 授权弹窗、Touch ID、KWallet / KeePassXC 等其他 Secret Service 实现、macOS 登录钥匙串首次访问的行为都**没有测**。
- Linux 只测了 Ubuntu 26.04 + gnome-keyring 50.0；macOS 只测了 arm64（macOS 26.7.2）；没有测 Intel Mac、旧版 Windows、其他发行版。装有 `dbus-x11`（有 `dbus-launch`）的机器上“无会话总线”的自动拉起行为**没有测**。
- macOS 自研封装**只做了路径评估，没有实现，也没有实测**；purego + Security.framework 的可行性只是判断，没有验证。
- 口令加密文件只在 CI runner（Linux amd64 4 核、macOS arm64 5 核、Windows amd64 4 核）上测了耗时，**没有**在更慢 / 更少核数 / 受内存限制（cgroup、小内存 VPS）的机器上测；“约 9 倍余量”是 runner 数据，对更慢机器只是外推，不是实测。
- 口令文件的整文件回滚 / 删除条目不被发现、目录 `fsync`、多进程并发写、Windows ACL 都**没有**防护或实测（`known-limits`）；POSIX 0600 检查只在 Linux 与 macOS 的 CI 上跑过，Windows 为 `SKIP`。
- 口令只在进程内随机生成：真实使用时口令从 `PassphraseFile` 读取的流程（权限检查、去掉末尾换行、清零）属于 M2.6a，本探针**没有**覆盖。
- Argon2id 的内存峰值（派生时分配 `memory_kib` KiB）没有单独测量，只按参数理论值推断。
- 命令行泄漏的采样是佐证（进程表轮询可能漏掉极短命的进程）；结论以源码证据为准。
