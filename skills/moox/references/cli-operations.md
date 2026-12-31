# moox-cli 运维操作

本文记录 Agent 可以使用的 MooX 队列和 View 自助修复命令。Storage 维护命令用 `moox-cli storage …`，它按 `moox.toml` 经 SSH 在存储机上执行，
不需要自己登录主机；必须先预览（不带 `--yes` 就是预览）确认目标。水位停滞的分层诊断和生产路径见 [`view-catchup.md`](view-catchup.md)。

## 前置条件

- 命令在产物包（或仓库）根目录执行，读取当前目录的 `moox.toml`（`--file` 指定）；`moox-cli` 与存储机上 `<部署根>/bin/moox-storage-cli` 必须来自同一版本。
- Storage 维护命令（`repair-view`、`migrate-metadata`、`export-tag-history`、`import-tag-history`、`derive-tag-history`）不调用 Admin、不连接 EventBus，不需要任何 EventBus 凭据。
- 不要把任何 token、签名私钥写进命令、脚本、日志或 Skill。
- `--yes` 才会执行修改；不带 `--yes` 时写类 `moox-cli storage …` 自动加 `--dry-run` 只预览（只读的 `export-tag-history` 不加 `--dry-run`，未指定 `--output` 时直接透传 JSONL 标准输出流）。
- 路径参数（`--storage-conf`、`--view-conf`）缺省时按部署根补齐（`<部署根>/config/storage-primary/storage.yaml`、`<部署根>/config/storage-view/storage.yaml`），不要再手写路径；`--input`/`--output` 为存储机路径，`setup wipe` 前导出请写到部署根之外并用 `host get` 取回。
- 命令输出 sanitized JSON，同时保存在存储机 `<部署根>/logs/storage-maintenance/<动作>-<时间>.log`；应保留 `view_indexes_removed` 和 `restarted` 等字段用于运维记录。退出码与存储机上的程序一致。
- 用 `--host <主机 ID>` 可以指定在哪台主机上执行（默认 `storage-primary` 所在主机）；`--help` 只显示本地说明，不连接主机。

## Factor 周期诊断与补算

Factor 的实时入口是 durable `factor_collector_period_v1`。积压时查看 JetStream pending、
最旧事件时间，以及 Factor 的 `factor_period_lag_seconds{task}`、
`factor_last_period_time{task}`、`factor_runner_backlog{task}`、
`factor_period_duration_seconds{task,stage}` 和 `factor_failures_total`。不要删除 durable
来丢弃尚未处理的周期；恢复服务后由 JetStream 重投，历史修正通过显式 Recalc job 完成。

```bash
./bin/moox-cli factor recalc submit --space-id crypto --avoid auto --task-id ftask_spot_1m \
  --from 2026-10-04T00:00:00Z --to 2026-10-04T01:00:00Z
./bin/moox-cli factor recalc list --space-id crypto --task-id ftask_spot_1m      # 查看作业
./bin/moox-cli factor recalc show --space-id crypto --job-id <作业>
./bin/moox-cli factor recalc cancel --space-id crypto --job-id <作业>
```

### 补采、补算的避让

补采（`collector kline backfill`）和补算（`factor recalc submit`）大批量写存储，会和实时链路抢写入与 CPU。两个命令都必须带 `--avoid`，
执行时在正在运行的策略收线前后暂停：每个收线时刻前 5 秒到收线后 20 秒（策略频率 1m）或 60 秒（5m 及以上）；不带偏移的 `1h`、`1d` 等频率按 30 分钟避让，偏移周期（如 `1h@15m`）按基础周期与偏移避让收线时刻（如避开 `xx:15` 前后）。

1. 先看正在运行的策略：`moox-cli strategy instance list --space-id <空间>`，逐个空间看启用的实例（`resolved_json` 里的 `bar` 是频率）。
   “正在运行”指已启用、且最近 4 天出过目标；新建实例在等上游补历史、一期都没出过时不算。
2. 提交时写 `--avoid auto`：CLI 按上面的规则现查全部空间，把算出的频率（如 `1m,5m`）写进作业，并在 stderr 打出依据的实例；也可以手写频率列表，没有在运行的策略写 `none`（全速）。
3. 作业的 `avoid` 字段（`backfill-status`、`factor recalc show`）可以核对。

系统自建的作业：巡检补缺口、收市后整天重取、系统恢复追赶、资金费更正（`funding_fix`）不避让（补的是策略要用的最新或单根更正数据，或恢复期间策略也停着）；首次接入的补历史按正在运行的策略每分钟现算，
系统初始化时没有策略在跑就全速补齐，之后启用的策略出了目标，下一分钟起开始避让；`setup start-space` 自动提交的补算按同一规则在提交时算一次。
已知差别：补采只在认领分块前避让，已在执行的分块（云函数里几秒到几十秒）不打断，1m 策略下只能部分避开；补算只在写入前等待，读历史不避让；
补算分块写到连续水位之后（持任务锁）时不等，免得拖住同任务的实时计算；补算在窗口里等待时仍占着补算锁和在途登记，
同任务的缺口恢复会多等一个窗口，`system pause` 收敛因子引擎最长要等约 85 秒（引擎的收敛时限因此放到 2 分钟）。

Recalc 范围为左闭右开，会按最多 2000 个完整周期分块执行；不给 `--job-id` 时命令自动生成（同一个作业重试要带同一个）。
因子定义与因子任务解耦：`moox-cli factor create` 只创建定义，`factor member add` 才把它加入因子任务（默认 disabled，传 `--status enabled` 可一步加入并启用），
`factor member enable` 启用成员（见 [`factor-dsl.md`](factor-dsl.md)）。`moox-cli factor task apply --file <因子任务文件>` 按因子任务文件（格式同 `config/setup/factor-tasks.yaml`，成员内嵌在任务的 `members` 里）新建缺少的定义、任务和成员，
只建不改：线上已有且内容不同时逐项列出差异、一项都不写，退出码非 0；逐项打印每个成员的成员键与列名；文件里没有的线上成员只报告，不自动移除。成员键与列名的规则见 [`factor-dsl.md`](factor-dsl.md)。
`moox-cli factor import --dir <目录>` 把因子库目录下全部 `*.yaml` 整批发给 FactorMgr 导入定义（任一因子已存在或编译失败时一个都不写，只建不改）；
`moox-cli factor purge-dataset --space-id <空间> --dataset-id <数据集> --yes` 删除一个因子结果数据集（行和元数据，不可恢复，不带 `--yes` 只预览）：
只用于清理没有因子任务引用的孤立结果数据集（例如重建因子库后遗留的旧结果），仍被因子任务引用的、不是因子结果数据集的都会被拒绝。

## 重建 Storage View

View 自己跟随 Primary 的变更日志，落后时先按 [`view-catchup.md`](view-catchup.md) 用 `moox-cli data view state` 和 `follow_lag` 指标确认卡在哪里，不要直接重建。
只有 View 物理索引已损坏、调大 `view_rows_per_series` 要回填到新根数，或要丢弃 View 的全部内容时，才重建指定数据集的 View（每个数据集恰好一个，按数据集 ID 指定）。先预览（不带 `--yes` 就是预览），把目标给用户确认：

```bash
./bin/moox-cli storage repair-view \
  --space-id crypto \
  --dataset-id dataset_factor_spot_1m
```

确认目标后在同一条命令末尾加 `--yes` 才执行。流程：

1. 停掉 `storage-view`（`systemctl --user disable --now moox-storage-view`，和 `moox-cli setup stop` 是同一个操作；这是临时停止，下一次 `setup deploy` 或 `setup install --keep` 会按 moox.toml 的声明重新拉起，所以重建期间不要部署这台主机）。
2. 删除这个数据集的 View 索引文件（输出 `view_indexes_removed`）。View 的已建状态只在索引文件里，元数据不用改，也不备份。
3. 恢复 `storage-view`（`systemctl --user enable --now`），维护流程从 Primary 回填每个序列最近的行后接着跟随变更日志。

重建完成前 View 不可读；Primary 已不保留的行不可恢复；记录型 View（Bleve）没有可读的 Primary 历史，重建后为空，只跟随新写入。

主要参数（原样交给存储机上的程序，下列为程序的参数）：

| 参数 | 默认值 | 用途 |
| --- | --- | --- |
| `--space-id` | 无，必填 | 数据集所属 Space |
| `--dataset-id` | 无，必填 | 要重建哪个数据集的 View |
| `--storage-conf` | `<部署根>/config/storage-primary/storage.yaml` | Primary 的配置（元数据库在这里） |
| `--view-conf` | `<部署根>/config/storage-view/storage.yaml` | View 的配置（索引目录在这里） |
| `--timeout` | `10m` | 总操作超时（要明显大于 storage-view 停止时限 120 秒） |
| `--restart` | `true` | 完成后恢复 `storage-view` |
| `--yes` | `false` | 执行变更确认 |
| `--dry-run` | 不带 `--yes` 时自动加上 | 只检查，不停服务、不改状态 |

不要手工删除 DuckDB/Bleve 文件；数据集删除后，它的 View 由 storage-view 下一轮维护摘掉并删索引文件，没删掉的在它下次启动时清理。数据集停用时 View 摘掉、索引文件保留，重新启用后挂回。
**新建数据集（随之新建 View）、给数据集加标的、调大 `view_rows_per_series` 或放宽 `[storage_view.max_age]` 前要核对内存余量**：`storage-view` 没有代码配置的进程级总预算，单索引 `memory_limit` 也不是进程 RSS 的硬上界。
粗估时按常驻内存约为全部 View 索引文件大小之和的数倍（历史经验约 2.5～3 倍）、首次建索引或重建再预留最大索引文件的 1～2 倍；这只是相近负载下的经验值，不是源码保证。
可按“序列数 × `view_rows_per_series` 行”初估行数；每行 100～150 字节是历史压缩样本，实际取决于字段和数据。用 `docs/部署与运维.md`“Storage 主机内存要求”的经验公式起步，再测量目标负载的 RSS 和建索引峰值；余量不足先升配或减少数据集的标的。
建索引按 `view_rows_per_series` 从 Primary 读取每个序列最近的行，再按 `max_age` 过滤；历史不足或行已超龄时，以实际留下的数据建成，不保证凑满 N 根。

## 下线一个数据集的 View

View 没有单独的元数据，随数据集建删：不再需要某个 View 时删除（或停用）它的数据集。在线删除用 `moox-cli metadata dataset delete --space-id <空间> --dataset-id <数据集>`（默认只预览，`--yes` 执行；采集结果用 `collector task delete-result`），storage-view 下一轮维护停跟随、删索引文件；只想暂时不让它占资源时用 `metadata dataset update --space-id <空间> --dataset-id <数据集> --status disabled`，索引文件保留，启用后挂回、不重建。


Storage 服务的时序 View 每个序列保留最近 `10000` 根，更旧的行每 2 分钟定时删除一轮（偶数分钟第 10 秒执行，每批行数见 `storage.view.delete_oldest_batch_size`）。
可在根目录 `moox.toml` 的 `[storage_retention] view_rows_per_series` 统一调整；调大后已有索引的行不会变多，要 `repair-view` 重建才回填到新根数。
回填按游标分页，同一标的可以跨页；storage-primary 在每个序列内倒序读到目标根数即跳到下一个序列，扫描量按
「序列数 × 根数」增长，不扫描全部历史。Primary 历史不足配置根数，或回填行被 `[storage_view.max_age]` 过滤时，以实际留下的数据建成；之后跟随新写入继续更新，但不保证填满 N 根。
年龄过滤以处理批次时的时钟为准，早于截止点的行被丢弃，等于截止点保留；全部被过滤仍返回成功，不代表这些行已进入 View。此过滤不主动清理已有索引行，不改变 Primary 或因子机本地存储的保留行为。
记录型 View（Bleve）不按根数。

## Agent 处理顺序

1. 按 [`view-catchup.md`](view-catchup.md) 先确认卡在 Primary、View 跟随、还是 Factor 读超时；不要看到结果停滞就直接删除数据。
2. 对目标命令先预览（不带 `--yes`），确认 Space、数据集和补齐的路径。
3. Factor durable 积压时恢复服务并检查重投，不删除 consumer；历史数据修正使用有界 Recalc（`factor recalc submit`）。View 索引损坏或要按新根数回填时 `storage repair-view`。
4. 记录 JSON 中删除的索引（`view_indexes_removed`）和重启状态（`restarted`）。`repair-view` 停掉 `storage-view` 之后失败时会自己尝试恢复；仍没起来就用 `moox-cli setup start-component --host <存储机> --component storage-view --yes` 恢复。
5. 等 View 重建完成并跟上后（`moox-cli data view state` 有活动索引、`moox-cli data view wait-applied` 返回），再查询 View/Factor 最新 `output_watermark`；不要用“进程已启动”代替数据已追赶的验收。
