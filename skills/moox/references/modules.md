# 各模块怎么用（Agent 日常管理速查）

每个模块列出：做什么、在哪台机器、常用命令、细节文档。管理台上的操作和各模块的主要操作都有专用命令；
没有专用命令的底层接口才用 `moox-cli gateway call`，请求写法见 [`api-recipes.md`](api-recipes.md)。
命令都在产物包（或仓库）根目录执行，默认读取当前目录的 `moox.toml`（`--file` 指定），不需要手工建隧道或设置环境变量。
交易模块已支持现货、永续多市场执行与人工下单，`trade …` 命令覆盖查询与写操作（写操作默认只预览，`--yes` 才执行；实盘账户上的写操作（下单、撤单、清仓、暂停恢复、改设置、改杠杆）执行前要先得到用户在对话里的明确同意，模拟账户可以直接做）；实盘前须先跑测试网冒烟，币安统一账户的现货买单资金来源等要等用户本人小额实测（`docs/模块/交易.md` 第 12 节）。

**通用约定**

- 删除、重启、改防火墙、切换线上版本这类破坏性命令，不带 `--yes` 只预览（输出 `preview: true` 的 JSON），把预览给用户确认后再加 `--yes`。
- 命令输出是 JSON；业务失败（`ret_info.code` 非 0）时退出码非 0。
- 每个命令的 `--help` 写明对应的接口；字段多的写操作可以用 `--data @文件` 给出完整请求，各参数优先于它。
- 按空间隔离的命令都要写 `--space-id`，没有默认空间，漏写直接报错。

## 模块一览

| 模块 | 组件 | 默认在哪 | 本篇小节 / 专门文档 |
| --- | --- | --- | --- |
| 管理后台与管理台 | `admin`（页面内嵌其中） | 控制机 | 管理后台与管理台、[`infra-ops.md`](infra-ops.md) |
| 采集 | `collector`、`collector-stream`、云函数 | 控制机、交易机、腾讯云 SCF | 采集、[`collector.md`](collector.md) |
| 存储 | `storage-primary`、`storage-view` | 存储机 | 存储、[`storage.md`](storage.md) |
| 因子 | `factor-mgr`、因子引擎 | 控制机、因子机 | 因子、[`factor-dsl.md`](factor-dsl.md) |
| 策略 | `strategy` | 控制机 | 策略、[`strategy-dsl.md`](strategy-dsl.md) |
| 交易 | `trade` | 交易机 | 交易、[`trade.md`](trade.md) |
| 监控 | `monitor` | 控制机 | 监控、[`monitor-attention.md`](monitor-attention.md) |
| 日志中心 | `logcenter` | 控制机 | 日志中心、[`logs-query.md`](logs-query.md) |
| 归档 | `archive-mgr`、归档 Worker | 控制机、因子机 | 归档、[`archive.md`](archive.md) |
| 网关、事件总线、出口代理 | `host-gateway`、`eventbus`、`egress-proxy` | 每台主机、存储机、交易机 | 网关与接入、[`infra-ops.md`](infra-ops.md) |
| 主机代理 | `host-agent` | 每台主机 | [`host-agent.md`](host-agent.md) |
| 命令行 | `moox-cli` | 操作电脑 | [`command-index.md`](command-index.md) |

实际装在哪台主机以 `moox.toml` 的 `[deployments]` 为准（`host deployments` 查看）。

## 数据模型（先理解这几个词）

| 概念 | 含义 |
| --- | --- |
| Space（空间） | 一组相互隔离的业务数据，默认有 `crypto`（加密货币）、`stockcn`（A 股，默认停用）等 |
| DataSource（数据来源） | 一个上游，如币安现货、币安合约、OKX 永续 |
| Subject（标的） | 空间里的对象，如 `BTC-USDT`；Tag（标签）是一组标的，采集任务按标签选标的 |
| Dataset（数据集） | 某来源的一类数据（某频率的 K 线、因子结果等），存在 Storage 主服务（storage-primary）的 Pebble 库里 |
| Field / 列 | 数据集的字段；因子结果是结果数据集的列 |
| View | 面向查询的宽表，由 Storage 异步构建，可重建 |

## 管理后台与管理台

- **做什么**：登录认证、主机与部署登记、密钥与证书、网页终端；浏览器唯一入口，HTTPS `9527`，只用 MooX 自签的内部证书。
- **菜单**：首页、数据采集、因子计算、策略管理、交易管理（模拟、测试、实盘账户与下架名单）、数据归档、资源与运维（监控告警、服务管理、主机工作台、日志中心）、系统设置（空间管理、密钥管理）。
- **登录**：单用户；同一用户名加来源 IP 连续失败 5 次锁定 15 分钟；会话默认 24 小时，Admin 重启（含发布）后要重新登录。
- **注意**：浏览器提示证书不受信任时按 [`install.md`](install.md) 第 5 节让用户自己信任 CA；密码与密钥由用户在页面里填，Agent 不代填。

## 采集

- **做什么**：按采集任务定时拉取或经 WebSocket 推送 K 线，写入 Storage；巡检缺口、补采、K 线合成（重采样）、每小时同步交易所标的。
- **在哪**：Collector 在管理台机，代码包与云函数也由它管理（没有单独的云函数进程）；`collector-stream`（WS 推送与本地执行端）在交易机；可选的腾讯云 SCF 函数按地域部署。
- **常用**：

```bash
./bin/moox-cli collector status --space-id crypto                     # 总体健康、各数据集巡检进度与缺口
./bin/moox-cli collector task list|show|update|disable|inventory --space-id <空间>   # 任务查询、改名与启停
./bin/moox-cli collector task create --help                           # 新建 K 线采集任务
# 币安永续 5m/15m/30m/1h/1d 可选 funding_rate、funding_count（拒绝 ingest=scf），Binance / OKX 永续均可选 premium_index、mark_basis（拒绝 ingest=stream）以及 open_interest、oi_value、ls_account_ratio、top_ls_account_ratio、top_ls_position_ratio（仅支持 --ingest local，币安 REST 限近 30 天、OKX 限约 1440 根）：
# --output-field 会替换默认字段，要把默认字段一起列出，例如 --output-field open,high,low,close,volume,quote_volume,trade_num,funding_rate,premium_index,mark_basis,open_interest,oi_value,ls_account_ratio --ingest local；建完用 ingest-mode get 确认
# 股票任务（A 股、港股、美股）不传 --output-field 时按市场默认输出完整基础行情字段；若要加选附加字段（如 A 股日线的复权/行业/财务/公告等），用 --output-field 把基础字段和所需附加字段一起列出（先查 collector data-type list）
# 合成任务：先 collector resample preview --space-id <空间> --source-task-id <源任务> --target-frequency 1h@15m 看能否合成（支持 epoch_utc 日内 K 线偏移），再
# collector task create --space-id <空间> --name "<名称>" --source-task-id <源任务> --frequency 1h@15m（不带 --tag-id；标的、源参数跟源任务走；
# 不给 --output-field 就输出合成的全部可合成列——含规则表内已登记的 funding_rate、funding_count、premium_index、mark_basis、open_interest、oi_value、ls_account_ratio、top_ls_account_ratio、top_ls_position_ratio，其余未登记的附加字段不合成）；要历史数据再用 collector resample backfill
./bin/moox-cli collector kline check|backfill|backfill-list|backfill-status --space-id <空间> ...   # 检查、补采与查看补采作业
./bin/moox-cli collector kline backfill-cancel|backfill-retry --space-id <空间> ...     # 取消补采作业；重试失败的分块
./bin/moox-cli collector kline absences-clear --space-id <空间> ...    # 行情源后来补上数据时清除“行情源本来没有”的确认
./bin/moox-cli collector resample preview|backfill|jobs|show|cancel --space-id <空间> ...    # 历史 K 线合成
./bin/moox-cli collector subjects exclude|unexclude|exclusions|sync|status|listers
./bin/moox-cli collector ingest-mode get|set                          # 采集方式 stream / scf / local（set --ingest ...，没有 --force）
./bin/moox-cli collector fetch-plan show|pause|resume|trigger --space-id <空间>  # 查看、暂停、恢复或手动触发整个空间的采集计划（pause 默认只预览，--yes 才执行）
./bin/moox-cli collector data-type list                               # 可采集的数据类型、频率与输出字段
```

- 删除任务与结果不可恢复：`collector task delete`、`delete-result` 默认只预览，`--yes` 才执行。
- Storage 数据被清空后，要让采集重新登记序列快照并重置补采状态：`collector fetch-plan reregister --space-id <空间> --yes`（只清了 Storage、保留了 Collector 库时的必做步骤，见 [`fresh-deploy.md`](fresh-deploy.md)）。
- 云函数由 Collector 的对账器按采集计划自动建、自动修，不需要手工创建或部署：`collector function package`（构建代码包）、`upload`（构建或使用现成的包并只上传，落后的函数自动升级）、
  `list`（现场读回计划里的函数与期望比对，`--drift` 只看不一致的；本空间命名空间 `moox-<空间>-plan` 里不在计划中的函数单列为计划外，定时器已被停掉）、`delete`（按名字或前缀删函数，只在本空间的命名空间里找，默认只预览；`--namespace`、`--region` 只删这个命名空间、地域里的；计划里的函数删掉后下一轮重建）、
  `probe-egress`（取各采集函数此刻的公网出口 IP）、`inspect|attach-vpc|invoke`（直调腾讯云 SCF 检查网络配置、绑定 VPC 子网或直接调用函数）。
- 代码包：`collector package list|delete`；可用地域是编在二进制里的静态表（`packages/tencentenv`），没有命令也没有接口。云配置全系统只有 `moox.toml` 的 `[scf_plan.cloud_account]` 那一份（账号 ID、密钥 ID、COS 地域与桶），改完重新部署 Collector 生效，没有接口也没有页面能改；换账号或换 COS 桶、地域后要手工 `collector function upload` 上传一次代码包。
  换过云账号之后，旧账号下建的函数 Collector 管不到，`collector function delete` 也删不到，可先用 `collector function inspect --region <地域> --namespace moox-<空间>-plan --function <函数名>` 核对或到腾讯云控制台手工删。完整采集运维见 [`collector.md`](collector.md)。
- **币安股票类永续**（股票、ETF、商品的 U 本位永续，如 ANUU-USDT）：自动标签 `binance_tradfi_swap`（`sync.contract_type=tradfi`）只登记标的，别直接绑任务。要采哪几个就建手工标签，属性必须有 `market_type=swap`、`sync.source=binance`，用 `metadata tag members --add` 加标的，再绑任务。其他币安永续标签不写 `sync.contract_type` 时不含它们。
- **OKX 行情**（crypto，内置数据源，但没有默认标签与任务）：先建自动标签，再按标签建任务。标签属性 `market_type` 写 `spot` 或 `swap`、`sync.source=okx`、`sync.exclude_categories=non_crypto,stablecoin`（去掉股票、商品合约与稳定币），例如

```bash
./bin/moox-cli metadata tag upsert --space-id crypto --tag-id okx_swap --create-only --data '{"tag":{"tag_name":"OKX永续","mode":"auto","attributes":{"market_type":"swap","sync.source":"okx","sync.cron":"19 * * * *","sync.timezone":"UTC","sync.exclude_categories":"non_crypto,stablecoin"}}}'
./bin/moox-cli collector subjects sync --space-id crypto --tag-id okx_swap   # 立即同步一次，核对成员数（2026-12-05 加密永续约 290 个）
./bin/moox-cli collector task create --space-id crypto --name "OKX永续1分钟" --tag-id okx_swap --frequency 1m
```

  - 细分类 `stocks`、`commodities`、`forex`、`bonds` 只在 OKX 确实有这类产品时才能写，否则标签同步每次都失败（2026-12-05 没有外汇、债券）；普通费率组里的稳定币（USD1、USDS 等）分类认不出来，写进 `sync.exclude_bases`。
  - 支持 1m、5m、15m、30m、1h、1d 推送，1w、1M 只能走 REST。OKX 不给成交笔数，`trade_num` 为空；资金费率选不了；永续支持 `premium_index`、`mark_basis`（须用 `--ingest local` 或 `scf`）以及 `open_interest`、`oi_value`、`ls_account_ratio`、`top_ls_account_ratio`、`top_ls_position_ratio`（须用 `--ingest local`）。任务名用不超过 10 个字的中文（结果数据集直接用它作显示名；太长时显示名是“采集结果”加 6 位摘要，不好认）。
  - 币安、OKX 的同品种任务互不影响：各自的计划项（`stream-crypto-okx-swap`）、云函数、补采函数与交易状态检测（OKX 每小时第 27 分）。
- 附加字段（K 线行情之外的可选列：加密永续的 `funding_rate`、`funding_count`、`premium_index`、`mark_basis`、`open_interest`、`oi_value`、`ls_account_ratio`、`top_ls_account_ratio`、`top_ls_position_ratio`，A 股日线的复权因子、申万行业、财务）只能在建任务时用 `--output-field` 选全，任务建好后只能减少、不能新增；`collector data-type list` 中 `kline` 的 `extra_fields` 列出每个字段适用的市场、品种和频率。A 股日线的完整步骤见 [`ashare-daily.md`](ashare-daily.md)。
- **东方财富限流**：控制机上 Collector 直连东方财富（A 股标的列表、美股交易所对照）默认每秒 2 个请求、顺序发出；连续 5 次传输层失败或一次 429、403 就对该主机冷却（首次 10 分钟，翻倍，最长 60 分钟），期间不发请求，结束后自动探测恢复；push2 单独冷却会回退 push2test、不告警，push2 与 push2test 都冷却才上报关注项 `attention:collector:eastmoney_cooling_down`。被限流后等冷却结束，不要手工狂打、不要重启 Collector；**禁止在生产主机上跑没有上限的临时脚本访问东方财富**，实测用临时云函数（南京出口）并设请求总数上限，或写进 Collector 复用限流器；一次性探测也要总请求数硬上限、每秒不超过 1～2 个、连续失败 3 次立即停止（`docs/模块/采集.md` 第 6a 节）。
- **补历史遇东方财富断连**：补齐分块在某个补采函数上连续 3 块断连，这个函数冷却（10 分钟起，翻倍，最长 2 小时），配了 `backfill_region` 的空间平时只用它，它冷却时分块转到市场的其他直达地域接着补，冷却到期只放一块探测；`collector status` 的补齐说明显示“补采暂停，HH:MM 再试”时什么都不用做，不要手工 `backfill-retry`，等不及可 `collector history-seed skip` 放行（`docs/模块/采集.md` 第 3b 节“补采函数冷却”）。港股 5m 的补历史和较早的缺口由通达信补（补采候选链 `backfill_providers`，补历史 299 天），平时碰不到东方财富断连；终点在最近 60 分钟内的缺口和 16:15 整天重取仍走东方财富，它们断连同样会让补采函数冷却、连带暂停通达信的补历史分块，过一阵自行恢复（第 4c 节）。
- 长历史导入：[`initial-import.md`](initial-import.md)。取 K 线数据：[`data-query.md`](data-query.md)。

## 存储（Storage）

- **做什么**：storage-primary 管元数据目录（SQLite）和字段级事实（Pebble，含周期账本、保留期清理，完成事件跟随变更日志转发）；storage-view 管可重建的 View：每个数据集恰好一个查询索引（时序 DuckDB、记录 Bleve），随数据集建删，按数据集 ID 寻址。
- **在哪**：存储机，两个角色同机。数据集建好即可写入，不需要激活。
- **常用**：
  - 元数据：`metadata source|dataset list|show|create|update|delete`（列与标的用 `metadata dataset columns|add-column|subjects`）、`metadata subject list|show|upsert|resolve`、`metadata tag list|show|upsert|delete|list-members|member-status|members|clone`；种子导入 `metadata apply`。
  - 读数据：`data kline get`、`data rows export|count`、`data view query|state|wait-applied`、`data records search`。
  - 维护：`storage repair-view|migrate-metadata|export-tag-history|import-tag-history|derive-tag-history`
    （经 SSH 在存储机上执行，写类命令不带 `--yes` 只预览；见 [`cli-operations.md`](cli-operations.md)、[`view-catchup.md`](view-catchup.md)）。
- **其他**：`metadata spaces` 列出一份种子文件里可导入的业务空间。
- **注意**：新建数据集（即新建 View）、加标的、调大 `view_rows_per_series` 都会增加存储机内存，按 [`storage.md`](storage.md) 估算并提醒用户。保留期等配置改在 `moox.toml` 后要重新部署对应主机才生效（`setup deploy --host <主机>`）。
- 协议与命名规则：[`protocol.md`](protocol.md)。

## 因子

- **做什么**：用 YAML 表达式定义因子，按计算任务（源数据集 + 频率 → 结果数据集）在每个采集周期增量计算；支持历史补算和 Rust 写的 wasm 自定义算子。
- **在哪**：因子管理（factor-mgr）在管理台机；因子引擎在因子机（systemd 用户服务），另在本机 `11423` 上提供 EngineControl 服务，只给策略回放的“因子现算”调用（经因子机主机网关的反向中转，不需要另开端口）。
- **常用**：写因子与转换 Python 因子按 [`factor-dsl.md`](factor-dsl.md)；
  - 定义与分类：`factor list|show|create|update|delete|validate|preview|functions`、`factor category list|upsert|delete|assign`；
  - 任务与成员：`factor task list|show|create|enable|disable|delete|params`、`factor member add|remove|enable|disable`；批量配置写成因子任务文件后 `./bin/moox-cli factor task apply --file <文件>`；
  - 补算与状态：`factor recalc submit|list|show|cancel`（左闭右开）、`factor status`；
  - 任务能不能计算：`./bin/moox-cli factor task status [--task-id <任务>]`，列出引擎计算前的逐项检查与处理办法；任务不需要生命周期命令，检查通过就自动计算；
  - 离线本地开发与引擎维护：`factor local functions|check|eval|inspect|report|stress`（无需连接集群即可检查、试算、体检、评估与压力测试因子表达式）；`factor engine series-bounds|series-fields|check-subject` 经网关核对因子机本地序列，`factor engine tune|reconcile|reset-gap-ledger|reset-local-state|backfill` 封装因子机本地运维命令（详情见 [`factor-dsl.md`](factor-dsl.md) 与 [`infra-ops.md`](infra-ops.md)）；
  - 模块级生命周期：`./bin/moox-cli lifecycle status|pause|resume|release|catchup`，默认连因子引擎，`--module` 换模块；`resume --manual-release` 追平后停在待放行，等 `release`；
    没有单个模块或整套系统的重置命令，清空数据只用 `setup wipe`（破坏性，必须先得到用户明确同意）；
  - 自定义算子 `./bin/moox-cli udf new|build|publish|preview|activate|list|show`（[`udf.md`](udf.md)；`activate` 默认只看影响清单，`--yes` 才切换）。
- **注意**：被启用成员引用的定义不能改；长回看因子受保留期、`window.lookback`、`compute.max_memory` 三道限制。

## 策略

- **做什么**：声明式 DSL（`rank` 规则、止损止盈），每个周期在因子结果上求值，输出截面目标权重；可历史回放。
- **在哪**：管理台机。
- **常用**：写与校验 DSL、创建定义与实例按 [`strategy-dsl.md`](strategy-dsl.md)；AI 协同因子挖掘、体检、压测、回放对比与上线前评审全流程见 [`quant-research.md`](quant-research.md)；
  `strategy list|show|validate|create|update|delete`、`strategy instance list|show|create|update|enable|disable|confirm|delete`、`strategy result list|show`、`strategy target list`、
  `strategy display get|set`；策略服务里的历史回放 `strategy replay start|list|show|bars|events|split|compare|pin|unpin|cancel`；
  迁移整套 Python 选币策略：[`strategy-migration.md`](strategy-migration.md)。
- **市场模式**：DSL 顶层 `market` 的 `select`（从现货、永续还是两边选币）与 `prefer`（两边都能交易时优先在哪个市场下单）只有 5 种合法组合，
  决定实例要绑几个因子任务（[`strategy-dsl.md`](strategy-dsl.md) 的“market：市场模式”）。
- **双任务**：同时涉及现货和永续时，现货、永续各绑一个因子任务（`--factor-task spot=… --factor-task swap=…`，两个结果 View 本期都到齐才求值，
  一个市场的因子本期被跳过时只让这个市场不可用）。
- **策略池**：定义里写 `strategy_pool`（与 `rules` 互斥），成员引用已有策略定义，各自在模拟账本里算净值，按 `fixed` 固定比例、`rotation` 轮动、`inv_vol` 逆波动率风险平价或 `drift` 漂移分配资金；
  启用后先预热，预热完成前不求值、不能 `confirm`；研究回放支持，只能用结果 View 来源（[`strategy-dsl.md`](strategy-dsl.md) 的“strategy_pool：策略池”）。
- **试运行与实盘确认**：试运行实例的影子目标用 `trade shadow list --space-id <空间> --instance-id <实例>` 看，确认实盘用 `strategy instance confirm --space-id <空间> --instance-id <实例> --session-id <会话> --yes`（不带 `--yes` 只预览，会话号从预览里取），见 [`strategy-dsl.md`](strategy-dsl.md)。
- **注意**：一个因子任务可以被多个实例引用，只有写了 `factor_params` 的实例启用时独占关联它（一个任务只关联一个实例）；实例的任务在创建时选定、之后不能改；改定义前先停用引用它的实例。不挂账户的实例只计算目标、不下单。

## 交易

- **做什么**：执行账户与组合账户、目标收敛下单、订单成交持仓、模拟盘（币安、OKX、A 股、港股、美股；A 股、港股与美股只有模拟盘，港股按港元结算、每手股数逐只不同、当日买入可卖，美股按美元结算）；实盘风控：下架处理（收到下架事件立即把标的写进名单、只减不增，T−24h、T−2h 两轮自动清仓策略持有的部分，T+10 分钟核对；演练只对模拟盘生效）、风控（当日亏损、回撤、实盘永续账户保证金率超限后告警、限制开仓、减仓或清仓；下单前限制单标的权重、总敞口、杠杆和每小时下单金额）。
- **在哪**：组件 `trade`，默认交易机（`[deployments]` 决定）。
- **常用**（查询；写操作见 `command-index.md` 的 trade 一节，默认只预览，`--yes` 才执行）：

```bash
./bin/moox-cli trade logical list|show|target --space-id <空间>     # 组合账户与当前策略目标
./bin/moox-cli trade order list --space-id <空间> --logical-account-id <ID> [--owner-type TARGET|OPERATOR|EXTERNAL|SYSTEM]   # 订单，可按来源过滤
./bin/moox-cli trade actions --space-id <空间> --logical-account-id <ID> [--action-type REDUCE]   # 人工操作记录（清仓、减仓、下架清仓…）
./bin/moox-cli trade pnl --space-id <空间> --logical-account-id <ID>   # 收益拆解：手续费、已实现盈亏、资金费（时间范围最长 90 天，取不全时标明截断），和策略下单的滑点、挂单占比
./bin/moox-cli trade blocked list|unblock                          # 下架名单查询与解除下架禁止（unblock 默认只预览，--yes 执行）
./bin/moox-cli trade transfer resolve --space-id <空间> --transfer-id <ID> --result COMPLETED|FAILED   # 人工裁决卡住的钱包划转（默认只预览，--yes 执行）
./bin/moox-cli trade holders --exchange binance --market-type spot --exchange-symbol FOOUSDT   # 策略持有某标的的执行账户（跨空间）
./bin/moox-cli trade delist list [--active-only]                   # 下架记录：状态、已规划轮次、各轮各组合的清仓动作
./bin/moox-cli collector delist register --exchange binance --market spot --symbol FOOUSDT --delist-at <RFC3339，如 2026-12-10T08:00:00Z> [--paper-only] --yes   # 手工登记下架
./bin/moox-cli trade logical fund-settings --space-id <空间> --logical-account-id <ID> --reserve-ratio 0.05 --yes   # 改资金预留比例（先取回已有设置再合并）
./bin/moox-cli trade logical pause|resume --space-id <空间> --logical-account-id <ID> --yes   # 暂停、恢复组合的自动执行
```

- **注意**：实盘账户上的写操作（建账户、下单、撤单、清仓、暂停恢复、改设置、解除下架禁止、人工裁决划转）执行前先得到用户在对话里的明确同意，模拟账户可以直接做；下单或清仓超时后先用 `trade actions`、`trade order list` 查是否已执行，重试用 `--data` 带上原 `action_id`、`client_order_id`，避免重复下单。解除下架禁止可用 `./bin/moox-cli trade blocked unblock`（默认只预览，`--yes` 才执行）或在管理台“交易管理 › 下架名单”操作（会一并取消进行中的下架处理，含演练）。手工登记下架的后果：登记后立即禁止买入，到下架前 24 小时（已不足 24 小时的立即）自动卖出策略持有的仓位；`--yes` 前先向用户确认标的和下架时间；演练用 `--paper-only`，名单与清仓都只对模拟盘生效，演练核对结束后名单行自动删掉。Trade 暂停期间照常收事件、写名单，但时间线不推进（不清仓）。保证金率的阈值、动作和减仓比例在风控设置里（`trade risk settings show|set`，默认开启）；触发后组合限制开仓、策略组合自动暂停，等用户确认安全后带记录 ID 恢复（`trade logical resume --risk-event-ids …` 或管理台）。
- 完整交易操作（账户、组合、风控、下单、划转、下架、演练与模拟盘）见 [`trade.md`](trade.md)；告警（`attention:trade:*`，含 `margin_ratio_low`）见 [`monitor-attention.md`](monitor-attention.md)。

## 监控

- **做什么**：组件健康、数据新鲜度、主机资源、告警推送（企业微信、飞书、钉钉、通用 Webhook）。管理台首页的“需要处理”来自这里。
- **常用**：`./bin/moox-cli doctor alerts`（[`monitor-attention.md`](monitor-attention.md)）、`doctor bootstrap`（健康端口只听 127.0.0.1，远端经 SSH 探测；因子机只能出站，不在局域网时看 `doctor alerts` 与 `host agent status --host factor`）；
  `monitor health|arrival|hosts|host-metrics` 看总览、数据到达历史与主机资源曲线；各服务与采集云函数的日志用 `logs query|tail|hits|facets` 在日志中心查（`--important` 只看错误与关键事件，`--trace` 按链路号查；组合条件、排序与统计写 LogsQL，见 [`logs-query.md`](logs-query.md)）；`monitor mute|unmute|mute-status` 临时屏蔽推送；
  告警渠道只读查看用 `monitor channel list`（Webhook 与密钥自动打码），新增或修改渠道保持纯管理台网页操作（`monitor channel open` 自动弹出管理台「资源与运维 › 监控告警」页；清空重装经 `moox.backup` 自动备份恢复）。

## 日志中心

- **做什么**：收全部常驻组件与采集云函数的日志，按列压缩存放在控制机，默认保留 7 天、磁盘上限 2GiB（超出从最旧的一天删起）。
- **常用**：`logs query|tail|hits|facets`，写法见 [`logs-query.md`](logs-query.md)；管理台在“资源与运维 › 日志中心”（关键事件、程序日志两个页签）。
- **不可用时**：常驻组件的日志排队等恢复后重发（队列满的部分丢弃），云函数的直接丢；改用 `setup logs --host <主机> --component <组件>` 看主机本机日志。
- **改保留期或上限**：`moox.toml` 的 `[overrides."logcenter"."app.yaml"]`（`retention_days`、`max_disk_bytes`），重新部署生效。
- **开发接入**：上报格式、字段限制、压缩规则见 [`log-reporting.md`](log-reporting.md)。

## 网关与接入

- **主机网关**：每台主机一个，是别的主机调用本机服务的入口，校验签名和服务目录 ACL 后转发；CLI 与跨主机调用经过它，同一台主机上的组件互调直连回环端口。跨主机传输固定做 zstd 压缩，没有开关。本机路由与配置校验用 `host gateway routes|check-config|health`，主机签名密钥清理用 `host keys list|delete`（见 [`infra-ops.md`](infra-ops.md)）。
- **外部入口**：主机网关在登记成外部入口的主机（默认存储机与交易机）上另开的 `11004`，SCF 云函数（`scf-collector`）的签名调用从这里进来；不是独立的组件。
- **EventBus**：模块间异步事件（NATS JetStream），默认在存储机；`eventbus overview|streams|consumers|consumer|events` 只读查看，单角色口令轮换用 `eventbus rotate --credential <角色>`（默认只预览，`--yes` 执行），并按 [`eventbus-credentials.md`](eventbus-credentials.md) 同步到所有客户端。
- **出口代理**：交易机上为采集提供受限的 HTTPS 出口。
- SCF 与私有网络：[`private-network.md`](private-network.md)。

## 主机与运维

- 新增、部署、启停、移除主机和部署，外部程序（因子引擎、归档 Worker）的安装与退役：[`host-registry.md`](host-registry.md)。管理台对这些只读；查询用 `host list|deployments|routes|catalog`、`host agent status|run-once --host <主机>`。
- 要在某台主机上执行一条命令或传文件：`host exec --host <ID> -- <命令>`、`host get|put`（经 SSH，退出码透传；只能出站的主机不能 SSH）。会改动主机的命令先把完整命令给用户确认。
- 部署、升级与回滚：[`source-deploy.md`](source-deploy.md)；主机代理：[`host-agent.md`](host-agent.md)。
- 腾讯云：`setup firewall`（按拓扑放行所需端口）、`host reboot`（重启无响应的腾讯云主机）、
  `collector function attach-vpc`（为函数绑定 VPC 子网）、`collector function inspect|invoke`（检查函数网络配置、直接调用函数）；写操作默认只预览，`--yes` 才执行。
- 排查与准备：`host diagnostics --host <ID>` 检查远端主机磁盘与服务进程；`setup status` 看各主机的版本与组件状态（`setup validate` 同样按组件报告是否已部署，并给出新安装、保留数据、全部覆盖、卸载里可选的方式），`setup logs` 看组件日志。

## 归档

把事实数据按日 / 月导出成 CSV（或 CSV.GZ），Worker 跑在因子机。ArchiveMgr 会自动为已激活且保留期有限的时序数据集补齐归档任务（**注意：手工删除的归档任务会被重新建出来；不想归档某个数据集就把任务停用（`disabled`），停用的任务不会被重建**）。ArchiveMgr 没有模块级生命周期暂停，按任务启停。不填执行计划：worker 自己每分钟本地循环拉取启用任务清单（`ListFollowTasks`），按 Storage 的变更日志读改动过的行，到期的分区导出、定稿，再将跟随结果与重读进度回报给 mgr（`ReportFollowResult`）；运行表只记录一次性运行（`manual` / `range` / `import`）。
首次运行或位点失效（worker 停机超过 7 天）时从回补起点（默认线上保留期起点）整段重读，crypto 1m 要十几个小时，进度见任务行的跟随列（`rescan_from` / `rescan_until`）。读取 Storage 只在每分钟第 25～55 秒、且避开每小时 :58～:04（写死，worker 的 `pacing.minute_window` 可关掉秒窗口）。
保留期内的数据只要写进 Storage 就会进归档；保留期之外的历史用 `moox-cli import --target archive` 导入（见 [`initial-import.md`](initial-import.md)）。
管理台“数据归档 › 归档任务”管任务、下载分区（远端已校验或本地已导出的）、看最新数据，“归档存储”看执行器所在主机、根目录与磁盘；清除无法补齐区间统一通过 `ClearArchiveUnrecoverable`（管理台任务详情“清除这些记录”或命令行 `archive tasks clear-unrecoverable`，`--start`/`--end` 同时留空清空全部、同时填写只删整段落在 `[start, end)` 内的条目）。
分区路径 `<空间>/<用途>/<目录名>/<yyyy>/<yyyymmdd>.csv.gz`（1d 及以上是月分区 `<yyyymm>`；worker 配置 `export_format: csv` 时扩展名为 `.csv`），用途 `collect`（采集结果）/ `factor`（因子结果）/ `data`，目录名建任务时定（`tasks prepare` 给建议值，`tasks create --dir-name` 可改），建好后不改；归档根目录的 `datasets.csv` 是目录与数据集的对照表。

```bash
./bin/moox-cli archive tasks prepare --space-id crypto --dataset-id <数据集>   # 看频率、保留期、最早回补起点与建议目录名
./bin/moox-cli archive tasks create --space-id crypto --dataset-id <数据集> [--backfill-from <RFC3339>] [--disabled]
./bin/moox-cli archive tasks list
./bin/moox-cli archive overview | runs list|get|cancel | partitions list|get|download
./bin/moox-cli archive recent --space-id <空间> --dataset-id <数据集> --subject <标的> [--limit 20]   # 经归档 Worker 数据端口读取指定标的最新几条归档行
./bin/moox-cli archive worker check-objectstore|probe|check-config                 # 校验对象存储、探活 Worker、校验配置
./bin/moox-cli archive tasks backfill|run|update|delete --space-id <空间> ...      # run 是整段重读线上保留期；update --status enabled|disabled
./bin/moox-cli import --space-id crypto --dataset-id <数据集> --frequency 1m --path <文件.csv|.csv.gz|目录> --target archive --series-tag <tag> [--allow-missing] [--dry-run]
./bin/moox-cli archive tasks clear-unrecoverable --space-id crypto --dataset-id <数据集> [--start <RFC3339> --end <RFC3339>] --yes
```

导入（`import --target archive`）：CLI 先整份校验全部文件（与写 Storage 同一套规则），再建一条占住任务的导入运行，行经 worker 数据端口（只出站主机经 control 中转，较慢）写进暂存区，命令结束时统一导出；同键已归档的一律覆盖，`series_tag` 必须非空；只写归档时可用带 `subject_id` 列的多标的文件、不检查标签范围。
预检按行数估算 worker 暂存库要的磁盘，不够时按时间拆成几次导入。导入不自动清无法补齐区间，补齐历史缺口后确认再用 `clear-unrecoverable` 清。规则细节见 `docs/模块/归档.md` 第 9 节“导入运行”。

对象存储副本（可选）：未配 `[archive_object_store]` 时仅保留因子机本地带 SHA-256 的 `.csv.gz` 归档目录（支持管理台直接做 SHA-256 校验下载）；需要异地副本防坏盘时在 `moox.toml` 写 `[archive_object_store]` 接入外部 S3（如 COS / R2，只写 endpoint、region、bucket、url_style、storage_class 与管理台密钥的 `secret_id`，不写密钥值；第一次加这一段直接编辑 `moox.toml`，`config set` 只改已有的键）。
worker 每次导出就把分区单次 PUT 到对象存储、读回时本地缺文件从远端取回；用外部 S3 时换机器不用拷目录。对象存储连续不可用超过 5 分钟，Monitor 推送“归档对象存储”告警。看状态：`archive tasks list` 的 `remote_pending_count` / `remote_verified_count`，
`archive partitions get` 的 `remote_state`（off / none / verified / failed / pending），`archive runs list` 的 `partitions_uploaded`。导出超过 24 小时没有已校验的远端副本算需关注、超过 3 天算异常。
密钥、桶与权限的准备以及下载/恢复全流程见 [`archive.md`](archive.md)。

## 系统暂停与恢复（只有命令行）

```bash
./bin/moox-cli system status     # 按 moox.toml 自动连各模块，没有部署的模块跳过
./bin/moox-cli system pause      # 从下游到上游逐个暂停（默认只预览将要暂停的模块，--yes 才执行）
./bin/moox-cli system resume     # 先追赶补采，全部追平后统一放行
```

## 空间、密钥与配置

- 空间：`space list|show|create|update|delete`（空间只登记在 Storage；`space delete` 会清空该空间全部数据，执行前必须向用户说明）；建好后用 `metadata apply` 从 `config/setup/metadata.yaml` 的写法导入数据来源、数据集、字段。
- 密钥（交易所、云账户等）：新增与修改保持纯管理台网页操作（运行 `./bin/moox-cli secret open` 或 `console open secrets` 弹出「系统设置 › 密钥管理」页让用户填写），Agent 只用 `secret list|show` 看清单（值已打码）；手动备份与恢复密钥/告警渠道用 `setup backup` / `setup restore`（进程内由本机钥匙串派生口令并加密落盘到 `moox.backup`，不输出明文与口令）；改管理台登录密码用 `setup set-password`（见 [`infra-ops.md`](infra-ops.md)）。`gateway call` 拒绝返回明文与密钥迁移的方法。
- `moox.toml`：明文拓扑与配置（不含秘密），可直接查看和编辑，单键读写优先用 `config get` / `config set` / `config unset`（[`config-access.md`](config-access.md)）；秘密文件 `moox.secrets.toml` 严禁读取，秘密值由用户自己在终端跑 `config set --file ./moox.secrets.toml <表.键> --yes`（终端提示输入、不回显）；换电脑时把两份文件连同解密密钥一起拷过去。
