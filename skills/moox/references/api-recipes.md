# 管理台操作与命令对照（专用命令优先，gateway call 兜底）

管理台上的每个操作都有对应的 `moox-cli` 专用命令（下面按页面列出）。专用命令把参数映射到请求字段，帮你省去拼 JSON，并对破坏性操作默认只预览。
只有少数接口（Storage 数据面的底层读写、人工结束钱包划转记录）没有专用命令，才用 `moox-cli gateway call` 直接调用内部服务（见文末）。
交易模块已支持现货、永续多市场执行与人工下单。`trade` 命令覆盖查询和写操作，写操作默认只预览，`--yes` 才执行；实盘账户上的写操作（下单、撤单、清仓、暂停恢复、改设置、改杠杆）执行前要先得到用户在对话里的明确同意，模拟账户可以直接做。解除下架禁止仍由用户在管理台操作。

改组合的资金预留比例（换算目标时从权益里扣掉的比例）：`moox-cli trade logical fund-settings --space-id <空间> --logical-account-id <组合> --reserve-ratio 0.05 --yes`。命令先取回已有资金设置再合并，其余设置不变。

## 通用约定

- 命令在产物包（或仓库）根目录执行，读取当前目录的 `moox.toml`（`--file` 指定），经里面的 SSH 配置连接各台主机，不需要单独登录、建隧道或设置环境变量。
- 每个命令的 `--help` 写明对应的服务与方法。**字段名就是 proto 字段名（`snake_case`）**；字段多的写操作用 `--data @文件` 给出完整请求（`-` 读标准输入），各参数优先于 `--data`。
- 输出是 JSON；`ret_info.code` 非 0 时先打印响应、再以非 0 退出。分页命令用 `--page`、`--page-size`（默认 1、50）。
- **破坏性命令默认只预览**：不带 `--yes` 输出 `preview: true` 的 JSON（将要发出的请求），**把预览给用户看，确认后再加 `--yes`**。
- 带 DSL、长文本的参数用文件：`--spec-file`、`--dsl-file`（`-` 读标准输入），不要在命令行里拼多行 YAML。
- 按空间隔离的命令都要写 `--space-id`，没有默认空间，漏写直接报错（也可以写在 `--data` 的空间字段里）；因子定义、策略定义这类不分空间的命令没有这个参数。

## 对照表

| 管理台 | 用途 | 命令 |
| --- | --- | --- |
| 系统设置 › 空间管理 | 列出、查看、新建、修改、删除 | `space list`、`space show --space-id`、`space create|update --space-id … --name …`、`space delete --space-id`（预览；会清空该空间全部数据，执行前必须向用户说明并得到同意） |
| 系统设置 › 密钥管理 | 看清单（值已打码） | `secret list`、`secret show --secret-id`；新建、修改请用户在管理台填写 |
| 数据采集 › 数据源 | 数据来源 | `metadata source list|show|create|update|delete` |
| 数据采集 › 数据对象 | 标的、标签与成员 | `metadata subject list|show|upsert|resolve`、`metadata tag list|show|upsert|delete|list-members|member-status`、`metadata tag members|clone` |
| 数据集与列（没有单独的页面；每个数据集恰好一个查询索引 View，随数据集建删） | 数据集、列 | `metadata dataset list|show|columns|subjects|create|update|add-column|delete`；可采字段的中文名与分组看 `collector data-type list` |
| 数据采集 › 采集运行（“采集结果”页签看数据；导入没有页面） | 读数据、导入历史 | `data kline get`、`data rows export|count`、`data view query|state|wait-applied`、`data records search`、`import` |
| 数据采集 › 采集运行 | 任务、结果清单、数据类型 | `collector task list|show|create|update|disable|delete|delete-result|inventory`、`collector data-type list` |
| 数据采集 › 采集运行（“运行状态”“补采”页签） | 状态、缺口、补采、合成、标的、采集方式、历史补齐 | `collector status`、`collector kline check|backfill|backfill-list|backfill-status|backfill-cancel|backfill-retry|absences-clear`、`collector resample preview|backfill|jobs|show|cancel`、`collector subjects status|listers|sync|exclude|unexclude|exclusions`、`collector ingest-mode get|set`、`collector fetch-plan show|pause|resume|reregister`、`collector history-seed list|skip` |
| 数据采集 › 采集运行（“运行状态”页签里的代码包、云上状态） | 代码包、函数的云上状态与计划外的函数（云配置只在 moox.toml 的 `[scf_plan.cloud_account]`） | `collector package list|delete`、`collector function list|delete|upload|probe-egress|inspect|attach-vpc|invoke` |
| 因子计算 › 因子定义 | 定义、分类、校验与试算 | `factor list|show|create|update|delete|validate|preview|functions`、`factor category list|upsert|delete|assign` |
| 因子计算 › 计算任务 | 任务、成员、补算、状态 | `factor task list|show|create|enable|disable|delete|params|status|apply`、`factor member add|remove|enable|disable`、`factor recalc submit|list|show|cancel`、`factor status`；阶段 `lifecycle …`；自定义算子 `udf …` |
| 策略管理 | 定义、实例、结果、回放 | `strategy list|show|validate|create|update|delete`、`strategy instance list|show|create|update|enable|disable|confirm|delete`、`strategy result list|show`、`strategy target list`、`strategy replay start|list|show|bars|events|cancel`、`strategy display get|set` |
| 交易管理 | 账户、组合、订单、成交、持仓、净值与收益、现金流、标签、净敞口、日报、操作记录、下架名单与持有者；写操作默认只预览 | `trade account list|show|create|update|leverage|sync|reinspect|flatten`、`trade logical list|show|target|create|update|order-settings|fund-settings|add-member|remove-member|pause|resume|flatten`、`trade order list|show|submit|cancel`、`trade paper create|close`、`trade fills|positions|ledger|instruments|capabilities|inspect-credential|action|actions|pnl|pnl-leaders|holders|exposure|asset-detail`、`trade perf`（组合净值曲线、多周期收益、回撤与绩效指标）、`trade cashflow list|create|update`、`trade tag list|create|update|delete|set-members`、`trade digest list|upsert|trigger|delete`、`trade shadow list`、`trade blocked list`、`trade delist list` |
| 数据归档 | 归档任务、运行、分区、历史导入 | `archive overview`、`archive tasks list|prepare|create|update|run|backfill|delete|clear-unrecoverable`、`archive runs list|get|cancel`、`archive partitions list|get`、`import --target archive` |
| 资源与运维 › 监控告警 | 总览、到达历史、主机资源、告警屏蔽 | `monitor health|arrival|hosts|host-metrics|mute|unmute|mute-status`、`doctor alerts`、`eventbus overview|streams|consumers|consumer|events` |
| 资源与运维 › 主机工作台、服务管理 | 查询、诊断与重启；增删启停只走 setup | `host list|deployments|routes|catalog|diagnostics|reboot`、`host agent status|run-once --host`、`setup hosts|deploy …`（启停与移除改 `moox.toml` 后部署） |
| 资源与运维 › 日志中心（“关键事件”页签） | 采集标的变更、计划生效、登录等关键事件 | `logs query 'event:*'`（按事件名 `logs query 'event:=collector_subject_change'`） |
| 资源与运维 › 日志中心（“程序日志”页签） | 按条件或 LogsQL 查日志、统计、持续看新日志、按级别分桶计数、各字段常见取值、按链路号查 | `logs query|tail|hits|facets [LogsQL]`（写法见 [`logs-query.md`](logs-query.md)；日志中心不可用时 `setup logs`） |

常用写法：

```bash
# 因子：校验表达式、创建定义、加成员、启用、补算
./bin/moox-cli factor validate --spec-file my.yaml
./bin/moox-cli factor create --factor-id ma --name 均线 --spec-file my.yaml
./bin/moox-cli factor member add --space-id <空间> --task-id <任务> --factor-id ma --param window=20
./bin/moox-cli factor member enable --space-id <空间> --task-id <任务> --member-key ma__60
./bin/moox-cli factor recalc submit --space-id <空间> --avoid auto --task-id <任务> --from 2026-10-01T00:00:00Z --to 2026-10-02T00:00:00Z

# 策略：校验 DSL、创建定义与实例（实例新建后停用，确认无误再启用）
./bin/moox-cli strategy validate --space-id <空间> --dsl-file s.yaml --factor-task spot=<任务>
./bin/moox-cli strategy create --dsl-file s.yaml
./bin/moox-cli strategy instance create --space-id <空间> --strategy-id <ID> --factor-task spot=<任务>   # 混合市场再加 --factor-task swap=<任务>
./bin/moox-cli strategy instance enable --space-id <空间> --instance-id <ID>        # 先预览，确认后加 --yes

# 模拟盘串联：建模拟账户 → 建组合 → 加成员（默认只预览，加 --yes 执行）
./bin/moox-cli trade paper create --space-id crypto --account-name paper-swap --exchange binance --markets '["swap"]' --margin-mode CROSS --initial-balance 10000 --yes
./bin/moox-cli trade logical create --space-id crypto --name paper-main --environment ACCOUNT_ENVIRONMENT_PAPER --yes
# 若新账户会话尚未完成首次同步，add-member 会被拒绝；先执行 trade account sync 或稍后重试：
./bin/moox-cli trade account sync --space-id crypto --account-id <账户ID>
./bin/moox-cli trade logical add-member --space-id crypto --logical-account-id <组合ID> --account-id <账户ID> --enabled --priority 1 --yes

# 日志：最近 1 小时的错误与关键事件；按管理台报错里的链路号查一次调用经过的日志；持续看某个组件的新日志
./bin/moox-cli logs query --important --component trade --since 1h
./bin/moox-cli logs query --trace <链路号> --since 2h --order asc
# 一页没看完（has_more 为 true）时接着翻：start、end、next_cursor 取上一次的输出，不能再用 --since
./bin/moox-cli logs query --trace <链路号> --order asc --start <start> --end <end> --cursor <next_cursor>
./bin/moox-cli logs tail --component storage-primary --level warn,error,fatal
# LogsQL（整段单引号；写法与更多例子见 logs-query.md）：按组件、主机统计错误；某组件的错误按调用位置排前几；云函数各空间距收盘的取数耗时分位数
./bin/moox-cli logs query 'level:error | stats by (component, host) count() as n | sort by (n desc) limit 20' --since 6h
./bin/moox-cli logs query '{component="storage-view"} level:error | stats by (caller) count() as n | sort by (n desc) limit 10' --since 24h
./bin/moox-cli logs query '{component="scf-collector"} log_type:=market_fetch_batch batch_kind:=realtime | stats by (host, frequency) count() as n, quantile(0.5, since_close_fetch_end_ms) as p50, quantile(0.9, since_close_fetch_end_ms) as p90, max(since_close_fetch_end_ms) as max' --since 1h

# 破坏性：先预览，给用户确认后再加 --yes
./bin/moox-cli factor task delete --space-id <空间> --task-id <任务>
./bin/moox-cli factor task delete --space-id <空间> --task-id <任务> --yes
```

## gateway call（兜底）

没有专用命令的底层接口，用 `gateway call` 直接调用。目前是 Storage 数据面（`trpc.moox.storage.PrimaryStore` 的 `ReadRows`、`ReadDatasetChanges` 等底层读写；按标的计数用 `data rows count`）和下面的人工结束钱包划转记录：

```bash
# 列出可调用的服务与方法（读内嵌服务目录，不连网），可带关键字过滤；会标出只读/写、moox-cli 是否有权调用、是否被 gateway call 禁用
./bin/moox-cli gateway methods
./bin/moox-cli gateway methods storage

# 调用：服务写完整名称；--data 是 JSON，@文件 读文件，- 读标准输入；--host 只调用指定主机上的服务
# --space-id 是请求携带的空间：服务目录里标 global 的方法不分空间（如 FactorMgr.GetFactor、ListFactors），可省略；标 space_optional 的方法（如 FactorMgr.ListFactorTasks）带上时按空间过滤或裁剪、省略时不按空间；其余方法必填
# 直调分空间的 trpc.moox.storage.* 方法时，--data 里还要写明与 --space-id 相同的 space_id，缺了或不一致不发请求
./bin/moox-cli gateway call trpc.moox.storage.PrimaryStore ReadRows --space-id crypto --data @请求.json
```

- 业务失败（`ret_info.code` 非 0，`0` 或 `SUCCESS` 才算成功）时先打印响应、再以非 0 退出。
- **写方法不带 `--yes` 只预览**（输出将要发出的请求）：把预览给用户看，确认后再加 `--yes`；`gateway methods` 标为“写”的都算，只读方法不受影响。
- **`gateway call` 不能调用返回密钥明文、完整 webhook 或密钥/通知渠道管理的方法**（`SecretMgr.GetSecretValue`、`SecretMgr.ExportSecrets`、`SecretMgr.ImportSecrets`、`MonitorMgr.ListNotificationChannels`、`MonitorMgr.AddNotificationChannel`、`MonitorMgr.UpdateNotificationChannel`、`MonitorMgr.DeleteNotificationChannel`、`MonitorMgr.ExportNotificationChannels`、`MonitorMgr.ImportNotificationChannels`），也拒绝密钥的新建、修改、启停、删除与初始写入（`CreateSecret`、`UpdateSecret`、`ToggleSecretStatus`、`DeleteSecret`、`EnsureInitialSecret`，由用户在管理台操作或专用初始化流程使用）：云账户凭证、密钥与通知渠道备份与恢复由专用命令（如 `setup backup`、`setup install`）在进程内使用，通知渠道请用户到管理台「资源与运维 › 监控告警」的“消息通知设置”查看或修改。
- 请求字段以 `modules/<模块>/proto/*.proto` 为准；非游标列表接口全仓统一使用 `{"page":{"page":1,"size":50}}`。

### 人工结束钱包划转记录（`trpc.moox.trade.TradeConsoleService` 的 `ResolveWalletTransfer`）

币安普通账户的钱包划转超过 10 分钟还没有对账出结果时，监控会发 `transfer_failing` 告警，这个账户在此期间不会再发起新的划转。告警标签是固定文字（只有账户名，不带划转编号和金额，带变化的值会让指标序列不断增长）；划转编号、金额和资产只在 Trade 日志正文里：用 `setup logs --host <Trade 所在主机> --component trade --lines 2000` 搜“交易划转”和“划转编号”。这是**用户自己判断**的操作：先请用户到交易所的划转记录里核对这笔划转有没有到账，用户确认结果后再调用，Agent 不代用户判断到账与否。

```bash
# 不带 --yes 只预览请求；用户确认后加 --yes。result 到账填 COMPLETED，没到账填 FAILED；note 是核对说明（可不写）
./bin/moox-cli gateway call trpc.moox.trade.TradeConsoleService ResolveWalletTransfer --space-id crypto --data '{"transfer_id":"<Trade 日志里的划转编号>","result":"COMPLETED"}' --yes
```

- 只处理超过 10 分钟的未结记录；已经被自动对账或另一次人工处理结束的记录原样返回（`already_settled` 为真），不报错。
- 记 `FAILED` 不计入连续失败，这个目标可以重新发起划转；记 `COMPLETED` 之后照常等现货钱包快照追上再买入。

## 密钥（trpc.moox.ops.SecretMgr）

只用 `secret list` / `secret show` 查看有哪些密钥（不返回明文）。新建、修改密钥会让明文经过 Agent，**不要代用户写入**：请用户在管理台“系统设置 › 密钥管理”页自己填写。
