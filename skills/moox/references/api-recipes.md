# 管理台操作与命令对照（专用命令优先，gateway call 兜底）

管理台上的全部日常操作均有对应的 `moox-cli` 专用命令（下表按 Web 管理台真实导航结构列出）。专用命令自动处理字段映射、局部更新 `Merge` 防清空与破坏性预览保护。
涉及**密钥或通知渠道的新增/修改/删除**保留纯 Web 页面填写，用 `console open` / `secret open` / `monitor channel open` 一键弹出浏览器；只有极少数 Storage 底层数据面接口仍用 `moox-cli gateway call` 兜底。

> 交易安全边界：全部 `trade` 写命令默认只预览，`--yes` 才执行；**实盘账户上的写操作、解除下架禁止（`trade blocked unblock`）与超时钱包划转人工处理（`trade transfer resolve`）必须先获得用户明确同意**（详见 [`trade.md`](trade.md)）。

## 通用约定

- 命令在产物包（或仓库）根目录执行，读取当前目录的 `moox.toml`（`--file` 指定），经 SSH 配置连接各主机，不需要单独登录、建隧道或设置环境变量。
- 每个命令的 `--help` 写明对应的服务与方法。**字段名就是 proto 字段名（`snake_case`）**；字段多的写操作用 `--data @文件` 给出完整请求（`-` 读标准输入），各参数优先于 `--data`。
- 输出是 JSON；`ret_info.code` 非 0 时先打印响应、再以非 0 退出。分页命令用 `--page`、`--page-size`（默认 1、50）。
- **破坏性命令默认只预览**：不带 `--yes` 输出 `preview: true` 的 JSON，**把预览给用户确认后再加 `--yes`**。
- 带 DSL、长文本的参数用文件：`--spec-file`、`--dsl-file`（`-` 读标准输入），不要在命令行里拼多行 YAML。
- 按空间隔离的命令都要写 `--space-id`，没有默认空间，漏写直接报错；因子定义、策略定义、下架名单这类不分空间的命令没有该参数。

## 管理台页面与 `moox-cli` 对照表

| 管理台菜单（路由） | 用途 | 对应 `moox-cli` 命令 |
| --- | --- | --- |
| 首页（`/home`） | 系统运行阶段、健康汇总、当前告警与历史补齐进度 | `monitor health`、`doctor alerts`、`system status`、`collector history-seed list --only-running`、`console open` |
| 数据采集 › 数据源（`/data/sources`） | 数据来源与可采附加字段定义 | `metadata source list|show|create|update|delete`、`collector data-type list` |
| 数据采集 › 标的与标签（`/data/subjects`） | 标的、标签与成员（含交易状态） | `metadata subject list|show|upsert|resolve`、`metadata tag list|show|upsert|delete|list-members|member-status`、`metadata tag members|clone` |
| 数据采集 › 采集运行（`/collector/tasks`） | 采集任务、运行状态、缺口与补采、K 线合成、采集方式、标的同步与排除、历史补齐、云函数与代码包、采集结果查看 | `collector task list|show|create|update|disable|delete|delete-result|inventory`、`collector status`、`collector fetch-plan show|trigger|pause|resume|reregister`、`collector ingest-mode get|set`、`collector kline check|backfill|backfill-list|backfill-status|backfill-cancel|backfill-retry|absences-clear`、`collector resample preview|backfill|jobs|show|cancel`、`collector subjects status|listers|sync|exclude|unexclude|exclusions`、`collector history-seed list|skip`、`collector package list|delete`、`collector function package|upload|list|delete|probe-egress|inspect|attach-vpc|invoke`、`data kline get`、`data view query|state|wait-applied`、`data rows export|count`、`data records search`、`import` |
| 数据集与列（无独立菜单，随任务/元自动维护） | 数据集与列定义（每个数据集恰好一个 View） | `metadata dataset list|show|columns|subjects|create|update|add-column|delete`、`metadata spaces|apply`、`storage repair-view` |
| 因子计算 › 因子定义（`/factor/definitions`） | 因子定义、分类、线上与本地离线校验试算、批量导入、自定义算子 | `factor list|show|create|update|delete|validate|preview|functions|import`、`factor local functions|check|eval`、`factor category list|upsert|delete|assign`、`udf new|build|publish|preview|activate|list|show` |
| 因子计算 › 计算任务（`/factor/tasks`） | 因子任务、成员、补算、状态检查、孤立数据集清理、引擎本地探查与离线维护 | `factor task list|show|create|enable|disable|delete|params|status|apply`、`factor member add|remove|enable|disable`、`factor recalc submit|list|show|cancel`、`factor status`、`factor purge-dataset`、`factor engine series-bounds|series-fields|check-subject|tune|reconcile|reset-gap-log|reset-local-state|backfill` |
| 策略管理 › 策略定义（`/strategy/definitions`） | 策略 DSL 校验、定义管理 | `strategy list|show|validate|create|update|delete` |
| 策略管理 › 策略运行（`/strategy/tasks`） | 策略实例、结果、目标、历史回放与展示设置 | `strategy instance list|show|create|update|enable|disable|confirm|delete`、`strategy result list|show`、`strategy target list`、`strategy replay start|list|show|bars|events|cancel`、`strategy display get|set` |
| 交易管理 › 模拟账户 / 测试账户 / 实盘账户（`/trading/paper`、`/trading/testnet`、`/trading/live`） | 执行账户、组合账户、下单、资金与风控设置、人工下单/撤单/清仓、钱包划转人工处理、净值绩效、现金流、组合标签、净敞口、盈亏榜、单标的复盘、资产日报、影子目标 | `trade account list|show|create|update|leverage|sync|reinspect|flatten`、`trade paper create|close`、`trade logical list|show|target|create|update|order-settings|fund-settings|add-member|remove-member|pause|resume|flatten`、`trade order list|show|submit|cancel`、`trade fills|positions|bills|instruments|capabilities|inspect-credential|action|actions|pnl|pnl-leaders|asset-detail|exposure|perf`、`trade shadow list`、`trade cashflow list|create|update`、`trade tag list|create|update|delete|set-members`、`trade digest list|upsert|trigger|delete`、`trade transfer resolve`、`console open paper|testnet|trade` |
| 交易管理 › 风控管理（`/trading/risk`） | 当前风险、触发记录与解除、空间默认与组合设置（触发规则与下单前上限；组合详情的“风控”页签同） | `trade risk status|events|release`、`trade risk settings show|set` |
| 交易管理 › 风控管理 › 全部组合（`/trading/risk?tab=total`） | 本空间按（环境，结算币）分桶合计的当日总亏损：数值、设置、触发记录与解除 | `trade risk total status|events|release`、`trade risk total settings show|set` |
| 交易管理 › 下架名单（`/trading/blocked`） | 全局下架名单、下架记录、持仓核查、手工登记下架、解除下架禁止 | `trade blocked list|unblock`、`trade delist list`、`trade holders`、`collector delist register`、`console open blocked` |
| 数据归档 › 归档任务 / 归档存储（`/archive/tasks`、`/archive/storage`） | 任务、运行、分区列表与详情、**流式校验下载与暂存近期行**、归档导入、worker S3 自检与探针 | `archive overview`、`archive tasks list|prepare|create|update|run|backfill|delete|clear-unrecoverable`、`archive runs list|get|cancel`、`archive partitions list|get|download`、`archive recent`、`archive worker check-objectstore|probe|check-config`、`import --target archive` |
| 资源与运维 › 监控告警（`/ops/monitor`） | 健康总览、数据到达曲线、告警屏蔽、通知渠道只读查看与打开页面编辑 | `monitor health|arrival|mute|unmute|mute-status`、`monitor channel list|open`、`doctor alerts`、`console open monitor` |
| 资源与运维 › 服务管理（`/ops/deployments`） | 组件部署、服务目录、网关路由对比、EventBus 状态与凭据轮换、系统/模块生命周期 | `host deployments|routes|catalog`、`host gateway routes|check-config|health`、`host keys list|delete`、`eventbus overview|streams|consumers|consumer|events|rotate`、`system status|pause|resume`、`lifecycle status|pause|resume|release|catchup` |
| 资源与运维 › 主机工作台（`/ops/hosts`） | 主机列表、资源监控与历史曲线、主机代理、远程命令与文件传输、诊断与重启（注：Web 终端仅限直达主机） | `host list|diagnostics|reboot|exec|get|put`、`host agent status|run-once --host`、`monitor hosts|host-metrics`、`doctor bootstrap`、`setup hosts|deploy|status|restart|stop|start-component` |
| 资源与运维 › 日志中心（`/ops/logs`） | 关键事件与程序日志检索、分桶、常见取值与实时流（不可用时看主机文件日志） | `logs query|tail|hits|facets [LogsQL]`、`setup logs`、`console open logs` |
| 系统设置 › 空间管理（`/settings/spaces`） | 空间列表、查看、新建、修改、删除 | `space list|show|create|update|delete` |
| 系统设置 › 密钥管理（`/settings/secrets`） | 脱敏查询密钥、打开页面增删改密钥、管理员改密、加密备份与恢复 | `secret list|show|open`、`setup set-password`、`setup backup|restore`、`console open secrets` |

## 常用串联写法

```bash
# 因子：本地离线检查 → 线上校验 → 创建定义 → 加成员 → 启用 → 补算
./bin/moox-cli factor local check --library my-factors.yaml
./bin/moox-cli factor validate --spec-file my.yaml
./bin/moox-cli factor create --factor-id ma --name 均线 --spec-file my.yaml
./bin/moox-cli factor member add --space-id <空间> --task-id <任务> --factor-id ma --param window=20 --status enabled
./bin/moox-cli factor recalc submit --space-id <空间> --avoid auto --task-id <任务> --from 2026-10-01T00:00:00Z --to 2026-10-02T00:00:00Z

# 策略：校验 DSL → 创建定义与实例 → 启用（试运行）→ 看影子目标 → 确认实盘
./bin/moox-cli strategy validate --space-id <空间> --dsl-file s.yaml --factor-task spot=<任务>
./bin/moox-cli strategy create --dsl-file s.yaml
./bin/moox-cli strategy instance create --space-id <空间> --strategy-id <ID> --factor-task spot=<任务> --logical-account-id <组合ID>
./bin/moox-cli strategy instance enable --space-id <空间> --instance-id <ID> --yes
./bin/moox-cli trade shadow list --space-id <空间> --instance-id <ID>
./bin/moox-cli strategy instance confirm --space-id <空间> --instance-id <ID> --yes

# 模拟盘串联：建模拟账户 → 建组合 → 同步并加成员 → 【必做】恢复组合自动执行！
./bin/moox-cli trade paper create --space-id crypto --account-name paper-swap --exchange binance --markets '["swap"]' --margin-mode CROSS --initial-balance 10000 --leverage 2 --yes
./bin/moox-cli trade logical create --space-id crypto --name paper-main --environment ACCOUNT_ENVIRONMENT_PAPER --yes
./bin/moox-cli trade account sync --space-id crypto --account-id <账户ID>
./bin/moox-cli trade logical add-member --space-id crypto --logical-account-id <组合ID> --account-id <账户ID> --enabled --priority 1 --yes
# 新建策略组合默认处于 PAUSED 状态，必须执行 resume 才会真正下单：
./bin/moox-cli trade logical resume --space-id crypto --logical-account-id <组合ID> --yes

# 改组合资金设置（自动 Merge 保留未给出字段）
./bin/moox-cli trade logical fund-settings --space-id crypto --logical-account-id <组合ID> --reserve-ratio 0.05 --yes

# 归档分区下载（带 SHA-256 校验）与暂存近期行
./bin/moox-cli archive partitions download --space-id crypto --dataset-id <数据集ID> --partition 2026-11-15 --output ./20261115.csv.gz
./bin/moox-cli archive recent --space-id crypto --dataset-id <数据集ID> --subject BTC-USDT --limit 50

# 日志：最近 1 小时错误与关键事件 / 按链路号查全链路 / LogsQL 聚合
./bin/moox-cli logs query --important --component trade --since 1h
./bin/moox-cli logs query --trace <链路号> --since 2h --order asc
./bin/moox-cli logs query 'level:error | stats by (component, host) count() as n | sort by (n desc) limit 20' --since 6h
```

## 人工结束超时钱包划转记录（`trade transfer resolve`）

币安普通账户钱包划转超 10 分钟未对账出结果时会触发 `attention:trade:transfer_failing`，该账户暂停发起新划转。从日志中心查询 `transfer_id`（`./bin/moox-cli logs query --component trade --keyword "transfer" --since 24h`），**先请用户亲自登录交易所核对是否到账**，再按用户确认的结果执行（默认预览，加 `--yes` 提交；只处理超 10 分钟未结记录）：

```bash
./bin/moox-cli trade transfer resolve --space-id crypto \
  --transfer-id <Trade 日志里的划转编号> --result COMPLETED --note "已在交易所核对到账" --yes
```

## `gateway call`（底层兜底）

没有专用命令的底层接口（如 `PrimaryStore` 的 `ReadRows`、`ReadDatasetChanges`）用 `gateway call` 直接调用：

```bash
# 列出服务目录中所有方法（离线读目录，标出只读/写、ACL 权限及是否被 gateway call 禁用）
./bin/moox-cli gateway methods
./bin/moox-cli gateway methods storage

# 调用：服务写完整名称；--data 为 JSON / @文件 / -；写方法默认只预览，加 --yes 执行
# 不分空间的服务（global / 无空间限制如 HostAgentMgr、EventBusMgr、EngineControl）可不传 --space-id
./bin/moox-cli gateway call trpc.moox.storage.PrimaryStore ReadRows --space-id crypto --data @请求.json
```

- **`gateway call` 拒绝列表**：所有返回密钥明文或完整 webhook 的接口、所有密钥/通知渠道增删改写接口（ACL 亦已收紧为仅 `console`）、以及 `SysDeploy/SyncTopology`（拓扑同步仅由 `setup deploy` 使用）。
- 请求字段以对应模块的 `.proto` 定义为准；非游标分页列表统一使用 `{"page":{"page":1,"size":50}}`。
