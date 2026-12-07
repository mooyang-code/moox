# moox-logcenter

日志中心：收各组件上报的日志写进本地存储（按 UTC 日分区、按列存放、zstd 压缩、每块带布隆过滤器），给管理台与 moox-cli 按条件检索。部署在控制机。

设计文档：[日志中心](../../docs/模块/日志中心.md)；给接入上报的开发者看的格式规范：[日志上报规范](../../docs/模块/日志上报规范.md)

## 目录

| 位置 | 内容 |
| --- | --- |
| `cmd/logcenter` | 进程入口 |
| `internal/storage` | 存储引擎：分区、part、块、布隆过滤器、按代合并、保留期与磁盘上限 |
| `internal/ingest` | 写入：逐行校验、按“流 + 启动号”去重、成组提交（落盘后才回成功） |
| `internal/query` | 查询：结构化条件编译成过滤树、排序与游标翻页、按时间分桶计数 |
| `internal/rpc` | `trpc.moox.logcenter.LogCenter` 的 `Ingest`、`Query`、`Hits` |
| `internal/bootstrap` | 配置、启动与退出顺序、指标、自己的日志写本地存储 |
| `proto` | 服务定义与生成代码；`Ingest` 的消息在 `packages/logship/logshippb` |
| `test` | 起真实进程的端到端测试：写入、查询、`Hits`、`kill -9` 后重启 |
| `third_party/victorialogs` | 移植自 VictoriaLogs 的文件说明与许可证 |

## 构建与测试

```bash
./scripts/build/build.sh logcenter
go test -race -count=1 ./modules/logcenter/...
```

`test` 里的端到端测试会先编译 `moox-logcenter`；设了 `MOOX_LOGCENTER_E2E_BINARY` 时直接用这个二进制。

## 配置与端口

程序参数 `-config config/app.yaml -conf config/trpc_go.yaml`。`app.yaml` 的参数（数据目录、保留天数、磁盘上限、落盘间隔、查询时限与内存上限、查询并发数）见设计文档；部署渲染改写 `data_dir`，手工调整用 `moox.toml` 的 `[overrides."logcenter"."app.yaml"]`。

服务 11460（原生 tRPC，只听 127.0.0.1，经主机网关调用），健康 11461（`/healthz`、`/readyz`、`/metrics`），Prometheus 12980。进程内存软上限 512MiB 写在代码里。

写入与落盘路径不写日志，出错只计数或写标准错误；落盘失败时写一行标准错误后退出，由 systemd 重启。
