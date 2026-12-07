# MooX Skill 全系统能力覆盖与 `moox-cli` 增强执行计划

> 基准分支：`main`（`96ca2eb82`）
> 适用原则：遵循仓库 `AGENTS.md`（全新项目无需兼容历史、主动清理废弃逻辑、严禁直推 `main`、每阶段独立切 `feature/*` 分支经 PR 与 CI 合入）。

---

## 一、目标与已确认的产品/安全决策

**核心目标**：让用户仅通过 `moox` skill + 发布版 `moox-cli`（不依赖源码仓库和 Go 工具链），即可安全、顺畅地完成 MooX 全部 14 个模块的所有日常使用、排障与运维能力。

### 已确认的架构与安全边界决策（D1～D6）

| 决策 | 结论 | 实现方式 |
| --- | --- | --- |
| **D1. 密钥与通知渠道写入边界** | 保持纯 Web 管理台操作（CLI 弹出页面让用户填写），明文不经 Agent | • `moox-cli` 新增 `console open <page>`（复用 `configinit/open.go` 拉起系统默认浏览器直达 `/#/settings/secrets`、`/`、`/#/ops/monitor` 等页面）；<br>• `catalog.yaml` 将 7 个密钥/通知写 RPC 显式收紧为 `operators: [console]`；<br>• 新增只读脱敏 `moox-cli monitor channel list`（打码 `webhook_url`，与 `secret list` 一致）。 |
| **D2. 高风控交易操作 CLI 化** | 解除下架禁止与钱包划转均补 `moox-cli` 专用命令 | • `catalog.yaml` 放开 `TradeConsoleService/UnblockInstrument` 给 `moox-cli`；<br>• 新增 `moox-cli trade blocked unblock` 与 `moox-cli trade transfer resolve`，均设 `Destructive: true`（默认只预览，须用户明确同意后加 `--yes`）。 |
| **D3. 离线因子工具内置 `moox-cli`** | 彻底摆脱源码仓库与 Go 环境依赖 | • 将 `packages/factorexpr/cmd/factorexpr` 逻辑抽到共享包并编入 `moox-cli factor local functions\|check\|eval`（零 CGO，5 平台发布版开箱即用）。 |
| **D4. 归档数据面读接口 CLI 化** | 打通归档分区下载与暂存近期行浏览 | • 复用 `import_archive.go` 现成的 `dialArchiveDataPort`（自动走只出站 `DialRelay` 中继或 SSH 隧道），新增 `archive partitions download` 与 `archive recent`。 |
| **D5. 各模块独立 CLI 统一收口到 `moox-cli`** | 按 `storage.go` 的远端包装模式统一封装 | • 控制机：`setup set-password`（TTY 无回显输入 + 远端改密 + 同步 `moox.secrets.toml`）、`eventbus rotate`、`host keys list\|delete`；<br>• 因子机：`archive worker check-objectstore\|probe\|check-config`、`factor engine tune\|reconcile\|reset-gap-ledger\|backfill`（并补充经 RPC 的只读 `series-bounds\|series-fields\|check-subject`）；<br>• 任意主机：`host gateway routes\|check-config\|health`；<br>• 主机签名密钥轮换直接复用已有 `setup deploy --rotate-host-key` 并完善文档；<br>• 独立恢复备份新增 `setup restore`。 |
| **D6. 只出站主机安全边界** | 保持不经网关开反向 SSH shell | • 业务 RPC 与归档 11428 端口经控制机中继随时可用；依赖 SSH 的因子机本地维护命令在连不上 SSH 时由统一包装器明确提示“需在与因子机同局域网时执行”。 |

---

## 二、总体分阶段规划（6 个独立可交付阶段）

1. **阶段 1（`feature/skill_cli_safety_and_trade_fixes`）**：ACL 边界收口、高危数据覆写防护与现有 CLI 缺陷修复。
2. **阶段 2（`feature/skill_cli_core_capabilities`）**：`moox-cli` 核心能力补全（弹页、渠道只读、归档读、离线因子、独立恢复与 `host get` 流式优化）。
3. **阶段 3（`feature/skill_cli_remote_ops`）**：`moox-cli` 统一封装各模块远端独立运维工具。
4. **阶段 4（`feature/skill_scripts_bugfixes`）**：Skill 脚本逻辑 Bug 修复与回归测试补齐。
5. **阶段 5（`feature/skill_docs_full_coverage`）**：Skill 文档体系全面补齐、重构与口径统一。
6. **阶段 6（`feature/skill_contract_guards`）**：自动化契约守护与全仓收尾验收。

---

## 三、各阶段详细任务分解

### 阶段 1：ACL 边界收口、高危数据覆写防护与现有 CLI 缺陷修复

- **1.1 服务目录 ACL 收口与基线更新**（`packages/servicecatalog/catalog.yaml`、`trade_delist_acl_test.go`、`testdata/*-baseline.json`）：
  - 收紧 7 个管理台写接口为 `operators: [console]`（`SecretMgr/{CreateSecret,UpdateSecret,DeleteSecret,ToggleSecretStatus}`、`MonitorMgr/{AddNotificationChannel,UpdateNotificationChannel,DeleteNotificationChannel}`）；
  - 放开 `TradeConsoleService/UnblockInstrument` 给 `moox-cli`（同步更新 `trade_delist_acl_test.go`）；
  - 收紧 `PrimaryStore/{CommitTimeSeriesBatch,ReportDatasetPeriodCompleted}` 为 `operators: []`（注：`UpsertFields` 保留作为多服务 `console_name: storage` 契约测试与控制台配置边界）；
  - 重新生成 `acl-baseline.json` 与 `compile-baseline.json`。
- **1.2 `gateway call` 修复与黑名单补全**（`gateway_call.go`、`rpc_command.go`）：
  - 修复 `gatewayMethodSpacePolicy`：对无 `console_name` 的服务（`HostAgentMgr`、`EventBusMgr`、`EngineControl`）按 `space_optional` 放行，不再误报 `缺少 --space-id`；
  - 将 `trpc.moox.ops.SysDeploy/SyncTopology` 加入 `gatewayCallDenied`；
  - `rpcSpec` 新增 `DestructiveIf func(request map[string]any) bool` 与 `mergeViaGetIfExists` 辅助能力。
- **1.3 元数据 `upsert` / `add-column` 补齐 `Merge` 防清空保护**（`rpc_specs_metadata.go`）：
  - `metadata tag upsert`、`metadata subject upsert`、`metadata dataset add-column` 补齐存在时合并保留原字段，并补 `--attribute`/`--aliases` 等 Flag；
  - `space create/update`、`metadata source create/update`、`metadata dataset create/update` 补 `attributes`/`subject-tags`/`alignment`/`allowed-lateness-seconds`；`data records search` 补 `--sorts`/`--version-range`/`--keys`。
- **1.4 交易 CLI 补全与修错**（`rpc_specs_trade.go`、`rpc_specs_trade_write.go`）：
  - 新增 `trade blocked unblock`（`UnblockInstrument`，`Destructive: true`）与 `trade transfer resolve`（`ResolveWalletTransfer`，`Destructive: true`）；
  - 修正 `trade logical fund-settings --bnb-reserve-amount` 单位说明（USDT 金额，开启须 > 10），补齐保证金率监控 4 个 Flag 及 `dust-convert-interval-days`/`stablecoin-margin`/`margin-coins`/`arbitrage-base-assets`；
  - `trade logical order-settings` 补齐 `hourly-cap-spot`/`hourly-cap-swap`/`randomize-split`/`max-attempts`/`resting-ratio`/`resting-ttl-seconds`；
  - `trade fills` 补 `--logical-account-id`，`trade cashflow create` 补 `--account-id`；
  - 补齐 `trade account list`/`order list`/`pnl-leaders`/`asset-detail`/`account update` 等枚举与限制说明。
- **1.5 策略、采集、因子、UDF 缺陷与预览保护补齐**：
  - 删除无效死参数 `strategy create --name`；
  - 修复 `strategy instance delete` 预览遍历全部 `FactorTasks`（含 `sources`）；
  - `strategy instance update` 增加 `Merge` 保护防止漏传 `--logical-account-id` 静默摘户（加显式 `--clear-account` 与 `Destructive: true`）；
  - 新增 `collector fetch-plan trigger`；`collector task update` 补 `--output-fields`/`--notice-groups`（合并保留原 `collect_params`）及 `DestructiveIf`（停用或改 `collect_params` 时预览）；
  - 为 `strategy instance create`（传 `--enable` 时）、`space update`/`metadata dataset update`/`archive tasks update`（传 `disabled` 时）、`trade account reinspect`、`collector history-seed skip`、`collector subjects exclude`、`trade digest trigger` 补齐预览保护；
  - `factor create/update` 的 `--factor-id` 改为必填，`factor preview --params` 写明 `ParamValue` 结构，`udf preview` 补 `--params`。
- **1.6 `rpc_coverage.go` 与覆盖率测试升级**：
  - 清理 `PurgeResultDataset` 重复登记，补登 6 个手写命令，移除已转正的 `UnblockInstrument`/`ResolveWalletTransfer`；
  - 新增 `cliOnlyCoverage` 去重与全量 `moox-cli` 方法覆盖率测试断言；更新 `command-index.md`。

### 阶段 2：`moox-cli` 核心能力补全

- 抽离 `modules/cli/internal/browseropen`，新增 `console open`、`secret open`、`monitor channel open`；
- 新增只读脱敏 `monitor channel list`（更新 `rpc_coverage.go`）；
- 复用 `dialArchiveDataPort` 新增 `archive partitions download`（流式下载 + SHA-256 校验 + 原子落盘）与 `archive recent`；
- 抽离 `packages/factorexpr/tool`（支持全规范频率）并内置为 `moox-cli factor local functions|check|eval`；
- 新增 `setup restore`（预览 + `--yes` 恢复 `moox.backup`）与 `factor engine series-bounds|series-fields|check-subject`；
- 优化 `host get` 改为流式落盘；更新 `command-index.md`。

### 阶段 3：`moox-cli` 统一封装各模块远端独立运维工具

- 基于 `storage.go` 抽取通用远端工具包装器 `remote_tool.go`；
- 控制机：`setup set-password`（TTY 无回显双次确认 + 远端改密 + 同步本地 `moox.secrets.toml`）、`eventbus rotate`（预览 + fan-out 清单）、`host keys list|delete`；
- 因子机：`archive worker check-objectstore|probe|check-config`、`factor engine tune|reconcile|reset-gap-ledger|backfill`；
- 任意主机：`host gateway routes|check-config|health`；更新 `command-index.md`。

### 阶段 4：Skill 脚本逻辑 Bug 修复与回归测试补齐

- `factor-expr.sh` 优先调用 `./bin/moox-cli factor local`；`eventbus-credentials.sh` 同步引导生产轮换走 `moox-cli eventbus rotate`；
- 修复 `factor_py_check.py` 5 个 Bug（生产复核假阴性、非数值列/None/编译失败崩溃、`max_rel_error` 失真、全频率与宽松算子 `--no-warmup-null`）；
- 修复 `strategy_check.py` 7 个 Bug（按会话过滤防静默覆盖、保留 `hold`、负数时长、交易时段匹配、跨天完整日期、`--deploy-root`、`shlex.quote`、支持日志中心 JSON 输入）；
- 修复 `import_verify.py` 4 个 Bug（`tail_rows==0`、`series_tag` 缺失、时间解析、`.csv.gz` 与 `--column`）；
- 修复 `monitor_db_check.py` 与 `monitor-db-check.sh`（查 `send_failed` 与新日志模板、修正静默视图口径、支持 `moox-cli host exec` / `-i` / `-p`）。

### 阶段 5：Skill 文档体系全面补齐、重构与口径统一

- 刷新 `command-index.md`；
- 新增 4 篇专题文档：`references/trade.md`、`references/collector.md`、`references/archive.md`、`references/infra-ops.md`；
- 全面修订 `SKILL.md` 及现有 17 篇 `references/*.md`（补齐路由表与触发词、消除 9 处跨文档矛盾、补 `config-access.md` 生效主机表、`data-query.md` 补齐全部 7 个子命令、`monitor-attention.md` 补齐 16 个遗漏告警、`api-recipes.md` 补 `trade logical resume` 并精确对齐前端菜单、清理跨仓库相对路径断链与历史残留）。

### 阶段 6：自动化契约守护与全仓收尾验收

- 增强 `doc_commands_test.go` / 新增 `skill_contract_test.go`：竖线简写命令展开检查、`SKILL.md` 路由表 100% 覆盖检查、独立安装相对链接自洽检查、全仓 `moox_attention_active` 告警 100% 覆盖检查；
- 全仓跑通 `make verify`、全部 `skills/moox/scripts/test-*.sh`、5 平台 `CGO_ENABLED=0` 交叉编译与 `git diff --check`。
