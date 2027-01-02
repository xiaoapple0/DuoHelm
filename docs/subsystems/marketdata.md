# 行情契约与基础类型（Market Data）

本参考文档描述内核与行情插件之间的两份契约（实时、历史）、内核的行情基础包 `kernel/internal/marketdata`、K 线合成子包 `kernel/internal/marketdata/kline`、在行情库里保存 K 线与复权因子的子包 `kernel/internal/marketdata/barstore`，内核访问历史行情的唯一入口 `kernel/internal/marketdata/history`，以及历史行情插件 [`plugins/baostock`](../../plugins/baostock/duohelm.toml)。

> **现状**：目前有契约、基础类型、内核契约表登记、K 线合成的纯计算、本地存储 `barstore`、历史行情入口 `history` 和历史行情插件 `plugins/baostock`。**没有实时行情插件实现**。`duohelm daemon` 创建了唯一的 `history.Client`，但**目前没有业务调用方**，所以运行中的内核不会调用历史契约；实时契约还没有任何调用代码。导入 `marketdata` 包的只有 `kline` 与 `barstore` 两个子包，它们互不导入，也都没有调用方。

## 职责与边界

- **负责**：
  - 统一实时行情与历史行情插件的接口、单位、时间标记与错误码约定；
  - 统一证券代码（只收沪深股票与 ETF）的唯一解析入口；
  - 快照、K 线、复权因子的内核类型与单条数据校验；
  - 在内核契约表登记两份契约（均为 1.0.0）；
  - 经 baostock 查询日线、5 分钟线、后复权因子（只开放沪市股票）、交易日历与沪深 300 名单（`plugins/baostock`，见下文）；
  - 用一只证券一天的快照合成 1 分钟 K 线，再合成 5、15、30、60 分钟 K 线（`kline` 子包，只做计算）；
  - 在行情库 `marketdata.db` 里保存和查询 1 分钟线、5 分钟历史线、日线与复权因子（`barstore` 子包）；
  - 作为内核调用历史契约的唯一入口：调用排队、按北京日期记录请求次数、达到每日上限前停止发送（`history` 子包，见“历史行情入口”）。
- **不负责**（均未实现）：
  - 实时行情插件；实时契约的订阅与调用；
  - proto 消息与 Go 类型之间的转换（由以后实际调用契约的代码负责，转换后必须调用 `Validate()`）；
  - “快照是否仍算实时价”的判断、发送缓冲、缺口补齐（只在契约里定了规则；`kline` 只列出缺哪些分钟）；
  - 把 `kline` 合成的结果写入 `barstore`；
  - 决定取哪些证券、日期和指数，注册定时任务，保存取到的数据（`history` 只负责调用）；
  - 日线合成、交易日历与调度（`kline` 不判断某天是不是交易日，不处理半天交易）；
  - 保存快照、成交额、15 / 30 / 60 分钟线和由 1 分钟合成的 5 分钟线，计算复权价，清理或删除旧数据。
- **网关不装行情插件**：网关有自己的契约表（[`gateway/internal/host/host.go`](../../gateway/internal/host/host.go)），只登记能转发的契约，行情契约不在其中，网关继续拒绝它们。

## 单一真相源（Source of Truth）

| 领域 | 真相源 |
| --- | --- |
| 实时契约：字段、单位、快照不能丢、积压超限、缺口补齐、生效与实时价、发送顺序、错误码 | [`realtime.proto`](../../proto/duohelm/marketdata/realtime/v1/realtime.proto) 的注释 |
| 历史契约：四个查询、请求次数、复权因子语义 | [`history.proto`](../../proto/duohelm/marketdata/history/v1/history.proto) 的注释 |
| baostock 插件：连接接管、次数与重登、转换与校验、错误映射、库检查 | [`session.py`](../../plugins/baostock/duohelm_baostock/session.py)、[`convert.py`](../../plugins/baostock/duohelm_baostock/convert.py)、[`service.py`](../../plugins/baostock/duohelm_baostock/service.py)、[`library.py`](../../plugins/baostock/duohelm_baostock/library.py) |
| 契约名常量与内核契约表 | [`kernel/internal/manifest/contracts.go`](../../kernel/internal/manifest/contracts.go)（`RealtimeMarketDataContract`、`HistoryMarketDataContract`、`KernelContracts`） |
| 证券代码、号段表与两种错误 | [`kernel/internal/marketdata/symbol.go`](../../kernel/internal/marketdata/symbol.go) |
| `Price`、`Interval`、`Snapshot`、`Bar`、`AdjustFactor` 与校验 | [`kernel/internal/marketdata/types.go`](../../kernel/internal/marketdata/types.go) |
| K 线合成：分钟归属与时间界限常量、缺口与时钟换算、1 分钟线、多周期 | [`kline/session.go`](../../kernel/internal/marketdata/kline/session.go)、[`kline/gaps.go`](../../kernel/internal/marketdata/kline/gaps.go)、[`kline/builder.go`](../../kernel/internal/marketdata/kline/builder.go)、[`kline/aggregate.go`](../../kernel/internal/marketdata/kline/aggregate.go)；调用方责任见 [`kline/doc.go`](../../kernel/internal/marketdata/kline/doc.go) |
| 行情库表结构 | [`0010_bars.sql`](../../kernel/internal/store/marketmigrations/0010_bars.sql) |
| 存取接口、标记含义与调用方约束 | [`barstore.go`](../../kernel/internal/marketdata/barstore/barstore.go)（包注释） |
| 写入规则与查询规则 | [`write.go`](../../kernel/internal/marketdata/barstore/write.go)、[`read.go`](../../kernel/internal/marketdata/barstore/read.go) |
| 历史行情入口：职责、调用方约定与已知限制 | [`history/doc.go`](../../kernel/internal/marketdata/history/doc.go)（包注释） |
| 排队、执行时限、错误分类与关闭；计数上限、预留与结算 | [`history/client.go`](../../kernel/internal/marketdata/history/client.go)、[`history/quota.go`](../../kernel/internal/marketdata/history/quota.go) |
| 请求计数表 | [`0020_history_request_usage.sql`](../../kernel/internal/store/marketmigrations/0020_history_request_usage.sql) |
| daemon 取连接的适配 | [`kernel/cmd/duohelm/history.go`](../../kernel/cmd/duohelm/history.go) |
| 生成代码 | `gen/go/duohelm/marketdata/`、`gen/python/duohelm/marketdata/`（只经 `task generate` 更新） |

两份契约各自定义消息，不共享公共 proto 包，可以各自升级版本；内核用 `marketdata` 的类型统一两边。

## 主运行时路径

当前会在运行中走到的路径只有插件启动时的契约协商：

1. `manifest.CheckCompatibility` 用 `KernelContracts()` 比对插件清单声明的契约；
2. 握手请求把内核契约表（含两份行情契约）发给插件，握手校验见 [插件进程托管引擎](plugin-supervisor.md)。

历史行情的调用路径（入口 → `supervisor.Manager.Conn` → 插件）已经装配进 daemon，但没有业务代码发起调用；`barstore` 只提供内核内部的存取接口，目前没有运行时调用方。

## 历史行情入口（`history`）

baostock 每天最多 5 万次请求、不能并发，超限会封 IP。内核里对历史契约的调用都经 `history.Client`；四个方法 `ListBars`、`ListAdjustFactors`、`ListCalendarDays`、`ListIndexConstituents` 与契约一一对应，用生成的请求与响应类型，响应原样返回（转换为内核类型并调用 `Validate()` 由使用它的功能负责）。

### 一次调用

1. 校验：请求不为空，`max_upstream_requests` 在 1 到 100 之间，否则返回 `ErrInvalidRequest`，不排队。
2. 排队：同一时刻只放行一个。等待期间响应调用方取消与入口关闭；放行后再检查一次。
3. 取连接（daemon 用不会等待的 `Manager.Conn`）。取不到就返回错误，**不计次数**。
4. 在一个行情库写事务里读时钟得到北京日期、读当天已用次数；`已用 + 本次上限` 超过每日上限返回 `ErrDailyLimit`、不写入，否则把本次上限记到当天并提交。
5. 提交成功后才发送（写事务此时已经结束）。从发送时起限时 3 分钟，不含排队时间；调用方更早的截止时间照常有效。限时经 `Clock` 的定时器实现：超时时取消请求，请求本身不带这个 3 分钟的 gRPC 截止时间。
6. 结算，然后放行下一个。

入口不自动重试，调用方每重试一次都重新走完以上步骤。

### 计数与结算

表 `history_request_usage`：`day`（北京日期 `YYYY-MM-DD`，固定 +08:00，主键）、`used`（当天已用次数，含尚未结算的预留，非负整数）。**每日上限 45,000 次**（给 5 万次留 5,000 次余量），**单次上限 100 次**，都是代码里的常量，不可配置。

| 结果 | 结算 |
| --- | --- |
| 成功，实际次数在 0 到本次上限之间 | 退回没有用掉的部分 |
| 成功，实际次数为负 | 不退回，返回 `ErrBadUsage`，不交出数据 |
| 成功，实际次数超过本次上限 | 补记超出部分（单次最多补每日上限），返回 `ErrBadUsage`，不交出数据 |
| 任何错误、超时、取消，或进程中途退出 | 不退回，按本次上限计算 |
| 结算写库失败 | 不退回，记警告日志；已取得的数据照常返回 |

结算只改预留时那一天的记录（跨午夜返回的调用不减少新一天的计数），不受调用方取消影响、单独限时 5 秒。读不到计数或读到负数时返回错误、不发送。次日恢复靠日期变化，不做定时清零，旧行保留。剩余次数放不下本次上限时直接拒绝，不替调用方缩小请求；更小的请求放得下仍可执行。预留在重启后仍在，依赖行情库的 `synchronous=FULL`。

### 错误

| 错误（`errors.Is`） | 含义 | 调用方怎么办 |
| --- | --- | --- |
| `ErrUnavailable` | 插件未启用、启动中、正在重启，或来源连不上、本次执行超时 | 退避后重试 |
| `ErrDailyLimit` | 当天剩余次数不够；`*DailyLimitError` 带日期、已用次数、上限和恢复时间（次日北京时间 0 点） | 次日再试 |
| `ErrInvalidRequest` | 请求为空或次数上限不合法 | 修正代码 |
| `ErrBadUsage` | 插件报告的次数违反契约 | 不重试，检查插件 |
| `ErrClosed` | 入口已关闭 | 停止 |

- 调用方自己取消或超时返回 ctx 的错误，不会报成 `ErrUnavailable`；入口关闭导致的中断返回 `ErrClosed`。
- 除这两种情况外，发送后的 `Unavailable`、`DeadlineExceeded`、`Canceled` 归为 `ErrUnavailable`；其他错误码保留原错误，`status.Code` 可识别。
- `RESOURCE_EXHAUSTED` 不会变成 `ErrDailyLimit`。它有两种来源：插件报告本次次数上限不够，或响应超过 gRPC 客户端默认的 4 MB 接收上限（契约只限制了 `ListBars` 的日期跨度，没有限制响应大小）。后者要缩小查询范围，只调大次数只会继续失败并白白消耗次数。
- 多个插件同时提供历史契约时，返回 `supervisor` 的冲突错误（不归为 `ErrUnavailable`），要由使用者停用多余的插件。

### 调用方约定与已知限制

- `max_upstream_requests` 按实际需要给出：失败的调用按它计算，来源长时间故障时给得过大会提前用完当天次数。失败后退避再重试。
- 重置时间没有向 baostock 核实：若来源按其他时间或滚动 24 小时计算，余量不一定够。0 点前发出、0 点后才到达来源的请求记在前一天。
- 内核看不到同一 IP 上其他程序或其他数据目录的用量，不要同时使用它们访问 baostock。
- 把系统时间调到第二天会得到新的额度，离线状态下无法可靠识别。
- 内核超时后插件里的旧请求可能还没停：插件必须自己串行执行、不超过单次上限，并且不在调用之外访问来源（`plugins/baostock` 已按此实现）。

### 停机与绕过检查

daemon 在断开网关之后、停用插件之前调用 `Close`：拒绝新调用、唤醒排队者、取消进行中的调用并等它结束；可重复调用，超时只记入停机错误。

`archtest` 的 `TestHistoryServiceHasSingleEntry` 扫描根模块非测试 Go 代码（入口包与 `gen/` 除外），禁止标识符 `NewHistoryServiceClient` 或 `HistoryService_` 开头的标识符、导入 `historyv1connect`、以 `/duohelm.marketdata.history.v1.` 开头的字符串字面量；只用请求与响应类型不受限制。运行时拼接的方法名、反射与独立模块不在检查范围内。`archtest` R40 禁止 `history` 依赖 `supervisor` 与 `scheduler`。

## baostock 历史行情插件

`plugins/baostock`（插件 ID `cn.duohelm.marketdata.baostock`）实现 `HistoryService` 的四个方法，用匿名账号访问 `public-api.baostock.com:10030`，不读任何密钥。依赖库用 `==` 固定为 `baostock==0.9.4`。

安装：`uv sync --frozen --directory plugins/baostock`。内核不自动建环境：直接用仓库的 `plugins/` 启动 daemon 而没有执行这条命令时，本插件显示 `failed`，不影响其他插件。发布包不带本插件。

### 连接、串行与请求次数

- 不改写库的协议代码，只把 `SocketUtil.connect` 换成插件自己的实现，给连接套一层守卫：库每条消息调用一次 `send`（登录、翻页都算一次请求），守卫在发送前检查上限并计数；建立连接时限 15 秒，从发送到收完一次响应共 60 秒，期间每 0.5 秒检查 RPC 是否已取消。
- 库会吞异常，每次库调用返回后先看守卫记下的原因，再看库的错误码。翻页停在满页（一页 2000 行）上按“结果不完整”处理：下一页在库内解码失败时 `next()` 返回 `False`，错误码仍是成功。结果行数恰为 2000 的整数倍时，库会多请求一次空页（计入次数），空页把当页数据换成空列表，查询正常成功（按 0.9.4 源码和本机假服务端核对；没有在真实服务上试过超过 2000 行的翻页）。
- 四个方法共用一把锁，同一时刻只有一个在访问来源；最多接纳 4 个（1 个执行、3 个等待），超出立即返回 `UNAVAILABLE`。
- 登录状态跨调用保留。沿用的会话返回“未登录”或连接已断时，丢弃已读内容，重新登录一次并从第一页重来，全部计入同一个上限。刚登录就失败、响应超时的不重试。
- 发出请求后的超时、取消、断开会关闭连接；退出时只断开连接，不调用库的 `logout()`。
- 任何情况下发出的请求都不超过 `max_upstream_requests`；不够时返回 `RESOURCE_EXHAUSTED`，不返回部分数据。

### 失败时的次数

契约没有定义失败时的回报方式，插件只把已用次数写进日志。内核的请求入口 `history.Client` 在调用前按 `max_upstream_requests` 预扣，成功后按响应的 `upstream_requests` 退回差额，没有成功的调用一律不退回，所以失败与重试的请求不会漏计（见上文“计数与结算”）。

插件不做跨调用的每日上限。上限应按查询的实际需要给，不要一律给很大的值。实测冷启动查一次是 2 次请求（登录 + 一页），之后每页 1 次：日线 366 天、复权因子、2000 天以内的交易日历、沪深 300 都是一页；5 分钟线每个交易日 48 行，一页约 41 个交易日，查满 366 天约 6 页。

### 错误与校验

| 情况 | gRPC 状态 |
| --- | --- |
| 参数不合法、来源不支持该品种、未开放的查询（ETF 与深市股票的复权因子） | `INVALID_ARGUMENT` |
| 连不上、断开、超时、来源的网络类错误码、排队已满 | `UNAVAILABLE` |
| 次数用完 | `RESOURCE_EXHAUSTED` |
| 返回内容无法解析或校验不过、库加载失败、其他来源错误码 | `INTERNAL` |

来源返回的列名、代码、日期范围、顺序、价格关系任一不合要求就整次失败，不跳过坏行；来源偶尔一行坏数据会让整个查询报错。沪深 300 名单必须恰好 300 只、不重复、更新日期一致。

### 空结果与“无交易”认定

成功的空结果只表示来源成功答复并读完了所有页、请求区间内没有可返回的数据（没有行，或全部是停牌日）。契约没有停牌日期字段，停牌日一律不返回。

**空结果不等于“当天无交易”**：插件分不清停牌和“数据还没发布”。内核侧后续的历史更新（**尚未实现**）必须按下面处理，日线和 5 分钟线分开判断，每只证券只看自己的数据：

1. 每次更新从该证券本地最后一根 K 线所在日期（含当天）查到今天，按日期覆盖写入。
2. 只有同一轮成功查过 D 日，且该证券自己返回了比 D 更晚日期的 K 线，才认定 D 日无交易。
3. 其余都是未知：保持“待查”，不记为无交易，也不记为已查完。
4. 不因为某一只证券没有新数据就当晚反复重查。
5. 待查超过 366 天时分段查，各段都成功才能按第 2 条认定，任何一段失败就都保持待查。

这套规则假定来源对同一只证券按日期先后发布；若先发布较晚日期、再补较早日期，较早那天会被误认定为无交易。

### 来源核对结论

2027-01-01 用 `baostock` 0.9.4 经插件会话层连真实服务核对（只记录结论，不保存数据）：

| 编号 | 结论 |
| --- | --- |
| S1 成交量单位 | 日线与 5 分钟线都是股（ETF 为份）：成交额 / 成交量落在当日价格区间内。 |
| S2 时间标记 | 5 分钟线标记结束时刻，`09:35` 至 `15:00` 共 48 根；首根开盘价等于日线开盘价，末根收盘价等于日线收盘价，开、收盘集合竞价在首末两根。 |
| S3 复权因子 | `backAdjustFactor` 是累计后复权因子，换查询起始日期值不变；只以沪市的 600000 核对，自上市起从 1 开始（深市股票的基数没有核对、没有结论，查询未开放）；除权除息日当天起生效（比值等于前一日收盘价 / 当日前收盘价）。**ETF 不一定成立**：159919 的首个因子是 0.43858，而当日价格给出的分红比值约 1.033，基数不是 1。 |
| S4 停牌 | 停牌日日线：价格填前收盘价，`volume` 为空串，`tradestatus` 为 0。5 分钟线：48 根全部为 0，`volume` 是 `"0"`。盘中临时停牌的那几根价格非零、量为 0，按正常 K 线返回。 |
| S5 盘后定价 | 科创板：日线量**计入**盘后定价成交，5 分钟线**不计入**（688981 单日差额对应的成交额恰好是差额股数 × 收盘价）。创业板：日线量和 5 分钟线都**不计入**（300059 在 2026-12-31 的日线量与 48 根合计都是 154,656,742 股，按手取整后等于行情网站 15:00 的累计量；当天盘后另有 92,500 股，没有出现在任何一边；只核对了这一天，此前抽查的 15 个股票日里两边也只差几十股）。两个板块口径不同，不能假设日线量都含盘后成交。 |

ETF：日线和 5 分钟线用 510300、159915 核对通过，已开放。复权因子虽能取到数据（510300、159919），但 159919 的基数不符合契约“首个事件之前按 1 处理”，**所有 ETF 的复权因子查询返回 `INVALID_ARGUMENT`**。ETF 只核对了 510300、159915 这两只股票 ETF 的日线和 5 分钟线，货币、债券、黄金、跨境等其他类型没有核对；来源若不收录某一类，可能返回成功的空结果。

深市股票（0、30 开头）的复权因子基数没有核对，`ListAdjustFactors` 同样返回 `INVALID_ARGUMENT`、不访问来源；日线和 5 分钟线不受影响。内核对失败的调用按 `max_upstream_requests` 扣减，以后的历史更新应跳过上述未开放的查询。

## 本地存储（`barstore`）

`barstore.New(market)` 绑定到 `store.OpenMarket` 打开的行情库。写入经 `Market.WithWriteTx`，读取走只读连接池。它不读系统时间、不联网、不写审计、不发事件。

### 表与来源

| 表 | 内容 | 主键 |
| --- | --- | --- |
| `bar_1m` | 1 分钟线，长期保存，每根带标记；更大周期由它合成，不保存 | 证券代码、开始时刻 |
| `bar_5m_history` | baostock 的 5 分钟历史线（与由 1 分钟合成的 5 分钟线来源不同） | 证券代码、开始时刻 |
| `bar_1d` | 日线 | 证券代码、交易日 |
| `adjust_factor` | 复权因子 | 证券代码、除权除息日 |

开始时刻存 Unix 纳秒，分钟线的交易日是它在 +08:00 下的日期，不另存一列；日期存 `YYYY-MM-DD` 文本；价格单位 0.0001 元、复权因子单位 1e-8，都是整数。表声明为 `STRICT`，类型错误在库里就被拒绝；`CHECK` 只兜底标记取值、最低价与因子大于 0、成交量不为负。

### 标记的含义

- 标记只有“盘中自算”（`StatusComputed`）和“已校正”（`StatusCorrected`，取自行情源的 K 线查询接口）两种。它只说明**这一根**的值从哪里来，不说明当天是否已经做完收盘校正；盘中用接口补回的缺失分钟也标为已校正。
- 存储层不判断一分钟是否走完、是否因断线而不完整。调用方只能写入已走完且完整的 K 线，否则缺口会被当成已有数据。
- 已校正的一天里原本没有的分钟，之后再写自算值会新增一行。收盘校正开始后，调用方不得再写当天的自算数据。

### 写入规则

- `PutMinuteBars`（只收 1 分钟线）、`PutHistoryBars`（只收 5 分钟线和日线）、`PutAdjustFactors`：一次调用一个事务，全部生效或全不生效。先校验整批：任何一条不合规、主键重复、超过 20,000 条，或分钟线日期超出 Unix 纳秒可表示的范围，返回 `ErrInvalid`，一条都不写入。空批次直接成功。
- 主键相同时以新值覆盖，唯一的例外是**已校正的 1 分钟线不会被自算值覆盖**（保留原数据，不报错）；这个条件写在写入语句的冲突子句里。
- `ReplaceMinuteDay`：在一个事务里删除某证券某天的全部 1 分钟线再写入新的一批，全部标为已校正；新一批里没有的分钟被删除。空批次返回 `ErrInvalid`。数据是否完整由调用方检查，1 分钟历史删掉后补不回来。

### 查询规则

- `Range` 的 `From`、`To` 两端都包含，零值表示这一侧不限；`Last` 大于 0 时取范围内最近的若干条。`Last` 为 0 时起止日期都必须给出。结果按时间升序，开始时刻为 +08:00，日线开始时刻为零值。
- 区间起点当天或之前最近的复权因子用 `Range{Symbol: s, To: 起点, Last: 1}` 取得。
- 没有数据返回空切片和 `nil` 错误。`HistoryBars` 对 5 分钟和日以外的周期返回 `ErrInvalid`。
- 每次查询只用一条 `SELECT`，不会读到替换了一半的一天。

## K 线合成

`kline.Builder` 只负责一只证券的一个交易日：`Resume` / `Interrupt` 报告能否收到行情，`Add` 接收快照，`Bars` / `TakeClosed` / `Gaps` 取结果；`kline.Aggregate` 由 1 分钟线合成更大周期。它不读写库、不联网、不读系统时间、不启动协程。

### 两个时钟

**来源时刻**是 `Snapshot.Time()`，决定快照归入哪一分钟。**本机时刻**是快照的收到时刻、`Resume` / `Interrupt` 的 `at` 和各方法的 `now`，它们必须来自同一个时钟。两者不直接比较。

缺口记本机时刻，查询时换算到来源时钟。“时差”= 收到时刻 − 来源时刻，只取自已接受、有最新价且带来源时刻的快照（交易时段外的也算），按收到分钟各留最小值。缺口起点取本分钟的时差，没有则先向前找再向后找；终点相反。

| 边界 | 换算后的来源时刻 |
| --- | --- |
| 起点 | 本机起点 − max(0, 时差) |
| 终点 | 本机终点 + max(0, −时差) + 3 秒 |
| 没有任何时差记录 | 两端各向外扩 60 秒 |
| 接受过的快照全都没有来源时刻 | 本机时刻即来源时刻：起点不变，终点 + 3 秒 |

换算有两个前提：本机偏慢时，终点所用的那一分钟里至少有一份快照延迟不超过 3 秒；系统校时不能恰好发生在缺口与它所用的时差记录之间。本机偏快时起点前移、终点不前移，恢复后会多标与偏差等长的一段，也会提早判为走完。

### 分钟归属与计算

一天 240 个位置：09:30 至 11:29、13:00 至 14:59（+08:00），左闭右开。

| 来源时刻 | 归入 |
| --- | --- |
| 早于 09:25:00 | 忽略 |
| [09:25, 09:30) | 09:30（开盘集合竞价） |
| [11:30, 13:00) | 11:29 |
| [15:00, 15:05) | 14:59（收盘集合竞价） |
| 15:05 及以后 | 忽略（盘后固定价格成交不计入） |

- 有没有成交按有没有最新价判断。没有最新价的快照和时段外的快照不参与计算。
- 当天第一根（09:30，或从 09:25 起到该分钟最早一份快照之间没有缺口的首个有成交分钟）开盘价用来源时刻最早那份快照的当天开盘价，高低价包含它，成交量从 0 减起。其他分钟的开盘价是本分钟最早一份的最新价，成交量是本分钟末份累计量减前一个有快照分钟的末份累计量。
- 结果与 `Add` 的调用顺序无关，唯一例外是来源时刻和累计量都相同而价格不同的快照。
- 整分钟没有快照：前面有价格且其间没有缺口时补一根平线（开高低收等于前收，量 0）；首笔成交前不补；有缺口不补并列入 `Gaps`。

### 缺口与连续性

- 第一次 `Resume` 之前（从当天零点起）和每次中断到恢复之间是缺口；尚未恢复的缺口没有终点。只有碰到某分钟接收窗口的缺口才有效（09:30 的窗口从 09:25 起；11:29 与 14:59 的窗口延后 60 秒）。被碰到的分钟有快照则标 `Incomplete`，没有则列入 `Gaps`。
- 两份快照是否连续只看来源时刻和换算后的缺口，不看到达先后：缺口在两者之间、或任一份落在缺口内部就不连续。时刻等于缺口起点算缺口之前，等于终点算缺口之后。不连续时本分钟的成交量只算自己末份减首份，并标 `Incomplete`。
- 累计量回退：成交量不为负。本分钟最小值小于前一个有快照分钟的末值时两个分钟都标 `Incomplete`；本分钟首份大于最小值或末份小于最大值时标本分钟。

### 拒收的快照

`Add` 依次检查证券、校验、连接状态、来源时刻是否比收到时刻晚超过 1 分钟、日期、有无最新价。证券不符不留记录；其余拒收由 `Builder` 自己记录，被拒收的价格、累计量和时差不参与计算。

- 来源时刻在当天：在来源时刻记一个瞬间缺口（不换算）。没有最新价的快照只记这一处。
- 收到时刻在当天（没有最新价的除外）：把收到时刻前 3 秒记为本机时间缺口，按上面的规则换算。
- 来源日期早于当天、或没有最新价：只在当天已有成交之后才算（前者比收到时刻，后者比来源时刻）。
- 两个时刻都不在当天：没有可标的分钟，错误可用 `errors.Is` 认出 `ErrUnlocated`。

### 走完与交付

已接受后面分钟的有成交快照，或 `now` 到达分钟结束后 3 秒（11:29、14:59 为 60 秒）即走完。有快照的分钟一律由 `Bars` 返回，即使本机偏慢使它晚于 `now`。走完后迟到的快照会改写结果，`TakeClosed` 只返回新走完或有变化的，取走即视为已交付。已交付的平线可能因更早的中断、换算变化或迟到的异常快照而撤销：它从 `Bars` 消失并出现在 `Gaps` 里。**`Gaps` 是判断缺口的唯一依据**。

### 多周期

`Aggregate` 只接受 5、15、30、60 分钟，输入是同一证券按时间严格升序的 1 分钟线，可跨天；不合要求返回错误且没有部分结果。周期按上午、下午各自开盘对齐，不跨午休（60 分钟线开始于 09:30、10:30、13:00、14:00），开始时刻恒为周期起点。本该走完的分钟缺失或成员不完整时标 `Incomplete`。输入里没有“首笔成交前没有 K 线”的信息，首笔晚于 09:30 的证券第一个周期会标为不完整。

## 状态转换

实时订阅里，**连接状态**和**代码是否生效**是两件事：

- 连接状态（连接中 / 已连接 / 已中断）只描述连接本身。“已连接”只表示可以发订阅请求，不代表订阅完成。
- 代码是否生效看它是否在某个已连接连接的 `live_symbols` 里；分配到连接（`assigned_symbols`）不算生效。
- 代码离开 `live_symbols` 后，之前的快照立即不再算实时价；重新生效后要收到新快照才恢复。
- 订阅已发出、尚未生效时从当前连接收到的行情先暂存，生效状态发出后再发；始终没有生效的，按缺口处理。

各状态的约定、生效判据与状态和快照的先后顺序以 [`realtime.proto`](../../proto/duohelm/marketdata/realtime/v1/realtime.proto) 的注释为准。

## 重要约束

- 证券代码只接受 `600000.SH` 形式，不自动纠正；品种由交易所与代码前三位共同决定，不在号段表里一律拒绝。号段表尚未与交易所公布的代码段文件核对。
- 价格是 0.0001 元的整数（未复权），成交量单位是股 / 份。
- 分钟 K 线用开始时刻标记；快照属于哪一分钟以来源时刻为准，没有时用收到时刻（Go 侧 `Snapshot.Time()`）。
- 分钟线开始时刻必须是 +08:00 的整分钟，UTC 时刻会被拒绝。
- `marketdata` 的非测试代码只依赖标准库与 `scheduler/civil`（目前没有 `archtest` 规则锁定这一点，由评审把关）。
- `barstore` 只依赖标准库、`store`、`marketdata` 与 `scheduler/civil`（`archtest` R39）。
- `history` 除 `clock.go` 外不直接读取系统时间（`TestNoDirectSystemTimeOutsideClockFile`）。
- 号段表只应增加号段：删除号段后无法再构造该号段的 `Symbol`，旧数据仍在库里但读不出来，恢复号段后可以重新读出。
- 行情库不清理旧数据；`0010_bars.sql`、`0020_history_request_usage.sql` 合入后只能用新迁移调整表结构，应用过它的行情库会被不认识它的旧内核拒绝打开。
- 两份契约只追加字段，不改号、不删字段（`task buf:breaking`）。
- 历史来源的核对结论见上文“来源核对结论”（仅 baostock）；快照累计量是否包含盘后量、订阅答复方式等尚未核实，由各插件用真实返回核对。

## 失败与兼容行为

- `ParseSymbol` / `NewSymbol`：写法不对返回 `ErrInvalidSymbol`；格式正确但不支持（含北交所、B 股、指数、LOF、REITs）返回 `ErrUnsupportedSecurity`。
- `Validate()` 只报错、不修正数据。
- `barstore` 的错误用 `errors.Is` 区分：`ErrInvalid`（参数或数据不合规，没有任何写入；查询参数不合规也是它）、`ErrCorrupt`（读到的行无法还原成合法数据，整次查询失败、不跳过该行）；其他错误（库已关闭、`ctx` 取消、磁盘错误）包装后返回，写入时能认出 `store.ErrClosed`。只有落在查询条件内的行会被读出和校验。
- **快照不能丢**：插件不得抽样、合并或丢弃；等待发送的消息积压超限时以 `DATA_LOSS` 结束整条流。调用方重新订阅并补齐缺口，规则见 [`realtime.proto`](../../proto/duohelm/marketdata/realtime/v1/realtime.proto)。
- 订阅流上一次不合法或超容量的更新会结束整条流，全部订阅失效。
- 插件要求 `^1.1` 时被内核判为不兼容。

上述发送、积压与订阅行为目前只是契约约定，没有实现也没有行为测试。

## 验证命令

```sh
go test ./kernel/internal/marketdata/... ./kernel/internal/manifest/ ./kernel/internal/supervisor/
go test ./kernel/internal/store/ ./kernel/archtest/
go test ./kernel/cmd/duohelm/ -run 'History'
uv run --frozen --directory sdk/python pytest -q tests/test_smoke.py ../../plugins/baostock/tests
task py:check-baostock
task buf:lint
task buf:breaking
task generate:check
```
