# 基础设施、生命周期与平台运维指南（Infra Ops）

本指南集中覆盖 MooX 平台级基础设施与日常高频运维场景：`egress-proxy` 出口代理、`host-gateway` 主机网关、`system` / `lifecycle` 暂停恢复与全库清空重积、`admin` 改密/弹页/证书续签/公钥/备份恢复、`monitor` 屏蔽与通知渠道、`factor-engine` 探查与离线工具，以及 `logcenter` 磁盘满应急。

---

## 1. 出口代理（`egress-proxy`）

`moox-egress-proxy` 部署在境外交易机（`trading`），仅监听回环 `11440`（健康端口 `11441`），是 Collector 访问受限外部行情接口（Binance、OKX）的唯一代理出口。

- **默认域名白名单**：未在 `moox.toml` 写 `[egress_proxy] http_domains` 时，默认放行：
  `["*.binance.com", "data-api.binance.vision", "openapi.okx.com", "api.hyperliquid.xyz", "api.hyperliquid-testnet.xyz"]`
- **匹配与安全规则**：
  - 支持精确域名和 `*.` 子域后缀（**`*.` 不匹配根域**）；不跟随 HTTP 重定向；不读系统代理变量；响应解压上限 32 MiB，单请求预算 60s。
  - 请求头仅放行 `Accept`、`Accept-Language`、`Content-Type`、`User-Agent`；另外**仅对 `api.binance.com`** 放行 `X-MBX-APIKEY`（供币安下架计划只读 Key 使用），其余头与 Cookie/Authorization 一律丢弃。
- **【关键必守】修改白名单必须同时部署两台主机**：
  `[egress_proxy] http_domains` 是数组，不能用 `config set`，直接编辑 `moox.toml` 修改后，**必须同时重部署 `trading`（出口代理）与 `control`（Collector）两台主机**——因为 Collector 仅把命中自己白名单的域名交给出口代理，漏部署任意一边都会请求失败或走错链路：
  ```bash
  ./bin/moox-cli setup deploy --file ./moox.toml --host trading --component egress-proxy
  ./bin/moox-cli setup deploy --file ./moox.toml --host control --component collector
  ```

---

## 2. 主机网关（`host-gateway`）

每台主机运行一个 `moox-host-gateway`，按内嵌服务目录和 Admin 快照做 ed25519 验签与 ACL 转发。

### 2.1 四端口职责

| 端口 | 监听 | 职责 |
| --- | --- | --- |
| `11003` | `0.0.0.0` (tRPC + TLS) | 跨主机调用入口；同端口按 ALPN 分流只出站主机的反向隧道（`moox-relay-attach`）与中转流（`moox-relay-open`）。 |
| `11002` | `127.0.0.1` (tRPC 明文) | 本机组件取目录（Directory）以及操作员 `moox-cli` 经 SSH 隧道接入的入口（照常验签）。 |
| `11004` | `0.0.0.0` (tRPC 明文+签名) | 外部入口（仅 `external_entry = true` 的主机开启），**只认 `scf-collector`**，不接受组件或 `moox-cli` 签名。 |
| `11012` | `127.0.0.1` | `/healthz`、`/readyz`、`/metrics`，不验签，防火墙不放行。 |

### 2.2 诊断与常见故障（90 秒快照过期 / 拒绝指标）

- **Admin 视角 vs 目标机本地磁盘快照交叉核对**：
  ```bash
  # Admin 视角：查看期望哈希、已应用哈希、最近拉取时间与反向隧道状态
  ./bin/moox-cli host routes --host-id storage

  # 目标机本地诊断（经 SSH 调 moox-host-gateway-cli；只出站主机须在局域网执行）
  ./bin/moox-cli host gateway routes --host storage
  ./bin/moox-cli host gateway check-config --host storage
  ./bin/moox-cli host gateway health --host storage
  ```
- **90 秒快照过期级联故障**：各主机网关每 5 秒向控制机拉一次快照；最近一次成功同步超过 **90 秒**后 `/readyz` 降级未就绪，触发 `ready:<host>:host-gateway`。若**控制机**网关停摆超 2～3 分钟，所有非控制机的指标与主机快照都会断送，触发一批“组件停止上报 / 主机失联”和 HostAgent 直推告警——此时看到控制机 `host-gateway` 异常即为根因，先恢复控制机网关。
- **外部入口拒绝排查**：目标机网关指标 `moox_gateway_external_denials_total{caller,service,method,reason}` 区分入口拒绝原因（`authentication`/`permission`/`replay`/`request_limit`/`metadata`/`not_entry`）与目标网关来源头拒绝原因（`origin_host`/`origin_identity`/`origin_method`）。
- **轮换签名密钥（无新旧并存，旧私钥立即作废；凡涉及线上 `<部署根>/secrets/` 的删除均须先向用户说明影响并由用户明确确认或亲自执行）**：
  - 换非控制机主机密钥：`./bin/moox-cli setup deploy --file ./moox.toml --host <主机ID> --rotate-host-key`（整机所有组件按序重启，约 5 秒后各网关自动认新公钥）。
  - 换控制机主机密钥：经用户确认后在控制机删除 `<部署根>/secrets/host.key`，再执行 `./bin/moox-cli setup deploy --file ./moox.toml --host control`。
  - 换云函数 `scf-collector` 密钥：经用户确认后在控制机删除 `<部署根>/secrets/scf-collector.key` 并重部署控制机；旧公钥会在约 5 秒内失效，重部署完成后立即对各云函数空间执行 `./bin/moox-cli collector fetch-plan trigger --space-id <空间>` 加速将新私钥下发到云函数环境变量。
  - 换操作电脑 `moox-cli` 公钥：在新电脑放好配置与 SSH 密钥后执行 `./bin/moox-cli setup operator --register`（原电脑立即失效）。

---

## 3. 生命周期（`lifecycle`）、系统启停（`system`）与全库清空重积

参与系统级编排的 4 个模块为 `collector`、`factor-engine`、`strategy`、`trade`（`factor-mgr` 与 `archive-mgr` 无模块级暂停；Monitor 的暂停即 `monitor mute`）。

### 3.1 严格顺序与常用命令

- **暂停顺序（下游 → 上游）**：`strategy` → `trade` → `factor-engine` → `collector`（先停下单，再停产数）。
- **恢复与放行顺序（先追赶、后放行，上游 → 下游）**：
  - `collector` 与 `trade`、`strategy` 立即进入追赶，`factor-engine` 等 `collector` 追平后再启动追赶；
  - `collector` 补齐暂停区间后自行放行；`factor-engine`、`trade`、`strategy` 必须等全部追平后按 `collector` → `factor-engine` → `trade` → `strategy`（**Trade 先于 Strategy**）统一放行。

```bash
# 系统级查看、暂停与恢复（pause 默认预览，--yes 执行；resume 幂等可中断重跑）
./bin/moox-cli system status
./bin/moox-cli system pause --reason "维护窗口" --yes
./bin/moox-cli system resume --timeout 30m

# 单模块生命周期控制（--module 支持 collector、factor-engine、strategy、trade，默认 factor-engine）
./bin/moox-cli lifecycle --module trade status
./bin/moox-cli lifecycle --module trade pause --reason "暂停实盘下单" --for 2h --yes
./bin/moox-cli lifecycle --module trade catchup
./bin/moox-cli lifecycle --module trade resume
./bin/moox-cli lifecycle --module trade release
```

### 3.2 生命周期 4 个高危踩坑

1. **Trade 实盘账户异常/凭证失效会卡死系统恢复**：`trade` 追平要求每个**已启用**实盘账户在最近 2 分钟内完成对账且就绪无错；若某个故障实盘账户长期连不上交易所，整个 `system resume` 不会放行策略（须先修好凭证、或在用户确认后将该账户置为 `DISABLED`，或确认后用 `system resume --release-partial --yes` 仅放行已追平模块）。
2. **手工暂停的空间卡住因子追赶**：若之前对某空间做过 `collector fetch-plan pause`，而该空间仍有启用的因子任务，`system resume` 时因子引擎永远等不到新数据、卡住放行——恢复前先 `factor task disable --yes` 停掉这些任务。
3. **`strategy` 在途目标未发完时 `system pause` 会中止在策略一步**：这是有意保护（防先停 Trade 导致在途目标丢失）；策略本身已切到暂停态，稍等几秒重跑 `system pause --yes` 即可继续。
4. **`lifecycle pause` 与 `system pause` 相互隔离**：单独手动暂停（`manual`）的模块不会被 `system resume`（仅恢复 `system` 暂停）误放行；且暂停期间 Trade 不撤已有挂单、不平仓，资产日报照常发送。

### 3.3 清空全部行情与因子数据重新积累（4 步法，缺一不可）

当测试环境整体清库重来（保留元数据、账户、密钥与策略定义）时，严格按顺序执行：

1. **停因子引擎**：`./bin/moox-cli setup stop --file ./moox.toml --host factor --component factor-engine --yes`（引擎持有缺口日志，防止继续写 Storage）。
2. **清空 Storage 行数据与 View 索引**：
   ```bash
   ./bin/moox-cli setup stop --file ./moox.toml --host storage --component storage-view --yes
   ./bin/moox-cli setup stop --file ./moox.toml --host storage --component storage-primary --yes
   ./bin/moox-cli host exec --file ./moox.toml --host storage -- \
     rm -rf /data/moox/data/storage-primary/pebble /data/moox/data/storage-view/view-indexes
   ./bin/moox-cli setup start-component --file ./moox.toml --host storage --component storage-primary --yes
   ./bin/moox-cli setup start-component --file ./moox.toml --host storage --component storage-view --yes
   ./bin/moox-cli doctor bootstrap --file ./moox.toml --node storage
   ```
   （若 `moox.toml` 改过 `deploy_root`，将 `/data/moox` 换成对应路径。）
3. **让 Collector 重新登记序列快照**：对每个有采集计划的空间执行（否则实时采集因快照缺失一直被拒，出现“补采能写、实时写不进”）：
   ```bash
   ./bin/moox-cli collector fetch-plan reregister --space-id crypto --yes
   ```
   （同时会清空该空间的补采水位与历史补齐记录，触发自动重补历史。）
4. **清空因子机全部本地数据状态并拉起引擎**（只出站因子机需在局域网执行；`reset-local-state` 会一次性删除本地 `seriesstore` 时序库及旧 Storage `store_id` 变更游标、`watermarks.json`、`param_cache.json` 与缺口日志，防止重启后因 `store_id` 断档阻塞在 `ErrChangeGap`）：
   ```bash
   ./bin/moox-cli factor engine reset-local-state --file ./moox.toml --yes
   ./bin/moox-cli setup start-component --file ./moox.toml --host factor --component factor-engine --yes
   ```

---

## 4. 管理后台（`admin`）：改密、弹页、证书、公钥与备份恢复

### 4.1 修改管理员密码（`setup set-password`）

`moox-cli setup set-password` 强制在**用户的交互式终端（TTY）**无回显输入并二次确认新密码（1～72 字节，拒绝管道与命令行参数），经 SSH stdin 更新控制机 `admin.db`，并自动原子加密写回本机 `moox.secrets.toml` 的 `admin.password`：

```bash
# 须由用户在自己的终端直接执行，Agent 不可代输密码
./bin/moox-cli setup set-password --file ./moox.toml
```

### 4.2 弹出 Web 管理台页面（`console open` / `secret open` / `monitor channel open`）

所有涉及密钥或通知渠道的新建、修改、删除操作均在 Web 管理台完成，可用命令直达目标页（无图形界面时自动降级输出 URL，也可加 `--print-only` 只打印链接）：

```bash
./bin/moox-cli console open             # 管理台首页（可选 home|secrets|monitor|logs|trade|paper|testnet|blocked）
./bin/moox-cli secret open              # 直达「系统设置 › 密钥管理」
./bin/moox-cli monitor channel open     # 直达「资源与运维 › 监控告警」配置通知渠道
./bin/moox-cli console open logs        # 直达「资源与运维 › 日志中心」
./bin/moox-cli console open blocked     # 直达「交易管理 › 下架名单」
```

### 4.3 证书巡检与续签

Admin 每 **5 分钟**巡检全部已登记主机的主机证书与 9527 网页证书：
- **9527 网页证书（1 年有效期）**：剩余不足 30 天时由 Admin 自动重签生效，无需人工干预（可经 `openssl s_client -connect <控制机>:9527 -servername <控制机> </dev/null 2>/dev/null | openssl x509 -noout -enddate` 查看到期时间）。
- **主机证书（5 年有效期，供 `host-gateway` 11003 与 `eventbus` 4222 共用）**：到期前 90 天触发 `attention:admin:certificate_expiring`（warning），缺失/无效触发 `attention:admin:certificate_invalid`（critical）。续签命令（根证书不变，其他主机不用动）：
  ```bash
  ./bin/moox-cli setup deploy --file ./moox.toml --host <主机ID>
  ./bin/moox-cli setup restart --file ./moox.toml --host <主机ID> --component host-gateway --yes
  # 若该主机部署了 eventbus，还需重启 eventbus（客户端自动重连）
  ./bin/moox-cli setup restart --file ./moox.toml --host <主机ID> --component eventbus --yes
  ```

### 4.4 网关签名公钥与备份恢复

```bash
# 查看控制机已登记的全部主机与外部身份签名公钥 / 删除废弃外部身份公钥
./bin/moox-cli host keys list
./bin/moox-cli host keys delete --identity <外部身份名> --yes

# 加密备份全部密钥与告警通知渠道到 moox.toml 同目录的 moox.backup（--verify 读回验收）
./bin/moox-cli setup backup --file ./moox.toml --verify

# 从本机 moox.backup 独立恢复密钥与/或告警渠道（默认只补缺不覆盖；--overwrite 覆盖；默认预览，--yes 执行）
./bin/moox-cli setup restore --file ./moox.toml --yes
./bin/moox-cli setup restore --file ./moox.toml --secrets-only --overwrite --yes
./bin/moox-cli setup restore --file ./moox.toml --channels-only --yes
```

---

## 5. 监控屏蔽与通知渠道（`monitor`）

```bash
# 只读列出已配置的通知渠道（Webhook URL 已在 CLI 进程内脱敏，不含签名密钥）
./bin/moox-cli monitor channel list
# 新增、修改或删除通知渠道弹出管理台页面操作
./bin/moox-cli monitor channel open

# 屏蔽告警推送（最长 24h；到期或 unmute 时自动补发一条静默期汇总）
./bin/moox-cli monitor mute --for 3h --reason "初始历史数据导入"
./bin/moox-cli monitor mute-status
./bin/moox-cli monitor unmute
```

> **`monitor mute` 两个重要例外（不会屏蔽）**：
> 1. **资产日报**（`SendDigest`）走独立发送器，屏蔽期间照常推送；
> 2. **非控制机 HostAgent 的两条直推告警**（“控制机或 Monitor 不可达”、“Monitor 反复重启”）直接读主机缓存推送，不经过 Monitor，不受屏蔽影响。

---

## 6. 因子引擎探查与离线维护（`factor engine`）

`factor engine` 下分两类命令，权限与网络边界不同：

### 6.1 网关 RPC 只读探查（随时可用，经控制机中转支持只出站因子机）

```bash
# 查看标的在因子引擎本地 Pebble 存储的最早与最新时间边界
./bin/moox-cli factor engine series-bounds --space-id crypto --dataset-id <数据集ID> --frequency 1m --subject-id BTC-USDT

# 查看因子引擎视角下数据集的字段类型与缺期填充规则（prev/zero）
./bin/moox-cli factor engine series-fields --space-id crypto --dataset-id <数据集ID> --frequency 1m

# 检查标的是否在因子引擎本地数据集的标签范围内
./bin/moox-cli factor engine check-subject --space-id crypto --dataset-id <数据集ID> --subject-id BTC-USDT
```

### 6.2 SSH 离线工具（只出站因子机需在局域网内执行；写操作须先停引擎）

```bash
# 估算引擎内存配置与 moox.toml [overrides."factor-engine"."engine.yaml"] 建议值（只读，无需停引擎）
./bin/moox-cli factor engine tune --tasks 6 --series 600

# 以下 4 个写命令会修改因子机本地 Pebble 库或状态文件，执行前必须先停引擎：
# ./bin/moox-cli setup stop --file ./moox.toml --host factor --component factor-engine --yes

# 离线与 Storage 保留期对账并重建变更日志位点（支持 --subject 局部对账；默认预览，--yes 执行）
./bin/moox-cli factor engine reconcile --task <因子任务ID> --yes

# 离线把因子机本地源数据从 Storage 回补到指定根数（默认预览，--yes 执行）
./bin/moox-cli factor engine backfill --task <因子任务ID> --bars 50000 --yes

# 离线仅清空因子机缺口日志（保留本地 seriesstore 与水位；默认预览，--yes 执行）
./bin/moox-cli factor engine reset-gap-log --yes

# 离线清空因子机全部本地时序库、变更游标、连续水位、参数缓存与缺口日志（Storage 全库清零重积第 4 步；默认预览，--yes 执行）
./bin/moox-cli factor engine reset-local-state --yes

# 完成后恢复因子引擎
./bin/moox-cli setup start-component --file ./moox.toml --host factor --component factor-engine --yes
```

---

## 7. 日志中心（`logcenter`）磁盘满应急与丢日志排查

`moox-logcenter` 部署在控制机，默认保留 `retention_days: 7` 天、磁盘上限 `max_disk_bytes: 2GiB`（每小时清理一次，超限时从最旧一天删起，**不删当天分区**）。

- **`LOG_STORAGE_FULL` 应急**：若当天单日日志暴涨（例如某组件疯狂打 Error 循环）导致仅剩当天分区仍超过 `max_disk_bytes`，`logcenter` 会进入拒收状态（指标 `moox_logcenter_rejecting == 1`，返回 `LOG_STORAGE_FULL`），上报端直接丢弃日志而不重发。
  1. 用 `./bin/moox-cli logs facets --since 1h` 或 `./bin/moox-cli logs query '* | stats by (component, host, level) count() as n | sort by (n desc) limit 20' --since 1h` 定位刷屏组件并先止血。
  2. 必要时临时在 `moox.toml` 调大上限并重部署 `logcenter`：
     ```toml
     [overrides."logcenter"."app.yaml"]
     "max_disk_bytes" = 4294967296
     ```
     ```bash
     ./bin/moox-cli setup deploy --file ./moox.toml --host control --component logcenter
     ```
  3. 日志中心本身不可用或拒收时，回退使用 `./bin/moox-cli setup logs --host <主机> --component <组件>` 直读目标机文件日志（`<部署根>/logs/<组件>/trpc.log`，50MB×10 份、保留 3 天）或 journald。
- **排查丢日志指标**：在控制机或各业务组件本机 `/metrics` 查看：
  - 上报端：`moox_logsink_dropped_total{reason=queue_full|rate_limited|rejected}`（每进程限速 1000 条/s、高优先队列 2048 条、普通队列 8192 条）。
  - 日志中心：`moox_logcenter_disk_bytes`、`moox_logcenter_rejecting`、`moox_logcenter_ingest_dropped_rows_total{reason=invalid|time|rejected}`。
