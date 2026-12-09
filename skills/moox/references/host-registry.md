# 主机登记与外部程序

Admin 的主机表（`t_hosts`）是主机的唯一登记处：地址、可达性、中文名和控制台终端用的 SSH 信息都在这里，SSH 凭据加密后存在主机行上，随主机同步写入、随主机删除（不在管理台的密钥页里，也不进 `moox.backup`）。
**机器的新增、部署、启停、移除只通过 `moox-cli`（本 skill）完成**；管理台的“主机工作台”“服务管理”页面全部只读，
页面上的提示就是指向这里。不要手改 Admin 数据库，也不要在管理台找新增或编辑入口。

## 命名

主机 ID 用英文短名、按角色命名，配固定中文名；同一角色有多台时才加序号（`trading-2` → “交易机 2”）。
沟通和文档统一写“中文名（英文 ID）”。

| 主机 ID | 中文名 | 运行 |
| --- | --- | --- |
| `control` | 控制机 | Admin、Monitor、Collector（含云函数管理）、因子管理、归档管理、策略、日志中心（`logcenter`）、控制台 |
| `storage` | 存储机 | Storage primary/view、EventBus；网关开外部入口（`external_entry = true`） |
| `trading` | 交易机 | Trade、EgressProxy、Collector Stream；网关开外部入口 |
| `factor` | 因子机 | 因子引擎、归档 Worker（Linux，可以是内网机器） |

`moox.toml` 里 `[hosts.<ID>]` 写 `label`（不写时按 ID 生成）、`address`、`region`、`ssh = { port, username }`，可选 `enabled = false` 停用这台主机；
`[deployments]` 按主机 ID 列出业务组件，`host-gateway` 与 `host-agent` 自动补齐；`[deployments_disabled]` 与 `[deployments]` 同形，列出停用的组件（必须是该主机 `[deployments]` 的子集）。控制台终端只对配了 SSH 私钥文件（`ssh.private_key_file`）、
且不是 `reachability = "outbound"` 的主机开放，其余主机在主机列表里置灰。

## 新增并部署一台机器

1. 先为新机器装好本机 MooX SSH 公钥（如 `ssh-copy-id -i ~/.ssh/moox_ed25519.pub <用户>@<IP>`），由用户在明文的 `moox.toml` 里加上新的 `[hosts.<ID>]`（需要管理台 Web 终端时填上 `ssh.private_key_file`）与 `[deployments]`（拓扑直接编辑这份文件；秘密在 `moox.secrets.toml`，Agent 不读取或代改）。
2. `moox-cli setup validate --file ./moox.toml`；`host_key_unknown` 时按 [`install.md`](install.md) 通过独立可信渠道核对指纹后 `setup trust-host`；`manual_steps` 里有 linger 时让用户先在那台机器上执行。若涉及腾讯云安全组/防火墙端口变更，先运行 `moox-cli setup firewall --file ./moox.toml` 预览并经用户确认后加 `--yes` 放行（确保跨主机网关端口 `11003` 可达）。
3. `moox-cli setup deploy --host <ID>`：先按 `moox.toml` 整份覆盖 Admin 的主机与部署登记，再装好主机网关、HostAgent 和 `[deployments]` 里这台主机上的全部组件，并等它们就绪。
4. 之后调整这台主机的组件清单：改 `[deployments]` 后再 `setup deploy --host <ID>`（多出来的组件会被停掉并删掉服务，数据目录留着）。

## 启用、停用、移除

启停与移除只在 `moox.toml` 里声明，再部署：每次 `setup deploy`、`setup install` 都按 `moox.toml` 整份覆盖 Admin 的主机与部署登记
（多出的主机与部署删除，签名公钥与 SSH 指纹保留），并按声明启停 systemd 单元。

控制机装过时，`setup deploy` 与 `setup install --keep` 动手前先比对 `moox.toml` 与线上登记，改过主机或部署声明后要加 `--accept-registry-changes`（先不带它跑一次，把列出的差异给用户确认）。

| 要做的事 | 改 `moox.toml` | 再执行 |
| --- | --- | --- |
| 停用一台主机 | `[hosts.<ID>]` 加 `enabled = false` | `setup deploy --host <ID>` |
| 恢复主机 | 删掉 `enabled = false` | `setup deploy --host <ID>` |
| 停用一个组件部署 | `[deployments_disabled]` 里 `<ID> = ["<组件>"]` | `setup deploy --host <ID>` |
| 恢复组件 | 从 `[deployments_disabled]` 删掉 | `setup deploy --host <ID>` |
| 移除一台主机 | 先 `setup stop` 逐个停掉它的组件，再删掉 `[hosts.<ID>]` 与它的 `[deployments]` | 部署任意一台主机（例如 `setup deploy --host control`），登记随之删除 |

- 停用的主机在 Admin 里记为停用，各网关只认它的 `host-gateway`；部署时除 `host-gateway` 外的单元都停掉（host-agent 也停：它调不通 Monitor，会误推“控制机或 Monitor 不可达”）。
  主机连不上时照常写登记（只出站主机的暂停接入靠这一点），只是进程没停，能连上后再部署一次。
- 停用的组件仍装文件，单元停掉且不开机自启；Monitor 把它记为停用、停掉检查，网关撤销它的路由。
- 停用控制机、停用受保护组件（Admin 等）在读 `moox.toml` 时就被拒绝。
- 部署主机 Y 也会把主机 X 的新状态写进 Admin，网关路由随即变化；但 X 上的进程要等部署 X 时才按声明启停。
- 只是临时停一个组件、不改登记：`setup stop` / `setup start-component`（`systemctl --user disable --now` / `enable --now`）。下次部署会按 `moox.toml` 的声明把它重新拉起，长期停用写进 `[deployments_disabled]`。

## 外部程序

`factor-engine` 与 `archive-worker` 是服务目录里的外部程序组件：和其他组件一样由 `setup deploy` 部署成 systemd **用户服务**（目标机需开启 linger），
它们是普通调用方：用所在主机的密钥、以自己的组件 ID 签名，从本机网关取目录，再直连存储机与控制机的 `11003`。健康端口（11417 / 11418）只听本机，Monitor 看上报，`moox-cli doctor bootstrap --node <主机ID>` 经 SSH 在目标机上请求。
归档 Worker 另有只听 127.0.0.1 的数据端口 11428：管理台网页（`console`）下载分区与预览近期行仅支持 `archive-worker` 部署在 `control`（本机直连）或只出站主机（经 `control` 中转），装在其他可直达主机上时网页端返回不支持；而 `moox-cli`（`archive partitions download`、`archive recent` 及 `import --target archive`）对只出站主机经 `control` 中转、对任意可直达主机经 SSH 端口转发直连，不受该限制。

```bash
./bin/moox-cli setup deploy --host factor                               # 整台
./bin/moox-cli setup deploy --host factor --component factor-engine     # 只部署一个
```

- 归档文件在 `<部署根>/archive`，导入包放在 `<部署根>/import`。
- `moox.toml` 有 `[archive_object_store]` 时，部署 archive-worker 会从 Admin 读出 `secret_id` 指向的密钥（提供方 `s3`、已启用）写成 `<部署根>/secrets/archive-object-store.env`；读密钥失败时部署停下，旧配置与旧进程不动。
  没有这一段时仅保留本地 `<部署根>/archive` 归档目录（管理台支持对已导出分区做 SHA-256 校验下载）；用外部 S3 时换机器不用拷归档目录（读回时从远端取回），纯本地模式换机时拷贝 `<部署根>/archive` 即可。
- 退役一个外部程序：从 `[deployments]` 删除条目并 `setup deploy --host <ID>`（单元停掉并删除，登记随之删除）。

## 主机签名密钥与网关诊断

- **轮换非控制机主机签名密钥**：执行 `./bin/moox-cli setup deploy --host <主机> --rotate-host-key` 签发新密钥并更新部署（控制机本身不支持单独 `--rotate-host-key`）。
- **外部身份签名公钥核查与吊销**：主机签名公钥保存在 `t_hosts.c_sign_public_key` 中，主机从 `moox.toml` 移除并同步拓扑时随主机行自动删除；非主机外部身份（如 `moox-cli`、`scf-collector`，保存在 `t_identity_keys`）可用 `./bin/moox-cli host keys list` 查看，确认需吊销时用 `./bin/moox-cli host keys delete --identity <外部身份名>` 预览并加 `--yes` 删除。
- **主机网关自检与路由核对**：`./bin/moox-cli host gateway routes --host <主机>`（经 SSH 读取目标机本地磁盘持久化的路由快照，可与 Admin 实时计算的 `host routes --host-id <主机>` 交叉核对）、`host gateway check-config --host <主机>`（校验目标机 `<部署根>/config/host-gateway/app.yaml`）、`host gateway health --host <主机>`（探活本机网关健康端口）；完整远程运维命令见 [`infra-ops.md`](infra-ops.md)。

## 全新部署

清空重来时，每一个破坏性步骤都先列清单、由用户确认再执行：

1. 运行 `setup wipe`：逐台停用并删除全部 `moox-*` 用户服务，杀掉部署根里的进程，清空部署根，并删掉这台电脑上的操作员身份。先看预览，再带 `--yes --expect <digest>` 执行。
2. 到腾讯云控制台清理由系统创建的 SCF 函数与触发器（命名空间 `moox-<空间>-plan` 里 `moox-` 开头的），或在 `setup wipe` 时带 `--clean-functions` 先预览，经用户单独确认后带 `--yes --expect <digest> --clean-functions --expect-functions <functions_digest>` 一并清理。
3. 按 [`install.md`](install.md) 用 `setup install` 重新安装。

## 主机监控

主机监控只展示登记主机，每台一行：HostAgent 以登记的 `host_id` 上报，Monitor 按它记录，重装 HostAgent 沿用同一行。
主机从登记里删除后，它的上报不再进入主机列表，主机类检查也随之收尾。
