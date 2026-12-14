# 日志上报规范（开发者）

基于 MooX 源码开发、需要把日志交给日志中心时按本篇做。只查日志看 [`logs-query.md`](logs-query.md)。
本篇与仓库里的 `docs/模块/日志上报规范.md` 内容一致，改一处时两处一起改。

## 1. 压缩：框架已经做好，上报端不要自己压

| 路段 | 是否压缩 |
| --- | --- |
| 组件与 `moox-logcenter` 同机（控制机上的组件） | 不压缩：`gatewayclient` 直连回环端口 |
| 组件在别的主机（含经 control 中转） | 压缩：zstd 加训练字典（`packages/wirecompress`） |
| 云函数到入口主机网关，再到控制机 | 压缩：同上 |
| 日志中心落盘 | 压缩：按列 zstd |

跨主机压缩由 `gatewayclient` 固定打开，没有开关。上报端不要对 `IngestReq` 或字段值再做 gzip、zstd、base64：框架内置的 gzip 等算法会被拒绝，自己压过的内容在管理台里也无法检索。
核对压缩效果看非控制机组件指标里的 `moox_wirecompress_bytes_total{use="trpc"}`，比较 `kind="raw"` 与 `kind="compressed"`。

## 2. 常驻组件怎么接入

1. `main` 里空白引入 `packages/logship`（`scripts/check/check-logship.sh` 检查）。不用改 `trpc_go.yaml` 的日志配置，但服务端过滤器列表要列上 `tracectx`。
2. 在 `packages/servicecatalog/catalog.yaml` 里，把组件加进 `trpc.moox.logcenter.LogCenter` 的 `Ingest` 调用名单。
3. 照常用 tRPC 的 `log` 写日志。Info 及以上自动上报，Debug 只留本机。

不要自己拼 `IngestReq`：限速、攒批、去重与重发都在 `logship` 里。

### 2.1 怎么写一条日志

- 请求处理里用带上下文的写法（`log.InfoContextf(ctx, …)`），链路号自动带上。
- 后台循环每一轮开头 `ctx := tracecontext.Start(base, "")`；不要在长期使用的上下文上反复调 `log.WithContextFields`。
- 消息用中文，写清对象、动作和原因；不写密钥、口令、令牌、带签名的 URL 或完整的 webhook。
- 级别：`info` 记状态变化；`warn` 记能自行恢复或已降级的问题；`error` 记需要人处理的失败；`fatal` 只用于进程无法继续。
- 高频路径不要逐条打 Info：每个进程限速平均每秒 1000 条（突发 1 万条），超出或队列满时丢弃。

### 2.2 关键事件

带事件名的日志进高优先队列，在“日志中心 › 关键事件”里能单独看到。只给状态变更和有副作用的动作用（启动、暂停恢复、名单变更、登录等）。

```go
logsink.Event(ctx, "collector_fetch_plan_applied", "采集计划已生效",
	log.Field{Key: "space_id", Value: spaceID},
	log.Field{Key: "plan_id", Value: planID})
```

- 事件名用下划线连写的小写英文：`<模块>_<事情>`。新增前对照`docs/模块/日志中心.md`第 5 节的事件表，避免重名。
- 属于某个空间的事件带字段 `space_id`。
- 日志只保留 7 天（默认），需要长期追溯的数据自己落库。

## 3. 短生命周期的上报端（云函数等）

不引 `logship`，复用本次调用的网关客户端直接调 `Ingest`，参照 `modules/collector/internal/serverless/market_data/runlog.go`：

- 流按稳定的维度划分（如 `scf-collector@<空间>`），不要按函数、调用或标的划分。
- 启动号在实例冷启动时生成；批次序号从 1 递增，记录序号在实例内递增。
- 返回前发一批，请求带 `no_wait`；缓冲设上限，超出丢最旧的，发送失败不重试。
- 组记录用 `logsink.Record`（从 zap 日志转）或 `logsink.Truncate`，先在本端截断，否则超限的行会被日志中心整行丢弃（第 4 节）。
- 记录类型放在固定字段（采集云函数用 `log_type`）。

新的外部身份同样要进 `Ingest` 调用名单。

## 4. 记录格式与限制

字段定义见 `packages/logship/logshippb/logship.proto`。两端处理不一样：常驻组件用的 `logsink` 先截断或去掉超限内容；日志中心**不截断**，收到超限的行就整行丢弃（计入响应的 `dropped`，不影响同批其他行）。

| 项 | 限制 | `logsink` 的处理 | 日志中心的处理 |
| --- | --- | --- | --- |
| `level` | `info`、`warn`、`error`、`fatal` | `dpanic`、`panic` 记成 `fatal` | 其他值丢行 |
| `message` | ≤ 4096 字节 | 截断 | 超限丢行 |
| `caller` | ≤ 1024 字节 | 截断 | 超限丢行 |
| `event` | ≤ 128 字节 | 截断 | 超限丢行 |
| `trace_id` | ≤ 256 字节 | 超长时去掉链路号 | 超限丢行 |
| `fields` 个数 | ≤ 32 | 按键名排序，多出的去掉 | 超限丢行 |
| 字段键 | 非空、≤ 128 字节、不是保留键 | 空键和保留键去掉，超长截断 | 不合格丢行 |
| 字段值 | ≤ 1024 字节 | 转成文本后截断 | 超限丢行 |
| `logged_at` | 保留期之内，且不晚于现在 10 分钟 | 取日志时间 | 超出丢行 |

保留键：`_time`、`_stream`、`_seq`、`_msg`、`level`、`caller`、`event`、`boot`、`trace_id`、`component`、`host`。

整批：`component`、`host`、`boot` 非空、≤ 128 字节、不含空白与控制字符，`component` 不含 `@`；`batch_seq` 从 1 起；一批最多 20000 条（`logsink` 每批最多发 5000 条）。不合格时整批返回 `INVALID_PARAM`。

**字段键必须是代码里写死的名字。** 标的、订单号、用户 ID 这类变量放在值里（`symbol=BTCUSDT`），不能当键。存储按列组织，键越杂，数据块切得越碎，内存和索引越大。

## 5. 上线前核对

```bash
./bin/moox-cli logs query --component <组件> --event process_started --since 10m
```

```bash
./bin/moox-cli logs query --component <组件> --since 10m
```

查不到时依次看：是否在 `Ingest` 调用名单里、进程标准错误里有没有 `logship:` 开头的行、指标 `moox_logsink_dropped_total{reason=…}`。
