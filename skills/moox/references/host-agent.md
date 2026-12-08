# Host Agent 运维

Host Agent 是主机服务：官方发布包当前仅提供 `linux/amd64` 服务端部署包（详见 [install.md](install.md)；`hostagent` 源码本身也兼容 Linux `arm64` 交叉编译）。它采集 CPU、内存、文件系统、磁盘、网络与 Top 进程指标，每分钟经本机网关调 Monitor 的 `SyncHostAgent` 把 `HostMetric` 报给 Monitor 并同步告警策略缓存（落盘于 `<部署根>/data/host-agent/host-policy.json`）；不连 EventBus，不保存 SQLite、outbox 或重放队列。

## 安装

Host Agent 与 Host Gateway 是每台主机都有的主机级组件，不写在 `[deployments]` 里，随 `moox-cli setup deploy --host <主机ID>` 一起装（systemd 用户服务 `moox-host-agent`）。
部署给它这台主机的身份（主机签名密钥，经本机网关调用 Monitor 用），配置在 `<部署根>/config/host-agent/app.yaml`；没有 EventBus 凭据。
完整部署与主机登记顺序见 [`install.md`](install.md) 与 [`host-registry.md`](host-registry.md)。

## 验收和升级

```bash
./bin/moox-cli setup status --host <主机ID>          # host-agent 是 active
./bin/moox-cli setup logs --host <主机ID> --component host-agent --journal
./bin/moox-cli host agent status --host <主机ID>     # 经控制机网关查看上报状态与最近同步时间（只出站主机也可用）
./bin/moox-cli host agent run-once --host <主机ID>   # 立即触发一次主机指标采集与上报
```

健康端口只听 127.0.0.1、不验签：在目标机上 `curl http://127.0.0.1:11425/readyz` 即可，远程连不上；操作电脑上用 `moox-cli doctor bootstrap --node <主机ID>` 经 SSH 代为请求，或用 `host agent status --host <主机ID>` 经控制机网关查询。

升级：`setup deploy --host <主机ID> --component host-agent`（见 [`source-deploy.md`](source-deploy.md)），二进制、配置和凭据一起更新。

## 凭据

Host Agent 只用主机签名密钥（随身份包签发），没有 EventBus 令牌，EventBus 口令轮换与它无关。快照报不出去时先看本机网关与控制机是否可达
（`moox-cli setup logs --host <主机ID> --component host-agent`）。直推兜底告警的触发阈值：

- **控制机或 Monitor 不可达**：非控制机连续 3 次（约 3 分钟）同步 `SyncHostAgent` 失败时，直接向已同步的告警通知渠道推送告警。
- **Monitor 反复重启**：10 分钟内检测到 Monitor 上报的启动时间变化达到 3 次时，直接推送“Monitor 反复重启”告警。
