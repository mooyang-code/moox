# moox-monitor

健康检查与告警：组件上报、服务指标与主机快照接入、数据集与行情新鲜度、告警屏蔽，以及企业微信、飞书、钉钉与通用 Webhook 通知。各服务的日志在日志中心（`modules/logcenter`），不在这里。

设计文档：[监控](../../docs/模块/监控.md)

## 构建与测试

```bash
./scripts/build/build.sh monitor
go test -count=1 ./modules/monitor/...
```

## 配置

`config/app.yaml`、`config/trpc_go.yaml`；schema 在 `schema/monitor.sql`，服务启动时应用。

Collector 任务结果清单与 Storage 调用共用进程持有的网关客户端，按 Directory 选择 CollectMgr。清单路由不从配置或环境变量指定。网关客户端在启动时打开、进程退出时关闭，不看启用了哪些检查；任务结果清单也不随 K 线新鲜度检查的开关关闭（数据集新鲜度要用清单里的市场交易日历），开关只决定是否运行 K 线新鲜度检查。

SysDeploy 的 `ListHosts`、`ListDeployments` 也复用上述进程客户端；按需 Doctor 调用使用同一客户端。组件目录用 Monitor 自己内嵌的那份，不向 Admin 要、不校验 SHA-256，内嵌目录里没有的组件照主机网关的做法忽略。Monitor 分页读取主机与部署，并保存完整拓扑与网关观测。

MonitorMgr 管理接口使用 loopback 原生 tRPC 11410，经主机网关调用；健康端口 11409 只听 127.0.0.1。
