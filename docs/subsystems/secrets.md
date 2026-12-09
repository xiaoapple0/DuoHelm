# 密钥库（Secrets）

本参考文档描述内核的密钥库 `kernel/internal/secrets`（M2.6a）：统一的 `Store` 接口、可判别的错误类型、显式选择后端的 `Open`，以及**口令加密文件后端**。系统密钥库后端（`keyring`）属 M2.6b，当前选择它返回 `ErrUnavailable`；目前没有调用方接入（`duohelm daemon` 的装配属 M2.8b）。本文只记录当前已落地的实现。

## 职责与边界

- **负责**：
  - 按固定 id 保存 / 读取 / 删除小段机密字节（API 密钥、令牌等），接口为 `Store{Set, Get, Delete}`；
  - id 与值的校验（见“重要约束”），两个后端统一口径；
  - 口令加密文件后端：`<数据目录>/secrets.enc`，Argon2id 从口令派生密钥，XChaCha20-Poly1305 逐条加密；
  - 口令文件（`Options.PassphraseFile`）的读取与尽力清零。
- **不负责**：
  - 数据目录的创建与 `0700` 权限、单实例锁（属 [本地存储](storage.md)；调用方须在持有数据目录锁之后才 `Open`）；
  - 系统密钥库后端（Windows 凭据管理器 / macOS 钥匙串 / Linux Secret Service，属 M2.6b）；
  - 把密钥按清单注入插件进程、`permissions.secrets` 的运行期执行（Issue #36 非目标）；
  - 交互式解锁界面（属 M3）；Windows 上仅本人可访问的 DACL 设置与校验（见“已知限制”）；
  - 配置存储：配置**不得**存放密钥，密钥走本包。
- 依赖方向：只依赖 `kernel/internal/manifest`（复用 `ValidateIdentifier`）与 `golang.org/x/crypto`（`argon2`、`chacha20poly1305`）。其 `archtest` 依赖方向规则在 M2.8c 统一补充。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 包契约（后端必须显式选择、id / 值约束、已知限制、敏感值不落日志） | [`kernel/internal/secrets/secrets.go`](../../kernel/internal/secrets/secrets.go) 的包注释 |
| `Store`、`Options`、`Backend`、错误哨兵、`MaxValueSize` / `MaxIDLen`、id 与值校验、`Open` | [`kernel/internal/secrets/secrets.go`](../../kernel/internal/secrets/secrets.go) |
| 文件格式、`kdf` 常量与上下限、`checkAAD`、`Open` 流程、原子写、`fileStore` | [`kernel/internal/secrets/file.go`](../../kernel/internal/secrets/file.go) |
| 口令文件读取（只去末尾一个换行、大小上限、清零） | [`kernel/internal/secrets/passphrase.go`](../../kernel/internal/secrets/passphrase.go) |
| 权限规则（不宽于 `0600`） | [`kernel/internal/secrets/perm.go`](../../kernel/internal/secrets/perm.go)；平台部分 [`perm_unix.go`](../../kernel/internal/secrets/perm_unix.go) / [`perm_windows.go`](../../kernel/internal/secrets/perm_windows.go) |
| id 格式（上游） | `manifest.ValidateIdentifier`（见 [插件进程托管引擎](plugin-supervisor.md) 的清单一节），本包不复制正则 |

## 主运行时路径

1. `Open(ctx, Options{Backend, DataDir, PassphraseFile})`：`Backend` 必须显式给出——空值、未知值返回 `ErrInvalidArgument`；`keyring` 返回 `ErrUnavailable`（M2.6b 前）；**不存在“系统密钥库不可用就静默退回文件”**。
2. 文件后端：`DataDir` 必须是已存在的绝对路径目录 → 读取口令文件（先打开再对**同一句柄**检查类型与权限，POSIX 上不得宽于 `0600`；去掉末尾**一个** `\n` 或 `\r\n`，其余字节原样；去掉后为空报错；上限 8192 字节）→ `Lstat` `secrets.enc`：
   - 明确“不存在”→ **创建**：随机 32 字节盐，用新建参数派生密钥，**立即写入 `check` 块**（即使没有任何条目），原子写盘；
   - 存在 → **加载**：必须是普通文件（符号链接与目录一律拒绝，`Lstat` 与打开后的句柄须是同一个文件）且权限不宽于 `0600` → 文件大小不得超过 16 MiB（`maxSecretsFileSize`，读取带上限）→ 严格解析 JSON → 校验 `version` / `alg` / `kdf` 上下限、`check` 块的 nonce / 密文长度与每个条目 key 是否为合法 id（**都在运行 Argon2 之前**，失败 `ErrCorrupted`）→ 派生密钥并认证 `check`（失败 `ErrBadPassphrase`）→ 解密并认证**全部条目**（任何一条失败即 `ErrCorrupted`，不返回部分数据，明文立即清零）；
   - `Lstat` 返回“不存在”以外的错误表示状态未知，原样报错，**不会**当作“不存在”去创建或覆盖。
3. `Set` / `Delete`：校验 id 与值 → 取锁 → 复制条目表并修改 → **先原子写盘**（同目录临时文件 + `fsync` + 原子重命名，POSIX 上再尽力 `fsync` 目录）→ 成功后才替换内存状态。写失败时内存与磁盘都保持旧状态。`Get`：校验 id → 取锁 → 对该条目再次认证并解密，失败 `ErrCorrupted`。
4. `Close`（`io.Closer`，文件后端实现）：尽力清零内存里的派生密钥，之后所有操作返回 `ErrClosed`，幂等。

## 状态转换

`Store`：`open` →（`Close`）→ `closed`，不可逆。`secrets.enc`：`不存在` →（首次 `Open`）→ `仅含 check 块的空库` →（`Set` / `Delete`）→ `含条目`；文件只经“临时文件 + 原子重命名”整体替换，不存在半写状态。损坏的文件**永远不会被自动覆盖或重建**。

## 重要约束

- **后端显式选择**：`Backend` 只能是 `keyring` 或 `file`。文件后端需要口令，静默切换会让用户以为密钥在系统密钥库里。
- **id**：先经 `manifest.ValidateIdentifier`，再限定为小写 `^[a-z0-9_][a-z0-9_.-]*$`、长度 1–`MaxIDLen`（128）字节。含大写或超长返回 `ErrInvalidArgument`，**不做小写化**，也不做“只差大小写”的冲突检测（那需要列举已有条目，有竞态）。这样两个后端行为一致，并避开 Windows 凭据名不区分大小写、macOS `security -i` 处理 `\` 与 `'` 出错的问题。
- **值**：最长 `MaxValueSize`（2560）字节（Windows 凭据管理器的上限，两个后端统一）；零长度值被允许。
- **新建参数（P3 门禁结论，Maintainer 2026-12-09 确认）**：Argon2id `memory_kib = 131072`（128 MiB）、`time = 3`、`threads = 4`，盐 32 字节随机，派生 32 字节密钥；`TestProductionConstants` 钉住这些值，改动需要新的决策。
- **`kdf` 上下限**（打开时检查，运行 Argon2 之前）：`time` 1–10；`memory_kib` 65536–1048576（64 MiB–1 GiB）；`threads` 1–16；`salt` 16–64 字节；`version` 必须为 1，`alg` 必须为 `argon2id`。越界返回 `ErrCorrupted`，防止被篡改成超大参数造成资源耗尽。
- **文件格式**：JSON，`{"version":1,"kdf":{"alg","salt","time","memory_kib","threads"},"check":{"nonce","ciphertext"},"entries":{"<id>":{"nonce","ciphertext"}}}`（字节字段为标准 base64）。解析是严格的：未知字段、类型不符（含数值溢出）、非法 base64、JSON 之后的多余内容一律 `ErrCorrupted`。
- **条目加密**：XChaCha20-Poly1305，随机 24 字节 nonce，**AAD 为条目 id 的 UTF-8 字节**，所以把一条密文挪到另一个 id 下（互换或复制）认证失败。
- **校验块 `check`**：明文固定为 `duohelm.secrets.check.v1`，AAD 由代码按固定顺序拼出（不从文件重新序列化）：`"duohelm.secrets.v1" ‖ 0x00 ‖ u32be(version) ‖ u32be(len(alg)) ‖ alg ‖ u32be(len(salt)) ‖ salt ‖ u32be(time) ‖ u32be(memory_kib) ‖ u32be(threads)`；`TestCheckAADGolden` 用手写的字节向量锁定它。它在首次创建时就写入，所以**空库也能发现错误口令**。
- **口令错误与 `kdf` 被篡改无法区分**：口令错误，与“`kdf` 在合法上下限内被篡改”（改了 `salt`、合法范围内的 `time` 等，或 `check` 块自身的密文被篡改）在密码学上无法区分，一律返回 `ErrBadPassphrase`；`version` / `alg` 不符、参数越界、JSON 结构或 nonce 长度异常已在前一步返回 `ErrCorrupted`。nonce 长度错误返回 `ErrCorrupted` 而不会 panic（`chacha20poly1305.Open` 对错误长度的 nonce 会 panic，所以先检查长度）。
- **权限**：POSIX 上 `secrets.enc` 与口令文件的权限不得含任何组 / 其他用户位（`0600` 与更窄的 `0400` 通过；`0640`、`0604`、`0644` 拒绝），不会自动修改；规则是平台无关的纯函数 `checkPrivateMode`，可在任何平台单测。新建与改写的 `secrets.enc` 由 `CreateTemp` 创建，POSIX 上是 `0600`，不依赖 umask。
- **敏感值不落日志 / 错误 / panic**：密钥值、口令、派生密钥不出现在任何输出里。包自身不写日志，`guard_test.go` 机械禁止非测试代码导入 `log` / `log/slog`、调用 `fmt.Print*` 或引入 `regexp`；`TestSentinelNeverLeaks` 用长而独特的哨兵值断言错误文本、捕获的日志与落盘文件（含 base64、十六进制形式）都不含它。
- **并发**：同一个 `Store` 内的方法受互斥锁保护，可并发调用；**不**做进程间保护，同一数据目录同一时刻只允许一个内核进程打开（单实例锁属 `store`）。
- **清零是尽力而为**：口令读取缓冲区与派生密钥在用完 / `Close` 时清零，但 Go 的垃圾回收可能已复制过缓冲区；`Get` 返回的切片归调用方所有。

## 失败与兼容行为

| 条件 | 结果 |
| --- | --- |
| id 不合法（含大写 / 超长 / 空串 / 非法字符）、值超过 2560 字节、写入会使 `secrets.enc` 超过 16 MiB、`Backend` 为空或未知、`DataDir` 非绝对路径 / 不是目录、缺 `PassphraseFile`、口令为空或过大 | `ErrInvalidArgument` |
| 口令文件或（已存在的）`secrets.enc` 在 POSIX 上权限宽于 `0600` | `ErrInsecurePermissions`，不运行 Argon2，不改文件 |
| 条目不存在（`Get` / `Delete`） | `ErrNotFound` |
| `keyring` 后端（M2.6b 前） | `ErrUnavailable` |
| 口令错误（含空库）、`kdf` 在合法范围内被篡改、`check` 块被篡改 | `ErrBadPassphrase` |
| `version` / `alg` 不符、`kdf` 越界、JSON 异常、nonce / 密文长度异常、条目 key 不是合法 id、文件超过 16 MiB、条目认证失败（含跨 id 挪用）、`secrets.enc` 是符号链接或目录 | `ErrCorrupted`（越界与结构异常发生在 Argon2 之前） |
| 写盘失败 | 返回错误，内存与磁盘保持旧状态；临时文件被清理 |
| `Close` 之后的调用 | `ErrClosed` |
| `ctx` 已取消 | 返回 `ctx.Err()`，不改文件 |

- **格式兼容**：`version` 固定为 1，遇到其他版本一律 `ErrCorrupted`（高版本 Fail-Closed，不尝试降级读取）。以后改变格式须新增版本并写迁移说明。
- **已知限制**：
  - **Windows 不检查文件权限**：`os.Chmod` 与 umask 都不设置 NTFS DACL，所以 Windows 上不检查 `secrets.enc` 与口令文件的权限，访问控制依赖数据目录所在用户目录的默认 ACL；仅本人可访问的 DACL 设置与校验另开 Issue 跟进，不在 M2 范围内。
  - 创建路径不是“独占创建”：`Lstat` 与重命名之间若有另一个进程抢先创建同名文件会被覆盖，因此依赖数据目录单实例锁。
  - 内存清零是尽力而为（见上）；`Argon2` 计算本身不可中途取消，`ctx` 只在开始前检查。

## 验证命令

```sh
go test ./kernel/internal/secrets/...        # 默认测试：全部在 testsandbox 下，只覆盖文件后端，离线
CGO_ENABLED=0 go build ./kernel/... ./gateway/...
GOOS=linux  go vet ./kernel/internal/secrets/   # 平台后缀文件的交叉检查
GOOS=darwin go vet ./kernel/internal/secrets/
node scripts/check-repo-guards.mjs           # 校验本文已登记到 docs/subsystems/README.md
```

测试里大多数用例经内部入口 `openFile` 注入快速 `kdf`（内存 64 KiB）与 Argon2 调用计数，避免每次 `Open` 都做 128 MiB 计算；`TestOpenRealKDFParams` 是唯一走真实参数与生产上下限的用例。系统密钥库后端的手动测试（`//go:build realkeyring`）随 M2.6b 加入。
