---
name: moox
description: 凡是与 MooX 量化系统（MooX quant system）有关的事都用这个 skill：多平台 CLI 自动选择（find_bin.sh、find_bin.ps1、macOS/Linux/WSL/Windows 架构适配）；用发布产物安装和部署（安装, 新安装, 部署, 初始化, 免密登录, moox-cli config init, config get/set/unset/encrypt, setup install/validate/deploy/init/status/logs/restore/set-password, 检测是否已部署）；对生产主机做升级、保留数据更新、备份恢复、卸载或回滚（发布, 上线, 升级, 覆盖更新, 保留数据, 卸载, 回滚, setup install --keep, setup install --wipe, setup backup, setup restore, setup wipe, setup deploy, service catalog rollout, 全新部署, 清空重装）；通过 moox-cli 和 gateway call 做日常管理（采集任务, 补采, K线合成, 标的排除, 采集方式切换, 存储 View 修复, 因子任务与补算, 因子离线检查与试算, 策略定义与实例, 回放, 数据归档与分区下载, S3 对象存储, 系统暂停与恢复, lifecycle, 空间, 主机登记, 管理员改密, 出口代理 egress-proxy, 主机网关 host-gateway, 监控告警屏蔽 monitor mute, 通知渠道, 打开管理台 console open）。还包括：交易管理（模拟盘, 实盘, 测试网, 下单设置, 资金风控与下单前上限, 保证金率风控, 人工下单/撤单/清仓, 下架名单与解除下架禁止, 钱包划转人工处理, 绩效净值, 现金流, 资产日报）、查询 MooX 采集与因子数据（BTC-USDT 等加密货币行情查询 crypto market queries、K-line/K线行情查询 K-line queries、View 查询与导出）、因子表达式 DSL（因子表达式, 因子 DSL, factor local, Pandas 等价规则, Python 因子转换, wasm UDF 自定义算子）、量化研究与因子研发 SOP（AI 因子研究, 数据 6 Tips 体检, factor local inspect/report/stress, 六维鲁棒性压测, Deflated Sharpe, IS/OOS 切分, 回放相关性对比, 边际贡献, 上线前策略评审）、策略 DSL（策略 DSL, rank 规则, ValidateStrategy, 策略迁移, 选币策略）、首页“需要处理”/监控告警排查（moox-cli doctor alerts, monitor-db-check）、Linux Host Agent 监控、EventBus 凭据（EventBus credentials）, EventBus rotate, Authorization Violation, FIN-WAIT-2, certificate signature failure、View 水位追赶（View watermark catch-up）, repair-view、Factor 周期诊断与补算（Recalc）、腾讯云防火墙、日志中心与 LogsQL 日志查询（logs query、程序日志、链路号、云函数采集日志）、日志上报规范（接入日志中心、关键事件、字段限制、日志压缩）、各模块职责与部署位置、CCN/云联网, SCF 公网, SCF VPC, 内网组网, private-network, MOOX_ENTRY_ADDRESS, 外部入口, external_entry、控制面维护、垃圾清理（清理磁盘, 残留文件, 旧备份, 废弃云函数与代码包, cleanup），以及覆盖管理台的 moox-cli 命令集（空间, 元数据, 采集任务, 云函数, 因子, 策略, EventBus, 主机与部署, 交易查询与写操作, host exec/get/put/keys/gateway, 命令覆盖）。
---

# MooX

MooX 是自托管、单用户的量化系统：行情采集 → 数据存储 → 因子计算 → 策略目标 → 交易执行，配全链路监控、Web 管理台和 `moox-cli`。
部署在用户自己的云服务器上（可加一台局域网因子机）；**当前所有服务器（因子机除外，它可以是家里或局域网的 Linux 机器）必须部署在腾讯云上**（轻量应用服务器或 CVM），云厂商接口目前只对接腾讯云 API；其他云厂商正在支持中；小众云厂商的用户可以手动部署，参考 GitHub 源码自行初始化各模块配置，`config init` 不适用。用户只装这个 skill，部署、初始化和日常管理都由 Agent 用 `moox-cli` 完成。

## 安全边界（每次都要遵守）

- **配置是两份文件（默认统一保存在全局 `~/.config/moox/`）**：`moox.toml` 是明文的拓扑与部署参数（没有秘密，可以直接看和改）；同目录的 `moox.secrets.toml` 是加密的秘密，Agent 不直接读取、打印、复制或 `source` 它。`config init` 默认写入 `~/.config/moox/moox.toml` 与 `~/.config/moox/moox.secrets.toml`，所有 CLI 命令默认按 `--file > $MOOX_CONFIG > ./moox.toml > ~/.config/moox/moox.toml` 自动定位，在电脑任意目录都能直接连接服务端（查看当前生效路径用 `moox-cli config path`）。要看秘密用 `moox-cli config get --secrets <路径>`（默认打码），改单个值用 `moox-cli config set 表.键=值 --yes`、删键用 `moox-cli config unset 表.键 [更多路径...] --yes`（见 [`references/config-access.md`](references/config-access.md)）。Agent 也不打开 `config init` 的本机页面；只有 `moox-cli` 自己读取其中的密钥。秘密值由用户自己跑 `moox-cli config set --secrets <表.键> --yes`（只写键名，终端提示输入且不回显），Agent 不代填也不读回。
- **密码、密钥与通知渠道写入不经过 Agent**：
  - SSH 密码只在 `config init` 的免密登录页面里由用户输入一次；告警渠道的 Webhook 地址（可选）也在这个页面里由用户填，加密存进 `moox.secrets.toml`，Agent 不读取、不打印、不代填；
  - 管理员账号密码以 `moox.secrets.toml` 为准：重装、更新时用户在配置页填的值，部署控制机时自动覆盖线上，**不要**因 `setup init` 报“用户名或密码错误”再让用户运行 `set-password`（先确认控制机这次确实重新部署过）；不重新部署时要改线上密码，由用户在自己的交互式终端运行 `moox-cli setup set-password`（强制 TTY 双次无回显确认，自动同步更新控制机与本机加密 `moox.secrets.toml`）；
  - 交易所、云账户、对象存储等密钥的增删改启停只能在 Web 管理台「系统设置 › 密钥管理」完成，用 `./bin/moox-cli secret open`（或 `./bin/moox-cli console open secrets`）弹出浏览器让用户填写；
  - 告警通知渠道装好后的增删改只能在 Web 管理台「资源与运维 › 监控告警」完成，用 `./bin/moox-cli monitor channel open`（或 `./bin/moox-cli console open monitor`）弹出浏览器；Agent 可用 `./bin/moox-cli monitor channel list` 查看脱敏渠道清单。
- **写操作先预览、后执行**：删除、重启、改防火墙、切换线上版本、轮换凭据这类破坏性命令（`setup firewall`、`setup restore`、`host reboot`、`host keys delete`、`eventbus rotate`、`factor task delete`、`collector function delete`、`storage repair-view`、`trade …` 等）不带 `--yes` 只预览，把预览给用户确认后才加 `--yes`；
  `setup install` 不带 `--yes` 是只读预检：CLI 不做交互式提问；没装过时把输出的步骤、防火墙放行内容与 `manual_steps` 一次给用户确认后带 `--yes` 执行；装过（没装完或已装好）时把预检并排列出的两个选项（`--keep` 保留数据与 `--wipe <摘要>` 全部覆盖）、数据格式比对结果与待备份条数给用户看，问清保留还是覆盖后再带 `--keep --yes` 或 `--wipe <摘要> --yes` 执行，只在计划变化或失败时再问；单独的 `setup deploy`、`setup init` 没有预览，执行前同样先向用户说明会动哪台主机、哪些组件会重启；单独卸载（`setup wipe`）要按 [`references/install.md`](references/install.md) 第 3 节询问用户，并带预览里的 `--expect` 执行；`gateway call` 的写方法同样默认只预览，确认后加 `--yes`。删除、清空、重置、回滚等破坏性操作必须得到用户明确同意。
- **`gateway call` 取不到密钥明文，也不能改密钥、通知渠道或拓扑**：它拒绝返回密钥明文或完整 webhook 的方法，拒绝密钥与通知渠道的增删改方法（网关 ACL 已同步收紧为仅 `console`），也拒绝 `SysDeploy/SyncTopology`；云账户凭证由专用命令在进程内使用，不会打印。`secret list|show` 与 `monitor channel list` 只输出脱敏信息。
- **本机身份和线上密钥不碰**：不读取、不打印、不手工拷贝或恢复 `~/.config/moox/` 下的操作员身份，也不读线上部署根的 `secrets/`；不在目标机器上手动执行 `moox-admin-cli bootstrap`、手工改 `version.json` 或单元文件；遇到这些情况就停下，带着现状和选项问用户。
- **只在用户明确要求时发布或升级**，并且只发布用户点名的组件。
- **本机已有配置先问用户**：运行 `config init` 之前先跑 `"$MOOX_CLI" config path`。`exists` 为 `true` 时不要直接沿用，也不要直接重填：把 `config_path` 和 `"$MOOX_CLI" config get hosts` 列出的主机给用户看，问清是**沿用这份配置**（跳过 `config init`，直接做第 3 节的检测与预检）还是**重新填写**（`"$MOOX_CLI" config init --replace --output <config_path>`：用户提交后旧的两份自动改名为 `.bak-<时间>` 备份，没提交则原样不动）。用户没回答前不往下走（[`references/install.md`](references/install.md) 第 2 节）。
- **安装不先问前置条件**：用户要安装时，`moox-cli` 就绪后直接运行 `config init` 弹出配置页，不先问云账号、服务器、管理员账号是否准备好；页面里有完整说明，缺什么当场补（[`references/install.md`](references/install.md) 第 0 节）。
- **部署方式由检测决定**：`config init` 填完机器后立即 `setup validate`，再跑不带 `--yes` 的 `setup install` 预检。目标机没装过（`fresh`）直接走新安装；装过（`incomplete` 没装完或 `installed` 已装好）就把预检里的部署状态、数据格式比对结果、`--keep`（保留数据）与 `--wipe`（全部覆盖）两个选项各自会做什么给用户看，问清保留还是覆盖后再执行（[`references/install.md`](references/install.md) 第 3 节），不替用户选。
- **交易操作边界**：交易模块已支持加密（现货/永续）与 A 股/港股/美股模拟盘执行，写操作均由 `trade …` 命令覆盖（含账户/组合/成员、杠杆、下单、资金与风控设置、暂停/恢复、人工下单/撤单/清仓、模拟账户开关、下架解除 `trade blocked unblock`、超时钱包划转人工处理 `trade transfer resolve`），全部默认只预览、`--yes` 才执行。**实盘账户上的写操作、解除下架禁止以及钱包划转人工结束，执行前必须由用户在对话里明确同意**（钱包划转须先由用户到交易所核对是否到账）；模拟账户可直接协助配置（详见 [`references/trade.md`](references/trade.md)）。实盘前须由用户本人完成测试网或小额实测（源码仓脚本 `modules/trade/scripts/testnet-smoke.sh` 仅由人跑，Agent 不执行）。

## 按场景找文档

| 用户想做什么 | 读这个 |
| --- | --- |
| 从 CNB 下载安装轻量独立 `moox-skill` 包，或多平台自动选择/按需从 CNB 自举下载当前系统与架构的 `moox-cli`（macOS / Linux / WSL / Windows、`find_bin.sh` / `find_bin.ps1`） | [`references/cli-bootstrap.md`](references/cli-bootstrap.md) |
| 第一次安装、部署、初始化，覆盖更新或卸载已装好的系统，或者在新电脑上接管已经装好的机器（下载产物，不用编译；下载默认走 CNB） | [`references/install.md`](references/install.md) |
| 读取、修改、删除 `moox.toml` 与加密 `moox.secrets.toml`，查配置变更对应重部署主机 | [`references/config-access.md`](references/config-access.md) |
| 了解各模块职责、日常管理命令速查 | [`references/modules.md`](references/modules.md) |
| 全部 `moox-cli` 命令一览（含低频命令，每个命令一行） | [`references/command-index.md`](references/command-index.md) |
| 管理台页面到命令行对照表（含 `console open` 弹页与少数 `gateway call` 兜底） | [`references/api-recipes.md`](references/api-recipes.md) |
| 交易全流程：模拟盘（加密/A/港/美股）、实盘与测试网接入、下单、资金与风控设置、人工下单/撤单/清仓、下架解除、钱包划转、绩效/现金流/敞口/日报 | [`references/trade.md`](references/trade.md) |
| 全市场采集运维：crypto/stockcn/stockhk/stockus 接入、采集方式切换（stream/scf/local）、K 线合成（含偏移 K 线如 `1h@15m` 的建法）、SCF 云函数与代码包、采集计划与东方财富限流 | [`references/collector.md`](references/collector.md) |
| 打开 A 股日线与 1h 及其 118 项附加数据（复权因子、申万行业、财务、资金流、公告），在策略里按行业、财务选股 | [`references/ashare-daily.md`](references/ashare-daily.md) |
| 数据归档与对象存储：任务管理、分区下载（SHA-256 校验）、暂存近期行、归档导入、外部 S3/COS/R2 配置与冒烟、告警与清库重建 | [`references/archive.md`](references/archive.md) |
| 基础设施与平台运维：出口代理（egress-proxy）、主机网关（host-gateway）、系统/模块生命周期与全库清空重积、管理员改密/证书续签/公钥/备份恢复、告警屏蔽、因子引擎离线工具、日志中心磁盘满应急 | [`references/infra-ops.md`](references/infra-ops.md) |
| 查询采集与因子数据（K 线、View 查询、导出、行数统计、记录检索、View 状态） | [`references/data-query.md`](references/data-query.md) |
| 首页“N 项需要处理”、48 类模块关注项与监控告警排查 | [`references/monitor-attention.md`](references/monitor-attention.md) |
| 查日志：组合条件、按链路号查全链路、统计错误、云函数采集耗时与失败（LogsQL） | [`references/logs-query.md`](references/logs-query.md) |
| 开发时接入日志中心、按规范写日志与关键事件 | [`references/log-reporting.md`](references/log-reporting.md) |
| 新增、部署、启停、移除机器；因子引擎与归档 Worker 节点管理 | [`references/host-registry.md`](references/host-registry.md) |
| 腾讯云 SCF 私有网络（VPC / 公网 `network = "public"`）、外部入口 `11004` 与排障 | [`references/private-network.md`](references/private-network.md) |
| 从源码目录部署、升级、回滚（维护者） | [`references/source-deploy.md`](references/source-deploy.md) |
| 清理垃圾：主机与本机的残留文件、旧备份、废弃云函数与代码包（先列清单，用户同意后删除） | [`references/cleanup.md`](references/cleanup.md) |
| 清空生产后按默认配置重装 | [`references/fresh-deploy.md`](references/fresh-deploy.md) |
| 写因子、离线与线上校验试算（`factor local`）、Pandas → 因子 DSL 等价对照与转换 Python 因子、修改已有因子 | [`references/factor-dsl.md`](references/factor-dsl.md) |
| AI 协同量化研究 SOP：零幻觉上下文拉取、6 Tips 数据体检、因子信号评估与六维压测（DSR）、真实口径回放与 IS/OOS/相关性对比、观察/模拟试跑及上线前评审 | [`references/quant-research.md`](references/quant-research.md) |
| 自定义算子（Rust → wasm UDF） | [`references/udf.md`](references/udf.md) |
| 写策略 DSL、Pandas/外部选币框架写法对照、回放（结果 View 或因子现算）、创建策略定义与实例 | [`references/strategy-dsl.md`](references/strategy-dsl.md) |
| 做资金费套利（一多一空的配对策略）：建数据、回放、开模拟盘、选参数、看收益拆分、处理两腿不平 | [`references/funding-arbitrage.md`](references/funding-arbitrage.md) |
| 迁移整套 Python 选币策略（含多套分期迁移；生效前交新旧结果比对报告，完成后交迁移概览报告） | [`references/strategy-migration.md`](references/strategy-migration.md) |
| 导入历史 K 线（写入 Storage、因子机本地存储与归档） | [`references/initial-import.md`](references/initial-import.md) |
| View / 因子水位落后、修复 View、补采补算避让规则 | [`references/view-catchup.md`](references/view-catchup.md)、[`references/cli-operations.md`](references/cli-operations.md) |
| Storage 职责、保留期与内存，以及协议命名规范 | [`references/storage.md`](references/storage.md)、[`references/protocol.md`](references/protocol.md) |
| EventBus 凭据与全集群轮换（`eventbus rotate`） | [`references/eventbus-credentials.md`](references/eventbus-credentials.md) |
| 主机资源监控（Host Agent）与直推告警 | [`references/host-agent.md`](references/host-agent.md) |
| 从源码构建（维护者） | [`references/build.md`](references/build.md) |

## 命令行约定

- **多平台自动选 CLI（每次新 Shell 先做）**：本 Skill 支持 macOS（arm64/amd64）、Linux（amd64/arm64，含 WSL）与 Windows（amd64）。执行命令前先加载与本 `SKILL.md` 同目录的 `find_bin.sh`（Windows PowerShell 用 `. "<SKILL_DIR>\find_bin.ps1"`），自动按当前操作系统与架构定位（并在缺失时按 SHA-256 校验按需下载）对应的 `moox-cli`：
  ```bash
  source "<SKILL_DIR>/find_bin.sh"   # 导出 $MOOX_CLI（等价 $BIN）与 $MOOX_PLATFORM
  "$MOOX_CLI" setup status
  ```
  详细查找顺序、跨平台魔数防错、离线模式与封装函数见 [`references/cli-bootstrap.md`](references/cli-bootstrap.md)。
- **自动更新**：独立安装的 Skill 加载 `find_bin` 时会检查 CNB 上的最新正式版（远端版本号在本机缓存 3 小时），有新版就更新自身和 `moox-cli`。看到“已自动更新”的提示后，重新读取本文件和相关 references 再继续；服务器上部署的版本不会跟着升级。
- **Windows 上安装、部署、升级或卸载**：直接用 Windows 版 `moox-cli`，不要让用户安装 WSL 或 Ubuntu，见 [`references/install.md`](references/install.md) 的“Windows 用户”一节。
- **全局配置与自动产物包缓存（无需固定工作目录）**：各参考文档中简写的 `./bin/moox-cli …` 在跨平台/独立安装的 Skill 环境下统一替换为 `"$MOOX_CLI" …`。`config init` 默认把 `moox.toml` 与加密 `moox.secrets.toml` 写入 `~/.config/moox/`，所有命令在任意工作目录下默认按 `--file > $MOOX_CONFIG > ./moox.toml > ~/.config/moox/moox.toml` 自动查找（源码仓或解压的 `moox-<版本>/` 目录下仍优先读 `./moox.toml`）。
- **只装 `moox-skill` 即可完成首次部署与升级**：执行 `setup install`、`setup deploy`、`setup init`、`setup start-space` 或 `collector function upload` 时，若当前目录既不是源码仓也没有 `moox-bundle.json`，正式版 `moox-cli` 会自动从 CNB/GitHub 下载并按 `SHA256SUMS` 校验同版本的 `moox-bundle_<版本>_linux_amd64.tar.gz`，原子缓存到系统缓存目录（macOS `~/Library/Caches/moox/bundles/<版本>`、Linux `~/.cache/moox/bundles/<版本>`），再由目标主机按清单并行下载 linux/amd64 组件包，全程不需要手动下载/解压 `moox-bundle`，也不需要 git、Go、Docker 或 Node；因子表达式离线校验与试算已内置在 `moox-cli factor local` 中。
- 管理台上的操作和各模块的主要操作都有专用命令（`archive`、`collector`、`config`、`console`、`data`、`doctor`、`eventbus`、`factor`、`host`、`import`、`lifecycle`、`logs`、`metadata`、`monitor`、`secret`、`setup`、`space`、`storage`、`strategy`、`system`、`trade`、`udf`），先用 `./bin/moox-cli <命令> --help` 看参数；命令对照表见 [`references/api-recipes.md`](references/api-recipes.md)。
- 没有专用命令的底层接口：`./bin/moox-cli gateway methods [关键字]` 查有哪些方法，`./bin/moox-cli gateway call <服务> <方法> --space-id <空间> --data @请求.json` 调用；业务失败时退出码非 0。
- 命令按 `moox.toml` 里的 SSH 配置连接各台主机，以 `moox-cli` 的身份签名调各模块的 RPC；`lifecycle`、`system`、`import` 与归档数据端口（`archive partitions download` / `archive recent`）也经网关或控制机中转完成，隧道由命令自己建。要在直达主机（或局域网内的只出站主机）执行命令或传文件用 `host exec|get|put`。
- 按空间隔离的命令都要写 `--space-id`（没有默认空间，漏写直接报错）；因子定义、策略定义这类不分空间的命令没有这个参数。时间范围用 `--from` / `--to`（RFC3339，左闭右开）。
- 本机有 HTTP 代理时，执行前 `env -u HTTP_PROXY -u HTTPS_PROXY`，否则到主机的直连会被挡住。
- 耗时的命令（部署、初始化、导入）放后台运行，盯输出里的 `*-ready` 与报错。

## 几条容易踩的规则

- **排查顺序固定**：先看 CLI 给出的错误码和原因，查 [`references/install.md`](references/install.md) 的常见问题；再用 `logs query --component <组件> --important` 在日志中心看错误与关键事件（`--since` 默认 1 小时，按需放宽），要按链路号串起全链路、按调用位置统计错误、看云函数耗时与失败时写 LogsQL（[`references/logs-query.md`](references/logs-query.md) 第 5 节有现成写法）；日志中心还没装好、查不到或要看崩溃输出时，用 `setup logs --host <主机> --component <组件>` 看主机上的文件日志与 journald（都是只读，不用再次授权）；还看不清就停下，向用户说清停在哪一步、已确认的事实和不确定的地方。不把产物包源码当主要排查手段，路线走不通时不要自己绕路。
- **重试**：重试前先说明这次改变了什么；什么都没变就不重试。只有 `ssh_disconnected` 可以直接用同样的参数重跑。
- **下结论要有证据**：没看到错误码或日志，不说“产物有问题”，不建议回退版本，不把资源不足、端口竞态这类猜测写成结论。
- **不手工处理进程**：不 `kill`、不上机 `stop`，也不用重启机器解决部署问题，这些都绕过了维护锁和身份核对。端口被占时按占用者处理：非 MooX 程序问用户；装过的机器让用户通过 `setup install` 预检选保留数据（`--keep`）或全部覆盖（`--wipe`），或单独卸载（`setup wipe`）；失败尝试的残留由 CLI 自动清理。
- **View 内存**：`moox-storage-view` 常驻内存通常是全部 View 索引文件大小的数倍，首次建索引时再加最大索引的一到两倍。用户新建 View、给 View 加标的或因子列、调大 `[storage_retention] view_rows_per_series` 或放宽 `[storage_view.max_age]` 时，按 [`references/storage.md`](references/storage.md) 评估并提醒余量；办法是换更大的机器、减少根数、缩短年龄上限或减少 View，不要建议调高单个 DuckDB 的内存上限。
- **配置变更**：`moox.toml` 的改动（保留期、View 设置、出口代理白名单等）要按 [`references/config-access.md`](references/config-access.md) 的对照表重新部署对应主机才生效（配置每次部署都重新渲染）；个别组件要调的值写在 `[overrides]` 里。缩短保留期会在下次清理时删数据，先跟用户确认。不要手改主机上的配置文件，下次部署会被覆盖。
- **View 与因子恢复**：先分别量 Primary、View、Factor 三层水位；不要手删 View 索引或 Factor 的 durable consumer，用 `moox-cli` 的对应命令（不带 `--yes` 先预览）；View 跟随变更日志，没有 consumer。
- **补采、补算要避让正在运行的策略**：只能用 `moox-cli` 提交（管理台已关闭创建入口），`--avoid` 必填。提交前先用 `strategy instance list --space-id <空间>` 看各空间启用的实例和它们的频率，一般直接写 `--avoid auto`（CLI 现查启用且最近 4 天出过目标的实例，按频率算出避让并打到 stderr）；系统初始化、还没有策略在跑时 `auto` 算出 `none`，全速执行。规则见 [`references/cli-operations.md`](references/cli-operations.md)「补采、补算的避让」。
- **主机与部署**：`t_hosts` / `t_deployments` 是唯一登记处，增删启停只走 `moox-cli setup …`，管理台只读。
- **监控告警**：先判断是真问题还是重启/发布造成的瞬时现象（Monitor 每轮评估按事实生成并自动清理已删对象检查，无孤儿残留）；不要手改 `monitor.db`，不要把重启当修复手段。
- **采集或计划有问题**：不删任务、不用 `host exec` 改数据库、不用维护者脚本。先看 `collector status --space-id <空间>` 和 `setup verify` 给出的原因，走不通就停下来汇报。
- **重启单个组件**：用 `setup restart --host <主机> --component <组件> --yes`，不用重新部署整台主机；临时停掉用 `setup stop`，恢复用 `setup start-component`。
- **装完收尾（每次安装、更新部署之后都做，按顺序）**：
  1. 运行 `"$MOOX_CLI" doctor alerts --format text` 看有没有要处理的系统告警：新对象刚建好的“尚未上报 / 尚无成功运行”等一两个周期再看，长时间不消的按 [`references/monitor-attention.md`](references/monitor-attention.md) 排查，处理不了的如实告诉用户。
  2. 运行 `"$MOOX_CLI" setup trust-browser --check` 检查这台电脑打开管理台会不会提示不安全（只做一次 HTTPS 握手，不改任何东西）：`trusted` 就不用再做；`untrusted` 走下一条的证书安装；`unreachable` 是连不上管理台，先查管理台和网络，不是证书问题。
- **安装管理台证书**（`--check` 报 `untrusted` 时）：让浏览器信任管理台 CA。Windows、macOS 上由 Agent 直接运行 `"$MOOX_CLI" setup trust-browser`：运行前先告诉用户“马上会弹出系统确认框，Windows 点‘是’；macOS 可能连续弹两次密码框，都输这台电脑管理员账号的密码”，确认框由用户自己点，Agent 不代点、不代输密码；用户 3 分钟内没处理或点了取消，命令报 `browser_trust_manual`：把错误里的分步说明原样转述给用户（命令里的证书路径与地址照抄），不要绕过，用户做完后再 `--check` 确认（转述示例见 [`references/install.md`](references/install.md) 第 5 节）。Linux（含 WSL）要 sudo，提醒用户在自己的终端运行（或按 [`references/install.md`](references/install.md) 第 5 节手工安装）。不要替用户清理钥匙串里的这张证书。
- **交易所密钥**：只看模拟盘不用填；要实盘交易时再到管理台录入。币安只读 Key 可选，只用于现货下架检测，不配只有一条 warning。

### EventBus 凭据

生产环境的 EventBus 凭据轮换统一使用 `"$MOOX_CLI" eventbus rotate --credential <角色名>`（先预览，确认后加 `--yes`）；发布包和仓库里的 YAML 不含凭据。控制机本机或源码仓维护者也可参考 `<SKILL_DIR>/scripts/eventbus-credentials.sh`。
角色令牌轮换后必须按输出清单依次重新部署 EventBus 所在主机及所有使用 EventBus 的客户端主机（控制面服务、Storage、Trade、因子机等；**SCF 云函数和 Host Agent 不连 EventBus，无需同步**）才算完成，按 [`references/eventbus-credentials.md`](references/eventbus-credentials.md) 执行。
控制机上的 `export` 不会更新其他主机上的组件。

### 腾讯云私有网络

SCF 函数默认（`network = "vpc"`）运行在各地域的 VPC 里，经同地域入口主机网关的外部入口（私网地址的 `11004`）访问 MooX，不直连 Storage 或 EventBus；此时该地域必须有一台配置了 `region`、`private_address` 并写了 `external_entry = true` 的主机。对于没有 MooX 主机的地域（如给 crypto 加速补历史的首尔、东京），可配置 `network = "public"` 与 `entry_host` 走公网直连入口主机 `11004`（`setup firewall` 自动放行）。不要创建云联网（CCN）；函数需要访问公网行情源时保持 `public_net_status=ENABLE`。
配置规则与验收证据见 [`references/private-network.md`](references/private-network.md)。

### 云函数采集日志

云函数的日志（冷启动、批次摘要、失败项、慢项、提交与函数里的 Warn 以上日志）也在日志中心，组件 `scf-collector`、主机为空间 ID，
记录类型在字段 `log_type` 里，链路号是这次调用的请求 ID（补采是块 ID）。例如
`logs query '{component="scf-collector", host="crypto"} log_type:=market_fetch_item_failure' --since 1h`；
各类记录的字段、取值与排查写法（距收盘耗时分位数、失败项按错误类型排名、按块 ID 查补采全链路）见 [`references/logs-query.md`](references/logs-query.md) 第 4、5 节。
每次调用尽力发一批，发不出去就丢，条数不能当调用次数用。

## 开发者（在源码仓库里工作时）

- 仓库是单根 `go.mod` 大仓：`modules/*` 是各服务，`packages/*` 是共享包，`web/` 是管理台，`docs/` 是设计文档。模块之间只经 RPC 与事件交互（边界由 `make check-boundaries` 静态检查守住）。
- 写日志与接入日志中心按 [`references/log-reporting.md`](references/log-reporting.md)。
- `make build`、`make test`、`make proto`、`make verify`（提交前的完整检查）；构建环境见 [`references/build.md`](references/build.md)。
- 对外发布：`scripts/release/build-release.sh vX.Y.Z` 生成五个平台的 `moox-cli`、轻量独立 Skill 包 `moox-skill_<版本>.{tar.gz,zip}` 与 linux/amd64 部署产物包（单独打包 Skill 可用 `scripts/release/pack-skill.sh vX.Y.Z`）。
- 协议与命名：用 Space、DataSource、Subject、Dataset、DatasetColumn、View（数据集的查询索引）、Factor；时间字段用 `start_time` / `end_time` / `snapshot_time`；`series_tag` 是单个可选标签。细节见 [`references/protocol.md`](references/protocol.md)。
