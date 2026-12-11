# 腾讯云分地域网络

采集云函数（SCF）写 Storage 走入口主机网关的外部入口（`11004`），不直连 Storage，也不连 EventBus，不创建云联网（CCN）。每个地域有两种访问方式：

- **vpc（默认）**：函数在地域的 VPC 里运行，经**同地域入口主机的私网地址**访问外部入口。
- **public**：用于没有 MooX 主机的地域。函数不绑 VPC，经**公网**连某台入口主机（一般是存储机）的公网地址加 `11004`。用它可以把东方财富的请求分散到更多地域的出口 IP 上。

## moox.toml 怎么写

- `[scf_plan.spaces.markets]` 列出每个市场使用的 SCF 地域。
- vpc 地域要有一台同地域的主机：`[hosts.<id>]` 配置了 `region` 与 `private_address`，并写了 `external_entry = true`（这台主机的网关开外部入口）。
- 入口主机必须是**普通云服务器（CVM）**，它所在的 VPC 就是 `scf_plan.regions.<region>` 里的 `vpc_id`。轻量应用服务器的内网在腾讯云内部单独的网络里，
  云函数绑不上（建函数报 `ResourceNotFound.Vpc`），要打通只能用云联网，而这里禁止云联网。2026-11-23 试过把广州的控制机（轻量服务器）开成入口，走不通。
  判断办法：按公网 IP 查 `DescribeInstances` 查得到就是 CVM，查不到多半是轻量服务器。
- vpc 地域：`[scf_plan.regions.<region>]` 写该地域的 `vpc_id`、`subnet_id`；同地域有多台带私网地址的入口主机时，用 `entry_host` 指定。`setup firewall`（首次部署时由 `setup install` 执行）会为入口主机的安全组只对私网网段（`10.0.0.0/8`、`172.16.0.0/12`、`192.168.0.0/16`）放行 `11004`，不依赖默认安全组是否放通内网。
- public 地域：`[scf_plan.regions.<region>]` 写 `network = "public"` 和 `entry_host`（必填，任何地域写了 `external_entry = true`、有公网 `address` 的主机），不能写 `vpc_id`、`subnet_id`。入口主机的安全组要对公网放行 `11004`（`setup firewall` 会自动为 public 地域引用的入口主机放行）。
- `network` 按地域生效，各空间共用：同一地域不能一部分空间走 VPC、一部分走公网。
- 公网方式的代价：外部入口是 tRPC 明文加签名，签名带防重放，公网上能看到的只有写入的行情内容；跨地域公网偶发丢包时写入会重试，最坏是某一期晚到或缺几只，由补采补上。
- 没被市场使用的地域也可以留在 `scf_plan.regions` 里，照样渲染网络与入口。**撤掉一个地域**按这个顺序：
  1. 从市场（和 `backfill_region`）里去掉它，保留 `[scf_plan.regions.<region>]`，部署 Collector 配置；退役函数在计划推进时还要用这个地域的网络与入口，缺了新计划建不出来。
  2. 确认新计划已生效（其余地域补建了函数、每期按时到齐）。这个地域的函数此时只停了定时器，没有删。
  3. 到腾讯云控制台删掉这个地域的函数和命名空间（这时它已不在计划的地域里，`collector function delete --region` 会拒绝）。不能先删函数：还在计划里的函数删了会被立即重建。
  4. 删掉 `[scf_plan.regions.<region>]` 并部署。

`./bin/moox-cli setup validate --file ./moox.toml` 会检查以上约束：vpc 地域缺少同地域入口主机、缺私网地址、`entry_host` 不在该地域，public 地域缺 `entry_host`、写了 VPC、入口主机没开外部入口或没有公网地址时直接报错。

## 为什么这样选：入口主机与网络方式（2026-12-11 调研）

给维护者说明设计意图，改默认配置或调整地域前先读这一节。

**数据怎么走。** 入口主机不是终点：云函数写到入口主机网关的 `11004`，入口主机再以 `host-gateway` 身份经 TLS 转给存储机的 `11003`（常驻 32 条连接，跨主机调用恒定压缩）。
入口主机和存储机不在同一地域时，这段转发走公网（跨地域私网不通），占入口主机的公网出口。

**只有 VPC 地域的入口主机需要私网信息。** 每台主机都有网关，`external_entry = true` 只决定开不开 `11004`，不要求 VPC。
`private_address`、`vpc_id`、`subnet_id` 只给“某个 vpc 地域的入口主机”用；公网地域的函数连 `entry_host` 的公网地址，入口主机不需要 VPC。

**交易机为什么当所在地域的 VPC 入口。** 交易机必须在中国大陆以外（直连币安、OKX），加密货币的 WS 采集本来就在它上面，写存储机要经它的网关转发，
它的公网出口一直被加密货币占着，而交易机一般只买很小的带宽。境外股票（如港股）的定时函数放在交易机所在地域、走私网接入，有两点好处：

- 同地域内网稳定：函数到入口不走跨地域公网，少了丢包与重试（存储机与控制机之间的跨地域公网有过成片丢包）；
- 不再从公网额外收一份数据：函数到交易机是私网，交易机只多出“转给存储机”的那一段，和加密货币共用同一组常驻连接。

不选“境外函数走公网直写存储机”的原因：交易机不参与这一点更好，但函数到存储机要跨地域走公网，稳定性差。钱不是决定因素（见下表）。

**入口地域跟着交易机走，不固定香港。** 规则是“交易机在哪个地域，就在哪个地域建 VPC 入口”。作者的交易机在香港，所以线上是 `ap-hongkong`；
交易机在新加坡、东京等地时同理。前提：交易机是 CVM（轻量服务器的内网云函数绑不上），所在地域支持云函数，同地域的其他主机在同一个 VPC。
不满足时这个地域改用公网方式（`network = "public"`，`entry_host` 指存储机），或者不在那里放函数。

**计费（以腾讯云价格计算器为准）：**

| 项目 | 价格 | 说明 |
|---|---|---|
| 云函数外网出流量 | 中国大陆、首尔、东京 0.8 元/GB，中国香港 1.0 元/GB | 只算函数往外发的数据；从外网读进来不算 |
| 云函数访问同地域 VPC 私网 | 不收流量费 | 不算外网出流量 |
| CVM 公网入流量 | 免费 | |
| CVM 公网出流量 | 按流量计费时香港 1.0 元/GB；按带宽计费时香港约 380 元/Mbps/月 | 带宽利用率低于 10% 时官方建议按流量计费 |
| CVM 入带宽上限 | 随购买带宽分配，小于 10 Mbps 时默认 10 Mbps | 交易机买得小，入方向仍有 10 Mbps |

量级：恒指 95 只的 5m 一天 66 根，压缩后一天几 MB，一个月不到 0.1 GB，走私网还是公网都是几毛钱。云函数向行情源发请求要开公网（`public_net_status`），两种方式都一样，请求很小。
所以选网络方式看的是稳定性和交易机出口，不看流量费。

**不启动空间不花钱。** Collector 只按已启用的采集任务生成计划，空间的任务都停用时计划里没有函数，云端一个也不建。`scf_plan` 里先写好港股、美股的地域，不启动就没有费用。

## 链路边界

| 链路 | 配置 | 规则 |
|---|---|---|
| SCF → 外部入口 | `MOOX_ENTRY_ADDRESS`、`MOOX_ENTRY_HOST`、`MOOX_CALLER_KEY_ID` / `MOOX_CALLER_KEY` | vpc 地域是同地域入口主机的私网地址加 `11004`，public 地域是 `entry_host` 的公网地址加 `11004`；入口主机 ID；`scf-collector` 的私钥在控制机上签发，Collector 写进函数环境 |
| SCF 函数网络 | `scf_plan.regions.<region>` 的 `network`、VPC/子网 | vpc 地域绑定该地域 VPC；public 地域不绑（原来绑着的会被清掉） |
| 上游交易所与行情源 | `public_net_status` | 需要访问公网时为 `ENABLE` |

## 禁止

- 不创建或复用 CCN，不调用 `ModifyInstancesVpcAttribute`。
- 不把 SCF 指向其他地域入口主机的私网地址；跨地域私网不通。
- 不修改管理台入口（Admin 的 9527）或 EventBus 目标来“配合”SCF 网络。
- SCF 网络与部署命令不修改 `moox.toml`；配置变更由 `config init/get/set/unset/encrypt` 等专用命令负责。日志和 JSON 不输出密码、SecretKey、签名密钥。

## 验收证据

- `collector function inspect --region <地域> --namespace moox-<空间>-plan --function <函数名>` 回读函数的 `vpc_id`、`subnet_id`、`public_net_status`、`entry_address`（public 地域 `vpc_id` 为空、`entry_address` 是入口主机公网地址）；`collector function list --drift` 不比较 VPC 和入口地址；
- 函数日志里认领与写入成功，Storage 能读回刚写入的数据。
