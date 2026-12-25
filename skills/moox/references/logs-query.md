# 日志中心查询（LogsQL）

各常驻组件与采集云函数的日志都在日志中心（控制机上的 `moox-logcenter`，保留 7 天）。`moox-cli logs` 用结构化条件或一段 LogsQL 查询；
简单的按组件、级别、链路号查用条件参数就够了（见 [`api-recipes.md`](api-recipes.md)），要组合条件、排序、统计、求分位数时写 LogsQL。
LogsQL 是 VictoriaLogs v1.55.0 LogsQL 的子集，下面没列的写法会报中文错误（如“暂不支持管道 extract”），不会悄悄忽略。

本文的示例都在本机样本上实际跑过：`modules/logcenter/internal/query/skill_examples_test.go` 逐条执行 `logsql` 代码块里的每一行、命令里的 LogsQL（要求有结果）和第 2 节速查表里的每个写法（要求不报错），改本文时同步跑这个测试。

## 1. 命令

```bash
./bin/moox-cli logs query 'level:error | stats by (component) count() as n | sort by (n desc) limit 10' --since 6h
./bin/moox-cli logs hits '{component="trade"} level:error' --since 24h
./bin/moox-cli logs facets '{component="scf-collector"} log_type:=market_fetch_item_failure' --since 2h
./bin/moox-cli logs tail '{component="storage-view"} level:in(warn, error, fatal)'
# 以 - 开头的 LogsQL 前面加 --，否则会被当成命令参数
./bin/moox-cli logs query --since 1h -- '-component:=storage-view level:error'
```

- **位置参数是一段 LogsQL**，整段用单引号括起来（`|`、`*`、`!`、`(`、`"` 都会被 shell 处理）；与条件参数（`--component`、`--level`、`--important`、`--trace`、`--field` 等）不能同时用。
- **时间范围必填**：`--since`（默认 `1h`）或 `--start`/`--end`（RFC3339，或 UTC 的 `2026-12-04`、`2026-12-04T08:00` 简写）。LogsQL 里的 `_time` 只能在这个范围里再收窄，要查更早的就放宽 `--since` 或给 `--start`。
- **`logs query` 的输出**：
  - 纯过滤（可以带 `| fields`）：`start`、`end`、`logsql`、`rows`、`next_cursor`、`has_more`，每页 `--limit` 行（默认 100，最多 1000）。`has_more` 为真时把 `start`、`end` 原样传给 `--start`、`--end`，`next_cursor` 传给 `--cursor` 接着翻。
  - 带其他管道（`sort`、`limit`、`offset`、`filter`、`top`、`uniq`、`stats`）：一次返回全部结果、不翻页、没有游标。行结果输出 `rows`（最多 1000 行），`stats`、`top`、`uniq` 输出 `columns` 与 `table`（值都是文本，最多 1 万行）。这时 `--limit` 不起作用，用 LogsQL 的 `limit`；`--order`（默认 `desc`）决定 `limit`、`offset` 从新的一头还是旧的一头取。
- `logs hits`（按级别分桶计数）与 `logs facets`（component、host、level、caller、event 各自的前 10 个取值）只用 LogsQL 的过滤部分，管道不起作用。
- `logs tail` 的 LogsQL 只能是过滤条件，带管道报错。

## 2. LogsQL 速查

| 类别 | 写法 |
| --- | --- |
| 时间 | `_time:5m`（最近 5 分钟）、`_time:1h30m`、`_time:[2026-12-04T08:00:00Z, 2026-12-04T09:00:00Z)`、`_time:2026-12-04`；不带时区的按控制机本地时区 |
| 流 | `{component="storage-view", host="storage"}`、`{component in ("trade", "strategy")}`、`{component not_in ("logcenter")}`、`{component=~"storage.*"}`、`{host!="trading"}`、`{host!~"stor.*"}`、`_stream:{host="control"}` |
| 消息 | 词 `timeout`、短语 `"fetch failed"`、前缀 `time*`、子串 `*超时*`、正则 `~"conn.*refused"`、不分大小写 `i(timeout)`、`i(time*)`、整条等于 `="fetch ok"`、整条前缀 `="fetch"*` |
| 字段 | `level:error`（词）、`level:=error`（整值等于）、`level:in(error, fatal)`、`fetch_ms:>1000`、`fetch_ms:<=200`、`fetch_ms:range[1000, 5000]`、`event:""`（为空）、`event:*`（非空）、`caller:~"view/.*"`、`caller:view*` |
| 逻辑 | `level:error AND (*超时* OR timeout)`、`NOT level:info`、`-level:info`、`!level:info`（空格等于 AND；# 到行尾是注释） |
| 管道 | `fields _time, _msg`（别名 keep）、`sort by (_time desc) limit 20`（别名 order）、`limit 10`（别名 head）、`offset 10`（别名 skip）、`filter level:error`（别名 where，可省略关键字）、`top 5 by (caller)`、`uniq by (component, host) with hits limit 50`、`stats count()` |
| 统计 | `count()`、`count(trace_id)`（非空的行数）、`count_uniq(trace_id) limit 1000`、`sum(fetch_ms)`、`avg(fetch_ms)`、`min(_time)`、`max(fetch_ms)`、`median(fetch_ms)`、`quantile(0.9, fetch_ms)`、`stats by (component, level) count() as n`、`stats by (_time:5m) count()`、`stats by (_time:1h offset 30m) count()`；结果用 as 起名，不起名时列名就是写法本身（如 `count(*)`） |

- **字段名**：不写字段名作用于消息 `_msg`。内置列是 `_time`、`_msg`、`level`、`caller`、`event`、`trace_id`、`boot`（启动号）、`_stream`；
  `component`、`host` 是按流名取值的虚拟字段，与 `_time`、`_stream` 一样能用在过滤、`sort`、`stats by`、`fields`、`top`、`uniq` 里。其余是各条日志自己的字段（第 3、4 节）。
- **匹配**：词、前缀按词边界（字母、数字、下划线以外的字符）匹配，区分大小写：`timeout` 不匹配 `timeouts`，要子串写 `*timeout*`。
  含汉字的词、短语、前缀按子串匹配（`跟随` 能匹配“跟随应用行变更”，VictoriaLogs 不能）。按整值查用 `字段:=值`，值里有空格、`|`、`:` 等符号时加双引号。
- **数值**：比较、`range`、`sum`、`avg` 只认十进制数，取不到数的值不算匹配或跳过；`min`、`max`、`quantile` 按值比较（整数、RFC3339 时间、数值按值，其余按自然序）。
- **与 VictoriaLogs 的差别**：
  - `_time` 只能写在顶层（用空格或 `AND` 与其他条件连接），写在 `OR`、`NOT` 之下或 `filter` 管道里报错；
  - `sort` 必须带 limit，最多 1000；
  - 只支持上表的管道与统计函数，`extract`、`unpack_json`、`stream_context`、`math`、`format`、`rename`、`histogram` 等报“暂不支持”；
  - 含汉字的匹配按子串（见上）。

## 3. 内置列、组件与常用字段

| 列 | 说明 |
| --- | --- |
| `_time` | 上报端的日志时间；输出里是 `time`（UTC，到毫秒）与 `logged_at`（毫秒） |
| `_stream` | 流：`{component="…",host="…"}`，一个组件在一台主机上的进程是一条流 |
| `component`、`host` | 组件与主机 ID（虚拟字段，取自流名） |
| `level` | `info`、`warn`、`error`、`fatal`（Debug 不上报） |
| `_msg` | 消息；很多消息以一个英文标识开头（如 `market_data_scf_panic`、`collector_lifecycle_changed from=… to=…`），可以按这个词查 |
| `caller` | 调用位置，形如 `view/follow_apply.go:308` |
| `event` | 关键事件名，没有事件的记录为空 |
| `trace_id` | 链路号：一次请求、一条事件的处理、一轮后台循环一个号，经网关与 EventBus 传给下游；云函数是这次调用的请求 ID，补采是块 ID（格式见表下方，查时要加双引号） |
| `boot` | 上报进程的启动号：进程重启后换新号 |

补采的块 ID 用竖线分隔各段，按它查链路号时整段加双引号：

```text
bf|<任务>|<数据集>|<周期>|<标的>|<秒>
```

- **组件**（`component`）：`admin`、`monitor`、`eventbus`、`collector`、`collector-stream`、`factor-mgr`、`factor-engine`、`strategy`、`trade`、`storage-primary`、`storage-view`、`archive-mgr`、`archive-worker`、`egress-proxy`、`host-gateway`、`host-agent`、`logcenter`，采集云函数是 `scf-collector`（第 4 节）。主机是 `moox.toml` 里的主机 ID。
- **关键事件**（`event`）：`process_started`（进程启动，字段 `version`，消息“<组件> 启动（版本 …，启动号 …）”）；`lifecycle_pause`、`lifecycle_resume`、`lifecycle_release`（模块暂停、恢复、放行，消息里带 `module=… kind=… by=… reason=…`）；`collector_subject_change`（采集名单变化，字段 `space_id` 与 `action`：计划换份是 `replace`、`append`（另有 `plan_id`、`dataset_id`、`frequency`、`added`、`removed` 条数、`added_subjects`、`removed_subjects` 标的符号、`count` 这份的标的总数、`effective_period`），名单干预是 `exclude`、`include`（另有 `market_type`、`subjects` 标的符号、`requested` 本次请求的标的数、`operator`、`reason`、`expires_at`，解除排除还有 `removed` 实际删掉的排除行数））；`collector_fetch_plan_applied`（采集计划生效，字段 `space_id`、`plan_id`）；`admin_login`（登录成功，字段 `username`、`ip`、`user_agent`，不属于任何空间，所以 `space_id` 为空）。
  标的符号在 `added_subjects`/`removed_subjects`/`subjects` 里（逗号分隔，超过 1024 字节会按 UTF-8 边界截断，条数字段兜底），
  按标的查人工排除记录的写法见第 5 节。关键事件只保留 7 天（和别的日志一样），更早的采集名单变化查不到了；
  当前仍生效的排除用 `collector subjects exclusions` 看。
- **常用字段**：事件消费的日志带 `event_id`（消息 ID），策略结果落库之后的日志带 `result_id`；其余信息多在消息正文里，按词或子串查。
- “只看错误与关键事件”（`--important`）对应 `(level:in(error, fatal) OR event:*)`。

## 4. 云函数日志

采集云函数的日志：流是 `scf-collector@<空间>`（主机是空间 ID，不按函数分流），`trace_id` 是这次调用的请求 ID（定时触发是运行时的请求 ID，补采是块 ID）。
记录类型在普通字段 `log_type` 里，不写 `event` 列，所以不进“只看错误与关键事件”。函数里打的 Warn 及以上的程序日志也报上来，它们没有 `log_type`（用 `log_type:""` 选出）。
每次调用在提交之后尽力发一批，发不出去就丢，**条数不能当调用次数用**。

| `log_type` | 级别 | 字段 |
| --- | --- | --- |
| `cold_start` | info | `function`、`region`、`version`、`code_package_id`、`num_cpu` |
| `market_fetch_batch` | info | 公共字段；规模与总耗时 `planned`、`failed`、`fetch_ms`、`window_left_ms`；距收盘 `since_close_start_ms`、`since_close_fetch_end_ms`；单项耗时 `item_p50_ms`、`item_p90_ms`、`item_max_ms`、`queue_max_ms`、`connect_p90_ms`、`tls_p90_ms`、`ttfb_p50_ms`、`ttfb_p90_ms`；调度 `timer_late_ms`、`entry_to_start_ms`、`sched_lag_max_ms`；限额 `used_weight`；失败 `fail_total`；合成文本 `phase_max`、`fail`、`http`、`runtime` |
| `market_fetch_item_failure` | warn | 公共字段；`subject_id`、`symbol`、`provider`、`outcome`、`error_type`、`error`（≤ 600 字节）、`attempts`、`fetch_ms`、`window_start`、`window_end` |
| `market_fetch_item_slow` | info | 公共字段；`subject_id`、`symbol`、`provider`、`endpoint`、`remote_addr`、`outcome`、`http_status`、`attempts`、`http_requests`、`conn_new`、`conn_reused`、`fetch_ms`、`queue_ms`、`dns_ms`、`connect_ms`、`tls_ms`、`ttfb_ms`、`attempt_trace`、`since_close_start_ms` |
| `market_fetch_commit` | info（写入出错时 warn） | 公共字段；`rows`、`datasets`、`commit_ms`、`since_close_done_ms`、`error` |

- **公共字段**（除 `cold_start` 外）：`log_type`、`function`（函数名）、`batch_kind`（`realtime` 定时采集，`backfill` 补采）、`dataset_id`、`frequency`（如 `1m`、`5m`）。空值的字段不写。
- 以 `_ms` 结尾的都是毫秒数；`since_close_*` 是相对 K 线收盘时刻的偏移（取数开始、取数结束、写入完成），只在有收盘时刻的批次里有。冷启动的 `region` 取运行时的 `TENCENTCLOUD_REGION`，取不到时不写。
- `outcome`：`success`、`http_429`、`http_5xx`、`network_error`、`storage_error`、`provider_error`、`invalid_request`。
- `error_type`：取数出错时与 `outcome` 相同（`http_429`、`network_error` 等），只有行情源确认这一根没有 K 线时是 `no_closed_bar`（`outcome` 仍是 `provider_error`）；附加字段取不到时是附加字段 ID。其余环节的失败（标的代码、来源分配、规范化、数据不全、写入、时间用完等）不单独写失败项记录，只计入批次摘要的 `failed`，按 `log_type:=market_fetch_batch failed:>0` 查。
- 偏慢单项只记取数超过 1 秒或重试过的，每批最多 8 条（最慢的优先）。`attempt_trace` 逐次列出“域名:阶段:原因或状态码:耗时:new 或 reused<空闲毫秒>”，用分号分隔，每次后接 `|` 明细（`dns`、`c` 建连、`t` TLS、`w` 写完请求、`f` 首字节、`ip`、`pop`、`cache`、`skew`、`body`）。
- 合成文本形如 `phase_max=dns=12,connect=80,tls=95,ttfb=300`、`fail=timeout=3,reset=1,in_connect=2,on_reused=1,p50_ms=900,max_ms=3000`、`http=requests=…,attempts=…,retried=…,conn_new=…,conn_reused=…`、`runtime=proc_age_ms=…,invocation_seq=…,goroutines_max=…`，其中各项按词匹配，如 `fail:timeout` 选出有超时失败的批次。
- panic 会出现两次：带调用栈的 Error 记录随这一批发出，外层打的 `market_data_scf_panic` 随下一次调用发出。

## 5. 排查常用写法

把下面一行作为 `logs query '…'` 的参数，按需配 `--since` 或 `--start`/`--end`。`<空间>`、`<链路号>`、`<块ID>` 换成实际值。

**组件的错误**：

```logsql
{component="storage-view"} level:in(error, fatal)
level:error | stats by (component, host) count() as n | sort by (n desc) limit 20
{component="storage-view"} level:error | stats by (caller) count() as n | sort by (n desc) limit 10
level:in(warn, error) | top 10 by (caller)
{component="trade"} level:error | stats by (_time:10m) count() as n
_time:5m level:error
{component="trade"} (level:in(error, fatal) OR event:*)
level:error -component:=storage-view
{component in ("trade", "strategy")} (*下单* OR *拒绝*) | fields _time, component, level, _msg
i(timeout) level:warn | stats by (component) count() as n
```

**按链路号查全链路**（管理台报错里的“链路号”，或日志里的 `trace_id`），按时间正序看用 `--order asc`：

```logsql
trace_id:="<链路号>"
trace_id:="<链路号>" | stats by (component, host) count() as n, min(_time) as first, max(_time) as last
trace_id:="<链路号>" level:in(warn, error, fatal) | sort by (_time) limit 100
```

**按事件名与空间查关键事件**（管理台“日志中心 › 关键事件”发的就是这几种写法）：

```logsql
event:in("collector_subject_change", "collector_fetch_plan_applied") space_id:="<空间>"
event:="admin_login" space_id:""
event:* space_id:""
event:="collector_subject_change" action:="exclude" subjects:*BTC-USDT*
event:="collector_subject_change" | stats by (action) count() as n
```

**看某个关键事件的前后**：不支持 `stream_context`，分两步。先查出事件的时间与流，再用 `--start`/`--end` 在它前后各开几分钟查同一个组件或同一台主机：

```bash
./bin/moox-cli logs query 'event:* | fields _time, component, host, event, _msg' --since 24h
./bin/moox-cli logs query 'event:=process_started | stats by (component, host) count() as starts, max(_time) as last' --since 24h
./bin/moox-cli logs query '{host="control"} -level:info' --start <事件时刻减 5 分钟> --end <事件时刻加 5 分钟> --order asc
```

**云函数**：

```logsql
# 各空间距收盘的取数耗时分位数（只看定时采集）
{component="scf-collector"} log_type:=market_fetch_batch batch_kind:=realtime | stats by (host, frequency) count() as n, quantile(0.5, since_close_fetch_end_ms) as p50, quantile(0.9, since_close_fetch_end_ms) as p90, max(since_close_fetch_end_ms) as max
# 某个空间按小时看批次耗时
{component="scf-collector", host="<空间>"} log_type:=market_fetch_batch | stats by (_time:1h) count() as n, median(fetch_ms) as p50, quantile(0.99, fetch_ms) as p99
# 失败项按错误类型、按标的排前几
{component="scf-collector"} log_type:=market_fetch_item_failure | stats by (host, error_type) count() as n | sort by (n desc) limit 10
{component="scf-collector", host="<空间>"} log_type:=market_fetch_item_failure | top 10 by (subject_id)
{component="scf-collector"} log_type:=market_fetch_item_failure outcome:=network_error | fields _time, host, subject_id, provider, attempts, error
# 失败多的批次
{component="scf-collector"} log_type:=market_fetch_batch failed:>0 | sort by (failed desc) limit 20 | fields _time, host, dataset_id, frequency, planned, failed, fail
{component="scf-collector"} log_type:=market_fetch_batch fail:timeout | stats by (host) count() as n
# 偏慢单项：慢在哪个阶段、哪个域名
{component="scf-collector"} log_type:=market_fetch_item_slow | stats by (endpoint) count() as n, quantile(0.9, fetch_ms) as p90, max(ttfb_ms) as max_ttfb | sort by (n desc) limit 10
{component="scf-collector"} log_type:=market_fetch_item_slow fetch_ms:>3000 | fields _time, host, subject_id, endpoint, fetch_ms, attempt_trace
# 写入耗时与写入出错
{component="scf-collector"} log_type:=market_fetch_commit | stats by (host) quantile(0.9, commit_ms) as p90, max(since_close_done_ms) as last_done
{component="scf-collector"} log_type:=market_fetch_commit level:warn
# 冷启动：各空间的次数与代码包
{component="scf-collector"} log_type:=cold_start | stats by (host, code_package_id) count() as n
# 函数里的 Warn 以上程序日志（没有 log_type）
{component="scf-collector"} log_type:"" | fields _time, host, level, caller, _msg
```

**补采一块的全链路**：补采时 Collector 处理这一块的日志与云函数这次调用的日志用同一个链路号（块 ID）：

```logsql
trace_id:="<块ID>"
trace_id:="<块ID>" {component="scf-collector"} | fields _time, level, _msg, log_type, failed, error_type
{component="scf-collector"} batch_kind:=backfill log_type:=market_fetch_batch | stats by (host, dataset_id) count() as chunks, sum(failed) as failed, quantile(0.9, fetch_ms) as p90
```

## 6. 限制

- 时间范围必填，最早到保留期起点（7 天）；单个查询限时 30 秒、暂存结果 64MiB，超出报“查询超时”或“结果太大，请缩小时间范围或加条件”。
- 翻页：只有纯过滤（可带 `fields`）的查询翻页；带其他管道一次返回，行结果最多 1000 行、统计结果最多 1 万行、编码后不超过 3MB，超出报“结果太大，请缩小时间范围、加条件或减少分组”，带 `--cursor` 报错。
- `sort` 必须带 limit（写在 sort 里或紧跟一个 `limit` 管道），最多 1000；`stats` 最多 1 万组；`quantile` 每组最多取 1 万个样本；括号与 `NOT` 嵌套最多 100 层（报“括号或 NOT 嵌套超过 100 层”）。一段 LogsQL 最长 64KB，其中所有正则合计最长 1KB；每个字段列表（`fields`、`sort by`、`stats by`、`top`/`uniq by`、统计函数的参数）最多 100 个字段。
- `logs hits`、`logs facets` 只用过滤部分：查询里带 `| filter …` 时，柱状图、字段取值与列表的范围对不上。
- 按块跳过只对顶层的组件、主机条件和完整的词、短语、精确值有效；不含汉字的子串（`*abc*`）、正则、`i(…)`、数值比较要逐行判断，范围大时先用组件、主机或级别缩小。
