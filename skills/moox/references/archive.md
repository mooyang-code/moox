# 数据归档与对象存储指南（Archive）

本指南覆盖 MooX 定时数据归档（`archive-mgr` 控制机 + `archive-worker` 因子机）的完整生命周期：任务管理与自动补齐、本地分区下载（带 SHA-256 校验）与暂存近期行查看、历史 CSV 归档导入、外部 S3 对象存储配置与冒烟验收、远端诊断工具、磁盘不足与 4 类告警排障，以及归档清库重建。

---

## 1. 架构与核心规则

- **两进程分工**：`moox-archive-mgr`（控制机，登记任务/运行/分区状态）与 `moox-archive-worker`（通常部署在因子机，负责读 Storage 变更日志、本地 SQLite 暂存、导出 `.csv.gz` 与可选 S3 上传）。
- **无模块级生命周期暂停**：`archive-mgr` 不参与 `moox-cli lifecycle` / `system pause`，停用归档直接按任务停用即可。
- **自动补齐与“停用而非删除”原则**：
  - `archive-mgr` 每 5 分钟扫描 Storage 全部数据集，自动为所有 `active`、时序型且**保留期有限**（非 `forever`）的数据集按默认参数创建并启用归档任务。
  - **不想归档某个数据集时，必须停用（`disabled`），不要删除**：手工删除的无分区任务会在 5 分钟内被维护定时器重新创建出来；停用的任务则不会被重建或自动改回启用。
  - 已有分区的任务不能删除，只能停用。
- **读取避让与吞吐**：worker 每分钟第 25～55 秒读取 Storage，每小时 `:58:00`～`:04:00`（UTC）只做导出定稿、不读 Storage；最多 2 个读 Storage 并发名额，共享 512 KB/s 令牌桶，避免抢占实时链路。
- **目录与 `datasets.csv`**：
  - 分区文件路径：`<部署根>/archive/<space>/<purpose>/<dir_name>/<yyyy>/<yyyymmdd|yyyymm>.csv.gz`（日频及以下按空间本地日分区，1d/1w/1mo 按 `data_time + 12h` UTC 归月）。
  - `purpose` 自动按数据集角色推导：`collect`（采集结果）、`factor`（因子结果）、`data`（其他）；`dir_name` 创建后不可改。
  - 根目录自动维护 `datasets.csv` 对照表，记录 `space_id,purpose,dir_name,dataset_id,name,frequency` 便于离线检索。

---

## 2. 归档任务与运行管理

```bash
# 查看 worker 在线状态、磁盘余量、对象存储状态、进行中运行与异常总览
./bin/moox-cli archive overview

# 列出归档任务（省略 --space-id 列全部空间）
./bin/moox-cli archive tasks list
./bin/moox-cli archive tasks list --space-id crypto

# 查看数据集频率、保留期、最早回补起点与建议目录名（并检查目录名冲突）
./bin/moox-cli archive tasks prepare --space-id crypto --dataset-id <数据集ID>

# 创建归档任务（保留期为 forever 时须显式指定 --backfill-from；建好后 dir-name 与 backfill-from 不可改）
./bin/moox-cli archive tasks create --space-id stockcn --dataset-id <数据集ID> \
  --backfill-from 2025-01-01T00:00:00Z

# 启停归档任务（停用默认只预览，加 --yes 执行；重新启用后从原变更位点继续跟随）
./bin/moox-cli archive tasks update --space-id crypto --dataset-id <数据集ID> --status disabled --yes
./bin/moox-cli archive tasks update --space-id crypto --dataset-id <数据集ID> --status enabled

# 仅可删除尚无分区的任务（注意：有限保留期数据集删后 5 分钟内会被自动补齐）
./bin/moox-cli archive tasks delete --space-id crypto --dataset-id <数据集ID> --yes

# 显式整段重读线上保留期（manual）或补拉指定数据时间区间（range，左闭右开）
./bin/moox-cli archive tasks run --space-id crypto --dataset-id <数据集ID>
./bin/moox-cli archive tasks backfill --space-id crypto --dataset-id <数据集ID> \
  --from 2026-11-01T00:00:00Z --to 2026-11-10T00:00:00Z

# 列出、查看或取消一次性运行（manual / range / import；每分钟本地跟随不进运行表）
./bin/moox-cli archive runs list --space-id crypto --status running
./bin/moox-cli archive runs get --run-id <运行ID>
./bin/moox-cli archive runs cancel --run-id <运行ID>
```

---

## 3. 分区下载（SHA-256 校验）与暂存近期行查询

通过 `archive-worker` 的 `11428` 数据端口（直连或经控制机反向中转，**只出站因子机在异地也可用**），无需登录因子机即可流式下载归档文件与浏览暂存行：

```bash
# 列出分区与查看单个分区详情（状态 open/exported/final、文件路径、sha256、远端副本状态）
./bin/moox-cli archive partitions list --space-id crypto --dataset-id <数据集ID> --from-month 2026-11 --to-month 2026-12
./bin/moox-cli archive partitions get --space-id crypto --dataset-id <数据集ID> --partition-key 2026-11-15

# 流式下载分区文件到本地，边写边算 SHA-256 并与响应头 X-Moox-SHA256 严格核对，通过后原子落盘
# 本地目标文件已存在时默认预览，加 --yes 才覆盖；校验失败自动删除临时文件
./bin/moox-cli archive partitions download --space-id crypto --dataset-id <数据集ID> \
  --partition 2026-11-15 --output ./20261115.csv.gz

# 查看暂存库中指定标的最近若干行（至少覆盖最近 72 小时未定稿数据；15 秒超时）
./bin/moox-cli archive recent --space-id crypto --dataset-id <数据集ID> \
  --subject BTC-USDT --limit 50
./bin/moox-cli archive recent --space-id crypto --dataset-id <数据集ID> \
  --subject BTC-USDT --before 2026-11-15T12:00:00Z --limit 100
```

下载行为说明：
- 未配置外部 S3 时，数据端口直接校验读取因子机本地已导出分区文件；配置了外部 S3 时，下载已校验的远端版本（未上传或未校验返回 HTTP 409）。
- 全部下载共享 `2 MB/s` 限速令牌桶，最多同时 2 个并发下载（超出返回 HTTP 429）。

---

## 4. 历史数据导入归档与清除“无法补齐”区间

超出 Storage 保留期的历史数据用 `moox-cli import --target archive` 经 11428 数据端口直接灌入归档暂存区（可与 `storage,factor` 组合，详参 [`initial-import.md`](initial-import.md)）：

```bash
./bin/moox-cli import --space-id crypto --dataset-id <数据集ID> \
  --target archive --path ./history.csv.gz --frequency 1m --series-tag "venue:binance|market:spot|source:spot_http"
```

注意事项：
- **大导入须拆分**：导入结束前数据全存在暂存库（按约 `(40 + 10 × 值列数) × 1.5` 字节/行估算，再加上覆盖时间范围内已登记分区的读回行数），CLI 预检会按 `disk_free_bytes - min_free_bytes` 校验并拒绝超量导入；导入期间该任务的每分钟跟随暂停（变更日志保留 7 天，结束后接着追）。
- **清除无法补齐区间**：导入补齐历史缺口后，任务上累积的 `unrecoverable` 区间不会自动清除，确认无误后手动清理（`--start` 与 `--end` 同空清全部，同填则删整段落在 `[start, end)` 内的区间；默认预览，`--yes` 执行）：
  ```bash
  ./bin/moox-cli archive tasks clear-unrecoverable --space-id crypto --dataset-id <数据集ID> --yes
  ./bin/moox-cli archive tasks clear-unrecoverable --space-id crypto --dataset-id <数据集ID> \
    --start 2026-09-01T00:00:00Z --end 2026-10-01T00:00:00Z --yes
  ```

---

## 5. 外部对象存储（S3 / 腾讯云 COS / Cloudflare R2）配置与验收

未配置 `[archive_object_store]` 时，worker 仅在因子机本地保留 `.csv.gz`。如需异地云端副本、故障自动读回与每日抽查（100 个 HEAD + 1 个随机 GET 校验 SHA-256），按以下步骤配置：

### 5.1 云端存储桶与最小权限准备（以腾讯云 COS 为例）

1. **建桶**：私有读写；**关闭版本控制**（对象键自带内容 SHA-256 前 12 位，每版唯一）；**关闭服务端加密（SSE）**（开启 SSE 后 ETag 可能不等于内容 MD5，导致上传校验持续失败；若必须开启须以冒烟全通过为准）。
2. **生命周期**：仅针对 `<prefix>_smoke/` 建一条“上传 1 天后删除”规则清理冒烟对象；**严禁**对整个 `<prefix>` 建删除规则。
3. **存储类型**：推荐低频 `STANDARD_IA`（不要用归档/深度归档，否则读回需解冻失败）。
4. **受限子账号权限**：只授予 `<bucket>/<prefix>*` 下的 `PutObject`、`GetObject`、`HeadObject`，**不给删除、列举、ACL 与桶配置权限**。

### 5.2 录入密钥、更新配置并部署

1. 在浏览器打开管理台「系统设置 › 密钥管理」录入子账号密钥：
   ```bash
   ./bin/moox-cli secret open
   ```
   填写规范：分类选 **其他（`other`）**，提供方填小写 **`s3`**，类型选 **API 密钥对**，填入 AccessKeyId 与 SecretAccessKey。记下 `secret_id`（可用 `./bin/moox-cli secret list --provider s3` 查看）。
2. 直接编辑 `moox.toml` 新增 `[archive_object_store]` 段（首次新增不能用 `config set`，后续改单值可用 `config set archive_object_store.<键>=<值> --yes`）：
   ```toml
   [archive_object_store]
   endpoint = "cos.ap-nanjing.myqcloud.com"   # R2 填 <account_id>.r2.cloudflarestorage.com
   region = "ap-nanjing"                      # R2 填 auto
   bucket = "moox-archive-1250000000"         # COS 桶名带 APPID
   prefix = "moox-archive/"
   url_style = "virtual"                      # 必填 virtual 或 path；COS 新建桶只接受 virtual
   use_tls = true
   storage_class = "STANDARD_IA"              # 可留空用桶默认
   secret_id = "<上一步的 secret_id>"
   ```
3. 部署归档机（自动从 Admin 取出凭据写入 `secrets/archive-object-store.env` 并渲染配置）：
   ```bash
   ./bin/moox-cli setup deploy --file ./moox.toml --host factor --component archive-worker
   ```

### 5.3 远端诊断与 S3 冒烟验收（`archive worker`）

`archive worker` 子命令经 SSH 在归档机执行 `moox-archive-worker` 工具（自动注入默认配置路径；**若因子机为只出站主机，需在局域网内执行**）：

```bash
# 1. 离线校验 worker 配置与对象存储凭据文件格式
./bin/moox-cli archive worker check-config

# 2. 执行完整 S3 冒烟自检（PUT 1KB → HEAD ETag → 存储类型 → GET → 篡改拒绝 → --large 70MB PUT → DELETE 必须被拒 → 越界前缀拒绝 → 不存在键 HEAD 必须返回 404）
./bin/moox-cli archive worker check-objectstore --large

# 3. 核对指定已上传分区的远端对象 SHA-256（--key 与 --sha256 取自 archive partitions get）
./bin/moox-cli archive worker check-objectstore --key <remote_key> --sha256 <file_sha256>

# 4. 探针式试读 Storage 数据并打印每页耗时（排查归档读取慢或超时，只读不写）
./bin/moox-cli archive worker probe --space crypto --dataset <数据集ID> --span 76m --pages 5
```

---

## 6. 磁盘不足、4 类告警与归档清库重建

### 6.1 4 类归档告警（`attention:archive-mgr:*`）与磁盘暂停

| 告警 / 状态 | 触发条件 | 排查与恢复 |
| --- | --- | --- |
| `worker_offline` | 有启用任务且 worker 2 分钟无心跳（告警约 3.5 分钟） | 检查归档机 `setup status`、`setup logs --host factor --component archive-worker` 及网络到控制机 `11003`；若 `moox-archive-worker` 进程停止用 `setup start-component --host factor --component archive-worker --yes` 拉起。 |
| `task_failing` | 任务处于异常：距上次成功超「保留期 − 2 天」、累积无法补齐区间、分区登记行数倒退被拒、或启用 S3 后未校验副本超 72 小时 | 用 `archive tasks list` 看 `health_reason`、`blocked_reason` 与 `unrecoverable`；无法补齐的确认导入后用 `archive tasks clear-unrecoverable --yes`；登记被拒先核对原分区文件无误再处理。 |
| `object_store_down` | 配置了 S3 且 worker 每分钟 HEAD `<prefix>_probe/absent` 连续不可用超 5 分钟 | 看 `archive overview` 的 `worker.object_store.probe_error`，运行 `archive worker check-objectstore` 排查网络、密钥或桶权限；换密钥后须重部署 `archive-worker`。 |
| `task_ensure_failed` | 每 5 分钟读 Storage 清单连续 3 轮失败，或某数据集因目录名冲突/不支持频率建不出任务 | 检查 Storage 状态与 `archive-mgr` 日志；目录冲突可按 `archive tasks prepare` 排查已有同名目录任务。 |
| **磁盘不足 `claim_paused`** | 归档盘可用空间低于 `min_free_bytes`（默认 5 GB），worker `/readyz` 降级 `disk_insufficient` 并停止跟随与领新运行 | 用 `archive overview` 看 `worker.claim_paused` 与 `disk_free_bytes`；清理无关文件或扩容磁盘，待可用空间回升后 worker 自动恢复领取。 |

### 6.2 归档全新清库重建流程

当归档库格式不兼容或无外部 S3 发生坏盘需要从 Storage 保留期重新积累时（先确认所需数据仍在 Storage 保留期内或留有原始 CSV 导入源文件）：

1. 记下现有任务清单：`./bin/moox-cli archive tasks list`，备份控制机 `data/archive-mgr/archive.db*` 与因子机 `archive/.state/staging.db*`。
2. 停掉 `archive-worker`（在 `moox.toml` `[deployments_disabled]` 加 `archive-worker` 后 `setup deploy --host factor --component archive-worker`，或临时 `setup stop --host factor --component archive-worker --yes`）。
3. 停掉控制机 `archive-mgr`：`./bin/moox-cli setup stop --host control --component archive-mgr --yes`。
4. 清旧数据：在控制机删 `data/archive-mgr/archive.db*`，在因子机清空 `archive/`（含 `.state`）；若配置了外部 S3，同步清理远端对应前缀对象。
5. 拉起服务：先 `./bin/moox-cli setup start-component --host control --component archive-mgr --yes`，再取消停用并部署/启动 `archive-worker`。
6. 等待约 5 分钟让 `archive-mgr` 自动重建全部有限保留期任务（`forever` 任务手动 `archive tasks create`），不需要归档的任务设为 `disabled`；保留期外历史用 `moox-cli import --target archive` 重新导入（注意换新 `--job` 或 `--job-db` 防断点跳过），最后下载一个分区验证 SHA-256。
