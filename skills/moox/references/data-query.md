# 查询采集数据、因子结果与记录数据（`data` 命令组）

`moox-cli data` 提供 7 个只读 RPC 子命令，经 `moox.toml` 中的操作员 SSH 网关以 `moox-cli` 身份调用 Storage（`PrimaryStore` 或 `DataView`），覆盖 K 线快速读取、多标的/因子结果 View 查询、批量导出、行数统计、记录检索以及查询索引状态诊断。

> 如需下载超出 Storage 保留期的归档分区 `.csv.gz` 或查归档暂存近期行，见 [`archive.md`](archive.md)（`archive partitions download` / `archive recent`）；查因子机本地存储的时间边界与字段规则见 [`infra-ops.md`](infra-ops.md)（`factor engine series-bounds|series-fields|check-subject`）。

## 子命令一览

| 命令 | 底层服务 | 适用场景 |
| --- | --- | --- |
| `data kline get` | `PrimaryStore/ReadTimeSeriesRows`（按标签自动查任务） | 单标的 K 线快速查询，支持直接传 `--dataset-id` 或 `--tag-id` + `--interval` |
| `data view query` | `DataView/QueryTimeSeriesRows` | **按查询索引（View）查询时序行**（管理台看采集结果、因子结果用的同一接口），支持多标的、过滤、排序与分页 |
| `data rows export` | `PrimaryStore/ReadTimeSeriesRows` | 从主库游标翻页导出任意时序数据集行到 JSON（支持 `--output` 写文件） |
| `data rows count` | `PrimaryStore/CountTimeSeriesRows` | 按标的统计主库时间范围内已有根数（一次最多 2000 个标的，比读行快几个数量级） |
| `data records search` | `DataView/SearchRecordRows` | 检索记录型数据集（Bleve 索引），支持全文、键、版本范围、过滤与排序 |
| `data view state` | `DataView/GetViewState` | 查看数据集查询索引（View）的代次、已建列、覆盖时间范围与变更日志跟随进度 |
| `data view wait-applied` | `DataView/WaitViewApplied` | 等待查询索引跟上此刻变更日志头部（写入或导入后确保马上可查） |

---

## 1. 快速查询 K 线：`data kline get`

支持两种定位数据集的方式（二选一）：
1. **传 `--dataset-id`**：已知结果数据集 ID 时直接读主库。
2. **传 `--tag-id` 与 `--interval`**：按空间、标签与周期现查 Collector 的 K 线任务，直采任务按 `frequency` 匹配，合成任务按 `target_frequency` 匹配。带分钟偏移的周期（如 `--interval 1h@15m`）只能由合成任务产出，同样可以按标签查。若同标签同周期存在多条任务且无法唯一区分，命令会列出候选数据集 ID，改传 `--dataset-id` 即可。

常用参数：`--space-id`（必填）、`--symbol`（必填，原样传入如 `BTC-USDT`、`600519.XSHG`）、`--interval`（默认 `1m`）、`--series-tag`（可选；省略读全部序列，空串读默认序列）、`--limit`（1..1000，默认 100）、`--from`/`--to`（RFC3339，`[start, end)`）、`--columns`（默认 `open,high,low,close,volume`，需 `quote_volume` 或 A 股附加字段时显式列出）、`--timeout`（默认 `15s`）、`--output`（0600 原子写入 JSON）。

```bash
# 按标签查最新 100 根加密货币 1m K 线（不带时间范围时按降序返回最新 limit 根）
./bin/moox-cli data kline get --space-id crypto --tag-id binance_spot --interval 1m --symbol BTC-USDT

# 查合成出来的分钟偏移 K 线（每小时第 15 分开始；data_time 落在 xx:15）
./bin/moox-cli data kline get --space-id crypto --tag-id binance_swap --interval 1h@15m --symbol BTC-USDT

# 按时间范围查并导出到文件（带任一时间边界时按升序返回最早 limit 根）
./bin/moox-cli data kline get --space-id crypto --dataset-id <结果数据集ID> --interval 1m \
  --symbol BTC-USDT --from 2026-11-20T00:00:00Z --to 2026-11-20T01:00:00Z \
  --columns open,high,low,close,volume,quote_volume,trade_num --output ./btc-1m.json
```

---

## 2. 查询采集结果与因子结果（View）：`data view query`

查询因子结果数据集、多标的横截面、或需要条件过滤与排序时，使用 `data view query`（读 `storage-view` 的 DuckDB 查询索引）：

```bash
# 查因子结果数据集的多个标的最近 50 行（先用 factor task show 或 metadata dataset list 找结果数据集 ID）
./bin/moox-cli data view query --space-id crypto --dataset-id <因子结果数据集ID> \
  --selectors '[{"subject_id":"BTC-USDT","frequency":"1h"},{"subject_id":"ETH-USDT","frequency":"1h"}]' \
  --from 2026-11-20T00:00:00Z --to 2026-11-21T00:00:00Z \
  --column ma__20 --column ret__1 \
  --sorts '[{"field_name":"data_time","desc":true}]' --limit 50

# 不确定数据集有哪些列时，先列出列定义
./bin/moox-cli metadata dataset columns --space-id crypto --dataset-id <数据集ID>
```

主要参数：
- `--selectors`：序列选择器 JSON 数组（可同时传多个 `subject_id` / `frequency` / 可选 `series_tag`）
- `--from` / `--to`：RFC3339 时间范围（左闭右开）
- `--column`：返回的列（可重复）
- `--filter`：过滤条件 JSON
- `--sorts`：排序 JSON，如 `'[{"field_name":"data_time","desc":true}]'`
- `--limit` / `--page` / `--page-size`：返回条数与分页控制

---

## 3. 导出主库时序行：`data rows export`

需要跳过 View 保留限制（例如查早于 View 根数窗口但仍在 Primary 保留期内的原始行）或配合 `factor_py_check.py rows-to-csv` 转 CSV 时，使用 `data rows export`：

```bash
./bin/moox-cli data rows export --space-id crypto --dataset-id <数据集ID> \
  --subject BTC-USDT --frequency 1h \
  --from 2026-10-01T00:00:00Z --to 2026-11-01T00:00:00Z \
  --columns open,high,low,close,volume --page-size 2000 --output ./btc-1h.json
```

- `--columns`、`--from`、`--to` 必填；`--page-size` 是最多导出总行数上限（默认 1000），达到上限会在 stderr 提示区间内还有更多数据并返回 `next_cursor`。
- `--series-tag` 省略表示该标的全部序列，显式传空串表示默认序列。

---

## 4. 批量统计行数：`data rows count`

排查历史导入完整性或数据覆盖情况时，优先用 `data rows count`（直读 Pebble 序列索引，同一时间点多序列只计一次，单次最多 2000 个标的）：

```bash
./bin/moox-cli data rows count --space-id crypto --dataset-id <数据集ID> \
  --selectors '[{"subject_id":"BTC-USDT","frequency":"1m"},{"subject_id":"ETH-USDT","frequency":"1m"}]' \
  --from 2026-11-01T00:00:00Z --to 2026-11-02T00:00:00Z
```

---

## 5. 检索记录型数据集：`data records search`

针对记录型数据集（Bleve 索引），支持全文检索、精确键、版本范围、过滤与排序：

```bash
./bin/moox-cli data records search --space-id <空间> --dataset-id <记录数据集ID> \
  --text-query "关键字" \
  --keys '["key1","key2"]' \
  --version-range '{"min_version":1,"max_version":100}' \
  --sorts '[{"field_name":"version","desc":true}]' \
  --column col1 --column col2
```

---

## 6. View 状态检查与等待同步：`data view state` / `wait-applied`

```bash
# 查看活动索引代次、已建列、覆盖时间范围与变更日志跟随位点
./bin/moox-cli data view state --space-id crypto --dataset-id <数据集ID>

# 等待查询索引跟上此刻变更日志头部（默认等 10000ms，上限 30000ms）
./bin/moox-cli data view wait-applied --space-id crypto --dataset-id <数据集ID> --wait-timeout-ms 15000
```

## 注意事项

- 行集为空表示查询成功但该区间尚无数据，不是 RPC 失败。
- 输出与诊断信息中严禁包含网关私钥、请求签名或 `moox.secrets.toml` 内容。
