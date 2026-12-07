# Storage 合并与 View 跟随变更日志执行计划（批 1）

状态：未编码，第二版。

- 2026-11-12 写第一版。同日用户答复了三个待确认问题，见第 7 节。
- 独立审查（Opus 5.5 xhigh）指出 11 项必须修改、12 项建议修改。本版已全部吸收，处理结果见第 8 节。

本批是“全仓设计审视”后定下的五批改造里的第 1 批。前提已与用户确认：

- 线上处于测试阶段，所有数据都可以删，程序都可以停。
- 全部批次合入后做一次全新部署，不写迁移和兼容代码。
- 批 1 合入 `main` 之后，现有线上不再接受新发布。

## 1. 目标与不做的事

### 1.1 目标

1. `storage-primary` 与 `storage-node` 合成一个进程。PrimaryStore 直接调用 Pebble Store，去掉从未用到的“多节点”抽象。
2. View 改为按游标读取变更日志，和因子机用的是同一个机制。行变更不再走“Outbox → JetStream → 持久消费者”。
3. 只有清库时才能改的表结构和键布局，趁这次一起改完：账本与完成标记的键、元数据里的冗余列、View 列、设备表等。
4. 主机快照改存 Monitor 自己的库，Storage 出故障时主机告警照常工作；Storage 里不再登记 mooxsys 空间。

### 1.2 不做的事

- View 仍是独立进程：DuckDB 走 CGO、常驻内存大，要和事实存储隔离。
- 记录型数据与 Bleve 保留。
- EventBus 保留，跨机事件照旧：周期完成、View 就绪、目标权重、观测。
- 行身份里的 `freq` 不动。它涉及所有调用方的键构造，收益和改动量不成比例。
- 请求体里的 `auth_info` 角色密钥不在本批删除，归批 4，和网关鉴权一起处理。
- **完成事件对所有数据集都带序列全集，整体移到批 3**，和因子侧“只按序列”一起改。原因见第 8 节 M3。
- 元数据缓存的深拷贝不在本批处理。共享的 proto 有被调用方改写的风险，要单独评估。
- 不为小概率场景新增状态、缓存、锁、重试。

## 2. 现状事实（均已读代码核实）

路径相对仓库根；`S/` 代表 `modules/storage/`。

### 2.1 进程与节点抽象

- 三个角色用同一个二进制，由环境变量选择（`S/cmd/server/main.go:54-60`）；角色为空时默认是 node（`main.go:53`）。
- 节点角色是独立进程，primary 通过解析器和转发适配访问它（`S/cmd/server/main.go:615-816`）。保留期清理也是一次 RPC（`:281`）。
- 五个 DataNode service 共 14 个方法（`S/proto/data_node.proto:215-250`），PrimaryStore 的 13 个方法与它们基本一一对应（`S/proto/primary_store.proto:144-160`）。
- 部署单元有三个：`packages/servicecatalog/catalog.yaml:1361`（primary）、`:1717`（node）、`:1752`（view）。
- 激活检查要经 RPC 到节点：`S/internal/service/catalog/activation.go:96-147` 查节点、服务地址、就绪和身份，默认走 `rpcNodeStateChecker`（`catalog/service.go:53`），用的是节点密钥（`main.go:90-93,131`）。所以合并进程与删除激活必须放在同一步。
- 节点连 EventBus 是同步的，失败就退出（`main.go:853-856`）。

### 2.2 变更日志的现有能力

实现在 `S/internal/service/datanode/pebble/changelog.go`。

| 能力 | 现状 | 对 View 够不够 |
| --- | --- | --- |
| 有序性 | 全局递增序号，与行写入在同一个 Pebble batch 里提交（`write.go:237-243`、`changelog.go:77-96`） | 够 |
| 断档检测 | 游标早于清理位置、超过头部、或存储身份不符时返回 `gap`（`changelog.go:179-183`） | 够；View 收到后重建 |
| 保留期 | 默认 7 天，按创建时间清理，挂在 Outbox 转发循环里（`changelog.go:262-265`、`S/internal/service/datanode/outbox/relay.go:155-167`） | 够；清理要移到别的循环（转发循环会变薄） |
| 游标推进 | 返回的 `NextCursor` 是“已扫描到”的位置，没有命中条目也会前进（`changelog.go:222`）；因子机每页都落盘（`modules/factor/internal/seriessync/sync.go:564-566`） | 够；View 必须沿用这个语义，否则空闲数据集会断档（见 3.3） |
| 内容 | 只记“标的、频率、起止时间”，不带行数据（`changelog.go:99-138`） | 够：View 现在本来也会回读 Primary 补全缺列的行（`S/internal/service/view/event_apply.go:22-44,270-280`） |
| 时间精度 | 起止时间只精确到秒（`changelog.go:135,140-145`），而且两端都含（`rows.proto:150`）；`ReadTimeSeriesRows` 是左闭右开（`rows.proto:100,111`） | **要改**，见 3.3 |
| 记录型行 | **不记**（`changelog.go:103-106` 跳过非时间序列行） | **要补** |
| 完成标记 | **不在日志里**，只进 Outbox。写入点有两个：写入方上报（`marker_store.go:28-94`）和账本判定（`period_progress.go:561-604` 的 `finalizePeriodBaseLocked`，自己开 batch） | **要补**，两个写入点都要追加日志条目 |
| 读取范围 | 必须给 `dataset_id`，扫描全局日志后过滤（`changelog.go:161,205-217`） | 够：每个 View 只读自己的数据集 |
| 等待新数据 | 没有，调用方只能定时再读 | 实时路径需要，见 3.3 |

现在的读取方只有因子：`modules/factor/internal/seriessync/sync.go:309,408,453,802`，经 `modules/factor/internal/storageio/changes.go:44-56`。因子机落盘的游标是三段格式（`sync.go:379-392`），段数不对会报“同步位点已损坏”。

### 2.3 行变更事件与同步点

- `rows.upserted`、`sync_point` 的消费者只有 Storage View（`packages/events/storage_consumers.go:25`）。
- 同步点：
  - Collector 补写通知追加的同步点（`modules/collector/internal/resample/notify.go:132-138`）**没有任何等待方**。全仓只有 `packages/events/validation.go:297` 校验 `sync_request_id` 非空，没有读取方；`OnBackfilled`（`resample/triggers.go:173-201`）不等 View；事件中心只在 `modules/callbackdispatcher/internal/catalog/catalog.go:141,154` 展示这个字段，并注明“内部字段，可以忽略”。`modules/collector/internal/marketfetch/contracts.go:40-42` 的 `SyncPointID` 是死字段。
  - 真正在等的只有两处：Collector 合成作业（`resample/jobs.go:303-325`，只决定作业什么时候标成功）和 CLI 导入（`modules/cli/internal/command/import.go:409-420`）。
  - `resample/catalog.go:220-275` 的“路由就绪握手”是为每个数据集的动态消费者准备的，新模型下没有意义。
- View 每处理一批行事件，都要把“已应用位置”同步落盘（`S/internal/service/view/event_apply.go:70-74,142-147`、`ready_fence.go:79-110,257-295`）。而 `committed_positions` 在生产路径上从没填过（`period_progress.go:544-549`），只被透传（`marker_message.go:48`、`period_event_apply.go:356`）。
- 现在的约定是：建索引期间的周期完成不发就绪事件，建成后也不补发（`docs/模块/存储.md:205`、`period_event_apply.go:181-195`）。
- EventBus 的重复消息去重窗口只有 2 分钟（`modules/eventbus/config/app.yaml:46`）。

### 2.4 View 的状态与列

- `c_indexed_from/to` 在元数据里只会被清空（`S/internal/service/catalog/metadata_space_view.go:184-185`）。真实的覆盖范围在 DuckDB 的 `view_meta` 里（`S/internal/service/viewindex/duckdb/index_manager.go:141,380-389`），策略读的是 DataView 返回的统计（`modules/strategy/internal/input/client.go:150-158`）。
- 读 `active_index_id` / `active_columns` 的外部位置：
  - 策略：`modules/strategy/internal/input/client.go:72,94`（索引代次）。
  - Collector：`modules/collector/internal/resample/catalog.go:408-412`（等列建好）。
  - 前端：`web/src/api/storage/types.ts:253,260`、`web/src/views/data/view-browse/index.vue:27-28`。
  - Storage CLI：`S/cmd/cli/view_metadata.go:111`、`reset_view_consumers.go:279,552,567`、`repair_view.go:57,451,610-620`。
- View 列有三种来源：显式列；没有显式列时取数据集全部启用列（`S/internal/service/view/maintenance.go:518-524`）；`follow_dataset_columns` 属性（`S/internal/service/metadata/sqlite/crud_dataset.go:654-660`）。
- 隐藏列由数据集里“已停用的列”推出（`S/internal/service/metadata/sqlite/crud_view.go:214,267`），前端因子结果页在用（`web/src/views/factor/results/factor-scope.ts:85-131`）。
- 记录型 View（Bleve）的建索引不读存量，建成后是空的（`S/internal/service/view/build.go:202-206`）。
- 元数据读取只读 JSON 列（`S/internal/service/metadata/sqlite/crud_helpers.go:135-169`）。

### 2.5 待删接口和字段的调用点

| 接口或字段 | 调用点 |
| --- | --- |
| `CheckDatasetActivation` / `ActivateDataset` | Collector：`resample/catalog.go:175,186`、`planner/taskresult/result.go:191-195,673,688`、`storageio/gateway.go:126-131`。Factor：`catalog/service.go:128`、`storageio/gateway.go:85-86`。CLI：`command/setup_storage.go:156-164`、`doctor.go:221-231`、`doctor/storage_activation.go`、`rpc_specs_metadata.go:110,117`、`setup_init.go:875-914`、`system_reset.go:134`。Storage CLI：`S/cmd/cli/main.go:169-171` 的 `activate-datasets`。Admin：`internal/console/policy.go:117,121` |
| 节点 RPC（`RegisterDataNode` 等 6 个） | Monitor：`hostmetrics/storage_gate.go:72-82`、`storagegateway/client.go:51-52`。Collector：`resample/catalog.go:475-476`、`rpc/service.go:417-418,938`。CLI：`command/setup_storage.go:138-152`、`setup_init.go:817-823`、`rpc_specs_metadata.go:119,174-176`、`metadata_implementation.go:716`、`storage_node.go`（`moox-cli storage node`）。Storage CLI：`register-node`。Admin：`internal/console/policy.go:84-85`、`cmd/e2e-console/main.go`（ListDataNodes）。前端：`web/src/api/storage/metadata.ts:213`、`http.ts:39`、`web/src/api/admin/signed-client.ts:107` |
| 数据集上的 `data_node_id` | Archive：`bootstrap/datasets.go:63`、`service/worker.go:73`、`worker/app/app.go:338-342`。Collector：`planner/storagesource/source.go:106`。Factor：`storageio/metadata.go:502,518`。种子：`config/setup/metadata.yaml` 各数据集；`S/internal/bootstrap/metadata/seed.go` |
| Collector 的“结果节点”配置 | `modules/collector/proto/collector.proto:53`、`collector/config/app.yaml:16`、`collector/internal/bootstrap/config.go:84,232,335`；CLI：`internal/setup/unitdeploy/control.go:180`、`internal/adminclient/cloudfunction.go:161`、`command/collector_task_create.go:28,73,95`；前端：`web/src/api/collector/index.ts:56`、`collection-tasks.vue:353,756,1048,1335` |
| Archive 按节点限并发 | proto 的 `DataNodeLoad`、`max_runs_per_data_node`、`busy_data_nodes`（`modules/archive/proto/archive.proto` 约 63、226、495-520 行）；`archive/schema/archive.sql:15`；`internal/store/tasks.go:23,48-89,213`；`internal/service/mgr.go:189,460`、`meta.go:13,27`；前端 `web/src/views/archive/tasks/task-detail-drawer.vue` |
| `UpsertViewColumn` / `ListViewColumns` | Collector：`resample/catalog.go:240,282,359-407`、`planner/taskresult/result.go:188-189,711,839,1147-1216`。策略：`input/client.go:97`、`gateway.go:89-90`。CLI：`command/metadata_implementation.go:268-607`、`rpc_specs_metadata.go:153,159`。Admin：`internal/console/policy.go:118` |
| `RestoreDatasetRows` | Collector：`planner/taskresult/result.go:235-247,698`、`storageio/gateway.go:195-196`。Factor：`storageio/metadata.go:342`、`gateway.go:65-66` |
| `UpsertViewPeriodDatasetState` / `ListViewPeriodDatasetStates` | Storage 之外无调用；primary 的 `runViewPeriodCleanupLoop` 与 `MOOX_STORAGE_VIEW_PERIOD_RETENTION`（`main.go:143,191-231`） |
| 设备表接口 | 运行时没有读取方；CLI 通用命令 `command/metadata_implementation.go:638,666`、`S/cmd/cli/reset_metadata.go:40`；种子 `config/setup/metadata.yaml:1817` |
| 维护命令 | `S/cmd/cli/reset_view_consumers.go`、`purge_dataset_events.go`、`eventbus_admin.go`、`repair_view.go`；`moox-cli` 的包装 `command/storage.go:23,35,79-105`；**系统重置依赖它们**：`command/system_reset.go:126`（`reset-view-consumers --reset-all-storage-data`）；Admin `sysdeploy/eventbus_ops.go` 与 sysdeploy proto 里的 `InspectEventBus` 等三个方法 |
| 网关路由表 | `packages/gatewayroute/route.go:32-56`：含 `CompleteViewInitialBuild`、ViewIndex 的 7 个方法，以及早已不存在的 `MergePrimaryRows`、`DataShard` 等旧名 |
| 部署 | `modules/cli/internal/setup/unitinstall/eventbus.go:39,211`、`unitinstall/state.go:16`、`unitdeploy/bootstrap.go:62,92,113`（`StorageNodeSecret`）；`S/config/storage.node.yaml`、`S/internal/config/loader.go:117`；Admin `cmd/cli/eventbus_credentials.go:452`（storage-eventbus 的 NATS 权限含 `rows.upserted`、`sync_point` 发布和 MOOX_STORAGE 消费者 API） |
| Monitor 与前端拓扑 | `modules/monitor/internal/healthview/pipeline.go:18`（“入库”环节的组件列表含 storage-node）；`web/src/views/ops/deployments/topology.ts:46,95-97` |

### 2.6 核实后与审视结论不符或需要补充的地方

1. **变更日志不能原样承载 View**。审视时说“变更日志已经提供同一能力”，实际缺：记录型行、完成标记（两个写入点）、等待新数据，起止时间的精度和区间开闭也对不上（见 2.2 表）。
2. **“View 列恒等于数据集启用列”大体成立，有一个反例**。Collector 的采集结果数据集和合成目标数据集，建数据集列和建 View 列用的是同一份筛选（`taskresult/result.go:1105-1130` 对 `:1147-1205`；`resample/catalog.go:159-162` 对 `:235-238`）。但种子里 stockus 日线 View 只声明了 6 列（`config/setup/metadata.yaml:1880-1935`），数据集有 9 列。改了以后，这个 View 会多出 `provider_id`、`source_id`、`provider_symbol` 三个文本列，写进已知差别。
3. **隐藏列要保留**。它来自数据集里已停用的列（因子成员停用后列还在索引里），不是 View 自己的状态。删 `t_view_columns` 后仍由数据集列的状态推出。
4. **写入方上报的完成标记不是“每期一条”**。它按“触发事件 + 周期”建查询索引（`marker_store.go:57-68,168-171`），补算会让同一期出现多条，新键要把触发事件放在周期之后。
5. **`c_indexed_from/to` 的读取方**。策略读的是 DataView 的统计，不受影响；只有 Collector 一处（`taskresult/result.go:520,542`）读元数据里恒为空的值，改读 DataView。
6. **`c_subject_tags_json` 不是冗余列**。它存的是“数据集绑了哪些标签”，`t_subject_tags` 存的是“标签有哪些成员”，两者不重复。它被用作查询条件（`crud_tag.go:166-170` 删标签时查引用方、`crud_tag_member.go:338-344` 的 `ListDatasetSubjects`），修订号触发器也监听它（`metadata.sql:408`）。保留。
7. **`collector_task_id` 是数据集和 View 的属性，不是标签的**。Collector 写入（`resample/catalog.go:105`、`taskresult/result.go:584`）、读取（`catalog.go:445`、`result.go:1340`），CLI 也读（`collector_task_purge.go:477`）。Storage 只在 `crud_tag.go:167` 读出来展示，不解释它。所以不提升为有类型字段，仍是调用方自用的属性。
8. **提交标记不能按数据集保留期清理**。`write.go:19-20` 的注释写明了原因：旧内容重放会盖掉补算写入的新结果。因子的触发消息来自 MOOX_STORAGE，保留 72 小时（`modules/eventbus/config/app.yaml:45`），这段时间里都可能重投。

## 3. 目标形状

### 3.1 进程

| 之前 | 之后 |
| --- | --- |
| `moox-storage-primary`（Metadata + PrimaryStore） | `moox-storage-primary`（Metadata + PrimaryStore + Pebble Store + 保留期清理 + 周期账本 + 跨机事件的 Outbox 转发） |
| `moox-storage-node`（Pebble） | 删除 |
| `moox-storage-view` | 保留，改为跟随变更日志 |

- 部署单元名沿用 `storage-primary`，不改名，避免目录、配置路径和文档大面积改动。
- 合并后 primary 启动时不因 EventBus 不可用而退出：Outbox 转发循环在后台连接，连不上就重试，做法同 `main.go:475-491`。否则 EventBus 一出问题，元数据和写入会一起下线。

### 3.2 RPC 增删

**删除**

- DataNode 的五个 service 共 14 个方法（改为进程内调用）。
- PrimaryStore：`AppendDatasetSyncPoint`、`WaitViewSyncPoint`、`RestoreDatasetRows`。
- Metadata：
  - 节点：`RegisterDataNode`、`UpdateDataNode`、`GetDataNode`、`ListDataNodes`、`DeleteDataNode`、`RebindDatasetDataNode`。
  - 激活：`CheckDatasetActivation`、`ActivateDataset`。
  - View 运行状态：`UpsertViewPeriodDatasetState`、`ListViewPeriodDatasetStates`、`RecordViewSyncPoint`、`CompleteViewInitialBuild`、`CommitViewSchemaExtension`。
  - View 列：`UpsertViewColumn`。`ListViewColumns` 保留，改为由数据集列推出。
  - 设备：`CreateDevice`、`UpdateDevice`、`GetDevice`、`ListDevices`。
- ViewIndex 的 7 个方法：改为进程内接口，去掉 proto 和监听。
- Admin sysdeploy 里只为 Storage 维护命令服务的 `InspectEventBus` 等三个方法。

**新增或改形状**

- `PrimaryStore.ReadDatasetChanges`：
  - 新增 `wait_ms`：没有新变更时最多等这么久，见 3.3。
  - 游标去掉 `node_id`，只留 `store_id` 和序号。
  - 仍要求 `dataset_id`。
- `DataView.GetViewState`：返回 View 当前的索引标识、代次、已建列、覆盖范围，以及已扫描到的变更序号。
- `DataView.WaitViewApplied(space_id, view_id, wait_timeout_ms)`：View 在服务端取当前日志头部序号，等自己扫描到不小于它时返回。语义和原来的同步点一致，调用方不用传序号，所以写入类 RPC 的响应也不用带回序号。
- `Metadata.CreateDataset` 可以带列定义，建好就能写入。
- `Metadata.DeleteDataset` 在服务端一次做完：先删元数据，再删行和账本。View 的索引交给 View 已有的退役索引清理（`main.go:400-408`），primary 不跨进程去删。

净减少约 38 个 RPC 方法。

### 3.3 View 跟随变更日志

**日志内容扩展**：`DatasetChange` 增加两种条目。

- 记录型行：列出被写入的记录键。
- 完成标记：**直接内嵌整条标记消息的字节**。组装 `ViewDataReady` 要用到状态、全集、失败名单、`detail_type`、`detail`（`period_event_apply.go:154-163`），改键之后也不能再按事件 ID 回查。条目和标记本体在同一个 batch 里提交；两个写入点（写入方上报、账本判定）走同一个函数。
- 起止时间改用 RFC3339Nano。

**读取：每个 View 一个跟随协程**

- 每个协程用现有的按 `dataset_id` 读取，游标、重试各自独立。一个 View 卡住（例如 `docs/模块/存储.md:323-334` 写的 Duplicate key 那类错误，不重启不会自己好）不影响其他 View，刚重建完、游标还落后的 View 也不会拖住别人。
- 不做全局读取循环，也不保留 `subject_dispatcher.go`。它绑定在 `*jetstream.Delivery` 上（`:15-41`），没法直接复用。
- 没有新变更时用 `wait_ms`，让服务端等到下一次提交再返回。实现是写入提交后广播一次进程内信号，几十行代码。实时链路对延迟敏感（收线到策略结果约 4 秒），定时轮询会给每一期加上半个轮询间隔的延迟。

**游标的含义**

- 游标是“已扫描到的位置”，和因子机一样：没有命中本数据集的条目时也会前进。
- 行和游标在同一个 DuckDB 事务里提交；Bleve 索引把游标写在索引旁的元数据里。
- 只扫描、没有写入的那部分前进先放在内存里，由每分钟的定时任务顺手写一次 `view_meta`。这样 A 股长假（休市连同周末超过 7 天）期间游标照样前进，节后不会因为断档而集体重建。
- `GetViewState` 和 `WaitViewApplied` 都按这个位置判断。

**应用**

- 行变更：按条目里的时间范围向 PrimaryStore 读整行，写入索引。
  - 回读区间的结束时间加一个频率步长。日志区间两端都含，读取接口是左闭右开；不加的话，全市场一期提交（开始等于结束）会一行都读不到，其他情况每段漏掉最后一根。
  - 回读前先按 View 的 `max_age` 丢掉已经过期的范围，补算和导入时不用整段读回来再丢掉。
  - 同一数据集连续的行变更合并后再读，减少因子结果逐成员写入造成的重复整行回读。
- 完成标记：轮到它时，该数据集在它之前的行必然已经应用，直接发布 `ViewDataReady`。
  - 发布成功后只推进内存里的游标，下次写行或定时任务再落盘。崩溃后可能重复发布少量就绪事件，接受。
  - 发布失败就停在这条标记上，稍后再试。这期间该 View 不再往后应用行。这和现在一样：现在 EventBus 故障时 View 完全收不到行。
- 建索引期间产生的完成标记只推进游标、不发布，保持“建索引期间的周期完成不补发”的现有约定，判定方法见下。

**新建与重建索引**

- 时间序列 View：和因子机的基线做法相同，不再“从 Stream 头重放”。要用到两个序号：
  - `H_start`：开始建索引时取的日志头部序号。按范围读存量行建索引，建成后从 `H_start` 继续跟随。
  - `H_done`：建成那一刻再取一次头部序号，记在索引元数据里。
  - 跟随时，序号落在 `(H_start, H_done]` 之间的行照常应用（写入是幂等的），完成标记只推进游标、不发布；序号大于 `H_done` 的完成标记才发布。
- 记录型 View：沿用现在的做法，建成后是空的，只跟随新写入。
- 收到 `gap`（游标早于日志保留起点，或存储被重建）时重建该索引。有了上面的游标语义，只有 View 进程停机超过 7 天才会断档。

**View 落后的监控**

- Outbox 只剩周期完成事件之后，Monitor 现在的积压检查（`modules/monitor/internal/observability/overview.go:306-310`）就反映不了 View 落后。
- View 上报每个 View 的“头部序号减已扫描序号”和滞后秒数，Monitor 加一项检查。

**随之删除**

- 事件 `event.storage.dataset.rows.upserted`、`event.storage.dataset.sync_point`，以及 `packages/events` 里对应的声明、校验、解码和消费者定义。
- 事件字段 `CollectorKlineBackfilled.sync_request_id` 和 `marketfetch/contracts.go:40-42` 的 `SyncPointID`。Collector 补写通知里追加的同步点直接删掉，不找替代：它没有等待方。
- Outbox 里的行载荷（`write.go:204-207,225-236`）。Outbox 只承载 `period.completed`；`ViewDataReady` 由 View 直接发布。
- 每数据集一个的动态消费者和 30 秒对账（`inventory_reconciler.go`），以及路由就绪握手（View 属性 `route_ready_request_id`；Collector 侧 `resample/catalog.go:220-275` 改成按 `GetViewState` 等列建好）。
- View 自写的消费运行时（`eventconsumer/` 整个目录）。
- 已应用位置落盘：`ready_fence.go`、`data_ready.go` 的待发队列和后台重试、`applied.json`、`pending.json`；`DatasetPeriodCompleted` 和 `ViewDataReady` 两处的 `committed_positions` 字段。
- 表 `t_view_period_dataset_states`、`t_view_sync_points`，以及 primary 的 `runViewPeriodCleanupLoop` 和 `MOOX_STORAGE_VIEW_PERIOD_RETENTION`。
- 运维命令 `reset_view_consumers.go`、`purge_dataset_events.go`、`eventbus_admin.go`；`repair_view.go` 只保留“重建指定 View”。
- `moox-cli system reset` 里依赖这些命令的步骤，改成“停 Storage → 删 Pebble 目录和 View 索引目录 → 启动”。
- MOOX_STORAGE Stream 去掉两个 subject，容量配置相应调小。

### 3.4 Pebble 键布局

| 键族 | 之前 | 之后 |
| --- | --- | --- |
| 行数据 `0x01`～`0x04` | 不变 | 不变 |
| 变更日志 `__changelog/` | 只记时间序列行，起止时间到秒 | 增加记录型行和完成标记两种条目；时间到纳秒 |
| Outbox `__outbox/` | 行事件 + 标记 | 只有周期完成事件 |
| 周期账本 | 每期 7 个键；另有 `_waiting/`、`_deadline/`、`_complete/` 三个二级索引、轮转游标和自定义合并算子 | `__period/{空间}/{数据集}/{频率}/{周期}` 一条记录（状态、快照引用、截止时间、成功位图）；每秒扫一遍未完成的记录判定截止 |
| 完成标记 | `__dataset_marker/{事件 ID 哈希}`，另有 `__period_marker/{哈希}` 查询索引 | `__marker/{空间}/{数据集}/{频率}/{周期}/{来源}/{触发事件哈希}`；账本来源的触发事件部分为空。按“触发事件 + 周期”的幂等查询直接点读 |
| 提交标记 `__commit/` | 永久保留 | `__commit/{写入日}/{空间}/{数据集}/{commit 哈希}`，固定保留 7 天，和数据集保留期无关。查重时把 8 个日桶各点读一次。同时更新 `write.go:19-20` 的注释 |
| 删除墓碑 `__dataset_deleted/` | 用于两个进程之间协调删除和恢复 | 删除，见下 |
| 序列快照 `__series_snapshot/`、`__series_effective/` | 不变 | 不变 |

- 保留期清理删行的同时，对 `__period/`、`__marker/` 用同一个截止时间做范围删除；`__commit/` 按自己的 7 天删除；变更日志的清理也移到这个循环。
- 删掉墓碑之后，要防止删除与写入并发留下孤儿行：写入在拿到数据集读锁之后，再查一次元数据确认数据集还在；`DeleteDataset` 先删元数据，再在写锁里删行（现有锁在 `cleanup.go:153-157`）。
- 同时删除没有调用方的函数：`EnsureDatasetPeriod`、`RecordDatasetPeriodFailures`、`FinalizeDatasetPeriod`、`GetDatasetPeriodProgress`、`GetDatasetPeriodStatus`、`PeriodStatusByKey`、`OutboxStats`；以及只为核对旧冗余表示而存在的 `period_inventory.go`（759 行）和对应的 CLI 命令；proto 里的 `PeriodFailureDisposition`、`DatasetPeriodFailureResult`、`reservation_id`。

### 3.5 元数据表（`S/schema/metadata.sql`）

- **删除的表**：`t_data_nodes`、`t_storage_devices`、`t_view_columns`、`t_view_period_dataset_states`、`t_view_sync_points`。17 张减到 12 张。
- **去掉重复存储**：每张表只保留主键、唯一约束、外键和查询条件用到的列，再加一列整条消息的 JSON。这一列由 `c_attrs_json` 改名为 `c_item_json`，名副其实。改名会牵动：
  - 触发器里的 `UPDATE OF c_attrs_json`：`metadata.sql:336`（标的）、`:381`（标签）。
  - 读写 JSON 的语句：`crud_tag.go:167`、`crud_dataset.go:660`、`crud_view.go:16` 的 `json_extract` / `json_set`。
- **删除的列**：数据集的 `c_data_node_id`、`c_binding_locked`；View 的 `c_active_index_id`、`c_active_columns_json`、`c_active_view_schema_hash`、`c_indexed_from`、`c_indexed_to`；其余写了但从不读的镜像列。**`c_subject_tags_json` 保留**（见 2.6 第 6 条）。
- **状态取值**收敛到代码实际用到的 `active`、`disabled`、`deleted`。
- **有类型字段**：Storage 会解释的属性键提升为消息上的正式字段，`attributes` 只留给调用方自用。
  - 数据集：`alignment`、`allowed_lateness_seconds`。
  - View：`maintenance_priority`；索引代次改由 `GetViewState` 返回，不再写进属性。
  - 随本批消失的键：`follow_dataset_columns`、`moox.columns_explicit`、`route_ready_request_id`。
  - `collector_task_id` 不提升，仍是调用方自用的属性（见 2.6 第 7 条）。
- **View 的已建状态**只存在索引文件里，由 `DataView.GetViewState` 对外提供；元数据只存 View 的声明。
- schema 版本号从 16 升到 17（`metadata.sql:19`）。
- 触发器随表的减少相应删除，格式遵守 AGENTS.md 的 schema 规范。

### 3.6 错误模型

- 存储层返回带类别的错误类型（参数错误、不存在、冲突、内部错误），在一处映射成错误码；删除按英文子串推断的 `S/internal/retinfo/metadata.go:14-58`，以及 `S/internal/service/view/maintenance.go:261-263` 里同类的死代码。
- 同一个服务统一成“业务失败一律走 `RetInfo`”，不再混用框架错误（`S/internal/service/primarystore/service.go:268-279`、`rows_read.go:36-39`）。
- Factor 按 `INNER_ERR` 判断基础设施错误（`modules/factor/internal/storageio/client.go:138-162`），Collector 也有错误分类，映射后的错误码要保持它们的判断不变。

## 4. 分步任务

- 每步独立成一个或几个提交，结束时全仓能编译，相关模块测试通过。
- **每一步顺带改掉它影响到的服务目录、网关路由表、前端、构建脚本和契约脚本**（如 `scripts/test/contract/test-storage-datanode-management-contract.sh`、`test-build-linux-local.sh`），保证每个中间提交都能通过 `make verify`（`.github/workflows/ci.yml:96,264`），不把这些攒到最后一步。
- 验证命令默认是在受影响的模块目录下 `go build ./...` 与 `go test ./...`（先设好 Go 工具链路径），以及 `scripts/check/` 下的边界检查。

**顺序**：T0 → T1 → T2 → T3 → T4 → T5 → T6 → T7 → T8 → T9 → T10 → T11。共用文件的步骤不并行：账本与完成标记（T4）、变更日志（T5）都改 `marker_store.go` 和 `period_progress.go`；View 列（T8）和元数据表（T9）都改 `metadata.sql` 与 `sqlite/crud_view*`。

### T0 测基线

- 在当前 `main` 上本地测旧路径：“501 标的、5m 一期全市场提交”、因子结果宽行、导入与补算三种场景，从提交到 `ViewDataReady` 的耗时。
- 数字写进第 6 节，作为 T6 的对比基线。新路径不再保留新旧两条路径的开关。

### T1 合并进程，同时删除激活与节点（Storage 内部）

- 改动：
  - `S/cmd/server/main.go`：`runPrimaryRole` 直接打开 Pebble Store；删 `runDataNodeRole`、节点解析器和转发适配、默认角色 node 的分支（`main.go:53`）；保留期清理、Outbox 转发循环挂到 primary，转发循环后台连接 EventBus。
  - `S/internal/service/primarystore`：依赖从“DataNode 客户端”换成 Store 接口。
  - `S/internal/service/datanode/service.go` 的 RPC 外壳删除，校验逻辑并入 PrimaryStore。
  - `S/proto/data_node.proto` 删除 service 定义，仍被引用的消息并入 `primary_store.proto`。
  - 删激活检查（`catalog/activation.go`）、两个激活 RPC、节点表与 6 个节点 RPC、`c_data_node_id`、`c_binding_locked`。
  - `CreateDataset` 可带列，建好即 `active`；`DeleteDataset` 服务端一次做完；删 `RestoreDatasetRows` 和删除墓碑，并按 3.4 防止删除与写入并发。
  - 配置：删 `MOOX_STORAGE_NODE_AUTH_SECRET`、`S/config/storage.node.yaml`、`S/internal/config/loader.go:117` 的节点分支。
  - 这一步保留旧的 RPC 方法名为空实现或转发，让调用方还能编译，T3 再删。
- 完成标准：只起 primary 与 view 两个进程，就能完成建数据集、写入、读取、周期完成、View 就绪全流程；EventBus 不可用时 primary 照常启动。
- 验证：`S/internal/service/e2e` 的端到端用例改成两进程后通过。

### T2 主机快照改存 Monitor，Storage 里去掉 mooxsys 空间（涉及 `modules/monitor`，见第 5 节）

- 放在调用方改造之前：T3 本来要改的 `monitor/hostmetrics/storage_gate.go` 会被这一步整个删掉。
- 改动：见第 5 节的“改动”与“mooxsys 空间的处理”。
- 完成标准：
  - 停掉 Storage 时，主机在线状态和阈值告警照常。
  - `config/setup/metadata.yaml` 和两份 `moox.toml.example` 里不再出现 `mooxsys`。
  - `"mooxsys"` 字面量只在 `packages/events` 定义一处。
- 验证：Monitor、HostAgent、Admin、CLI、`packages/report`、`packages/events` 的测试；前端 `space`、`home`、`arrival-model`、`archive-model` 的单测。

### T3 调用方去掉节点与激活

- 改动：按 2.5 表的前四行和第七、八行逐处修改。
  - Collector：`resample/catalog.go` 的 7～8 步编排和补偿收成一次调用；`taskresult/result.go`；“结果节点”配置整条链（proto、配置、bootstrap、CLI 的 `unitdeploy/control.go`、`adminclient/cloudfunction.go`、`collector_task_create.go`，前端采集任务页）。
  - Factor：`catalog/service.go`、`storageio/metadata.go`、`storageio/gateway.go`。
  - Archive：按节点限并发改成全局并发上限，`max_runs_per_data_node` 改名 `max_concurrent_runs`，数值沿用；proto、`archive.sql:15`、`store/tasks.go`、`service/mgr.go`、`meta.go`、worker、前端任务详情一并改。
  - CLI：`setup_storage.go`、`setup_init.go`（注册节点与激活两段）、`doctor.go` 与 `doctor/storage_activation.go`、`rpc_specs_metadata.go`、`metadata_implementation.go`、`storage_node.go` 整个删除；Storage CLI 的 `register-node`、`activate-datasets`。
  - Admin：控制台白名单 `internal/console/policy.go`、`cmd/e2e-console/main.go`。
  - 部署：`unitdeploy/bootstrap.go` 的 `StorageNodeSecret`、`unitinstall/state.go:16`、`unitinstall/eventbus.go` 里 node 的凭据分发。
  - Monitor：`healthview/pipeline.go:18` 的“入库”组件列表去掉 storage-node。
  - 服务目录删 `storage-node` 组件；网关路由表 `packages/gatewayroute/route.go:32-56` 清掉节点方法和早已不存在的旧名。
  - 前端：`web/src/api/storage`、数据集管理页去掉节点和激活；`web/src/views/ops/deployments/topology.ts:46,95-97`。
  - 种子：`config/setup/metadata.yaml` 去掉各数据集的 `data_node_id`；`S/internal/bootstrap/metadata/seed.go` 同步。
  - 删除 T1 留下的旧方法。
  - Factor `catalog/reconcile.go:89,210` 对 `DataNodeID` 的要求，必须和种子里删 `data_node_id` 放在同一个提交（T1 审查提醒）。
  - `DeleteSpace` 级联删掉 SQLite 里的数据集，却不删 Pebble 行，保留期清理也找不到这些行。改成和 `DeleteDataset` 一样服务端一次做完（T1 审查发现的已有问题）。
- 完成标准：仓库里不再出现 `data_node_id`、`binding_locked`、`ActivateDataset`、`storage-node`。
- 验证：各调用方模块测试；`moox-cli` 的元数据导入用例。

### T4 账本与完成标记改键

- 改动：
  - `period_progress.go` 按 3.4 重写为每期一条记录。
  - `marker_store.go` 改键；两个标记写入点收成一个函数（T5 在这个函数里追加日志条目）。
  - 提交标记按写入日分桶，固定保留 7 天，查重时读 8 个日桶。
  - `cleanup.go` 增加 `__period/`、`__marker/`、`__commit/` 的范围删除。
  - 删死函数、`period_inventory.go` 及其 CLI 命令、proto 里的死消息和死字段。
- 完成标准：
  - 现有“完成、降级、迟到提交、重复提交、截止判定”的用例全部保留并通过。
  - 新增用例：超过保留期后账本与标记被清理；7 天内同一 `commit_id` 重放被识别为重复。
- 验证：`S/internal/service/datanode/pebble` 的测试。
- 说明：账本是“周期是否完成”的唯一权威。改写前先把现有判定用例整理成表驱动的金样，再动实现。

### T5 变更日志扩展

- 改动：
  - `changelog.go`：新增记录型行条目和完成标记条目（内嵌整条标记消息）；起止时间改 RFC3339Nano；`ReadDatasetChanges` 支持 `wait_ms`；游标去掉 `node_id`。
  - T4 收好的标记写入函数里，在同一 batch 追加日志条目。
  - 变更日志的清理从 Outbox 转发循环移到保留期清理循环。
  - 因子侧适配游标格式：`modules/factor/internal/storageio/changes.go`、`seriessync/sync.go`，只改字段不改逻辑，因子忽略新增的两种条目。全新部署会清空因子机本地库，不处理旧的三段游标。
- 完成标准：新增用例覆盖“行、标记、记录型行在日志里的相对顺序”“两个标记写入点都进日志”“等待在提交后立即返回”“断档返回 gap”。
- 验证：`S/internal/service/datanode/pebble` 与因子 `seriessync` 的测试。

### T6 View 跟随器

- 改动：
  - 新增 `S/internal/service/view/follow`：每个 View 一个协程，游标管理按 3.3。
  - `S/internal/service/viewindex/duckdb`：`view_meta` 增加已扫描序号，行写入和序号在同一个事务里；Bleve 索引同样记录序号；每分钟的定时任务落盘只扫描未写入的前进。
  - 回读区间结束时间加一个频率步长；先按 `max_age` 丢掉过期范围；同一数据集连续变更合并后再读。
  - `build.go`：时间序列 View 的新建与重建改成“取 `H_start`、读存量、建成时记下 `H_done`、从 `H_start` 跟随”；`(H_start, H_done]` 之间的完成标记只推进游标、不发布。
  - 完成标记处理：发布 `ViewDataReady`，成功后推进内存游标。
  - 新增 `DataView.GetViewState`、`DataView.WaitViewApplied`。
  - 上报 View 落后的指标，Monitor 加检查。
- 完成标准：
  - 跟随路径下端到端用例通过。
  - 本地压测三种场景，从提交到 `ViewDataReady` 的耗时不高于 T0 的基线。
  - 空闲数据集 8 天没有写入后，游标仍在保留起点之后，不触发重建。
  - 建索引期间写入的周期完成，建成后不发布就绪事件；建成之后的周期完成照常发布。
- 验证：端到端用例；`S/internal/service/view` 的测试；压测数字写进第 6 节。数字不达标不进 T7。

### T7 删除旧管道

- 改动：
  - 按 3.3“随之删除”的清单执行。
  - Collector：`resample/notify.go` 的同步点、`CollectorKlineBackfilled.sync_request_id`、`SyncPointID` 直接删；`catalog.go:220-275` 改用 `GetViewState` 等列建好；`resample/jobs.go:303-325` 的合成作业结束时不再等 View（旧代码在线上从未真正等过，T7 审查后定为恢复这一实际行为，避免 View 重启或重建期间作业被标失败）；`marketstorage/storage.go`、`storageio/gateway.go` 的同步点适配删除。
  - CLI：`import.go` 改用 `WaitViewApplied`；`command/storage.go` 删除三个维护命令的包装；`system_reset.go` 改为“停 Storage → 删 Pebble 和 View 索引目录 → 启动”。
  - 事件中心：`catalog/catalog.go:141,154` 删掉 `sync_request_id` 的展示。
  - Admin：`eventbus_credentials.go:452` 收窄 storage-eventbus 的 NATS 权限（去掉两个 subject 的发布和 MOOX_STORAGE 消费者 API）；删 sysdeploy 的三个方法和 `eventbus_ops.go` 里对应的实现。
  - EventBus：`modules/eventbus/config/app.yaml` 的 MOOX_STORAGE 去掉两个 subject，容量调小。
- 完成标准：仓库里不再出现 `SyncPoint`、`rows.upserted`、`committed_positions`、`applied.json`、`pending.json`、`reset-view-consumers`。
- 验证：`scripts/check/verify-event-contracts.sh`、`check-event-topology-declarations`；全仓测试。

### T8 View 状态归属与 View 列

- 改动：
  - 删元数据里 View 的已建状态列和两个提交 RPC；`S/internal/service/view/maintenance.go` 里“元数据与索引文件不一致”的补提交逻辑删除。
  - 删 `t_view_columns`、`UpsertViewColumn`、`follow_dataset_columns`、`moox.columns_explicit`；`ListViewColumns` 由数据集启用列推出，隐藏列仍按数据集已停用列推出。
  - 外部读取方改读 `GetViewState`：策略 `input/client.go:72,94`、Collector `resample/catalog.go:398-412` 与 `taskresult/result.go:515-545`、前端 `view-browse`、`S/cmd/cli/view_metadata.go`。
  - Collector 建 View 时不再逐列调用（`resample/catalog.go:234-250`、`taskresult/result.go:1147-1170`）。
  - 种子里的 `view_columns` 段删除。
- 完成标准：给数据集加一列后，View 自动出现该列，不需要任何 View 侧的调用。
- 验证：策略 `input` 包测试；因子结果页与 View 浏览页手工走查。

### T9 元数据表整理

- 改动：
  - 按 3.5 修改 `metadata.sql` 与 `S/internal/service/metadata/sqlite/*`：`c_attrs_json` 改名及其触发器和 JSON 语句、删冗余列、状态取值、schema 版本号。
  - 属性键提升为字段：proto、校验、调用方写入处。
  - 删设备表与 4 个 RPC，种子里的 `devices` 段删除。
- 完成标准：`metadata.sql` 能载入空 SQLite 数据库；`git diff --check` 通过；表数为 12。
- 验证：元数据 CRUD 测试；种子导入用例。

### T10 ViewIndex 改进程内接口，统一错误模型

- 改动：删 `S/proto/view_index.proto` 的 service 与监听（`S/cmd/server/main.go:387-391`），仍被用作内部数据结构的消息保留或改成 Go 类型；按 3.6 统一错误。
- 完成标准：View 进程只对外提供 DataView 一个服务。
- 验证：Storage 模块测试，以及 Collector、Factor 的错误分类测试。

### T11 部署、文档与全量验证

- 改动：
  - `moox.toml.example`、`modules/cli/internal/configinit/moox.toml.example`：`[deployments]` 去掉 `storage-node`。
  - `modules/cli/internal/setup/`：`unitinstall/storage.go`、`unitdeploy/unit.go`、`unitpackage/package.go`、`deployscan/steps.go`、`config/topology.go` 等，对三个角色的处理改成两个；`setup_storage_secrets.go` 去掉节点密钥。
  - `scripts/build/build.sh`、`build-linux-local.sh`：去掉 `storage-node` 目标（若前面步骤还没改）。
  - 文档：`docs/模块/存储.md`、`docs/总体设计.md`（第 4、7、8 节）、`docs/模块/事件总线.md`、`docs/部署与运维.md`、`skills/moox` 里涉及的参考文档。
  - 部署说明写明：全新部署前清空 EventBus 的 JetStream 数据目录（MOOX_STORAGE 去掉 subject 后，有存量消息 EventBus 会拒绝启动），以及因子机本地库。因子机本地库清空后要重新做初始数据导入，长回看因子要靠全量历史，否则算不出来。
  - 部署说明还要写明（T3 留下）：Pebble 目录从 `pebble/storage-node-0` 变为 `pebble/storage-primary`；线上 `moox.toml` 的 `[deployments]` 去掉 `storage-node`；操作员状态目录里带 `storage_node_secret` 的旧 `runtime-identity.json` 要先删；归档 worker 配置的 `max_runs_per_data_node` 改为 `max_storage_runs`，mgr 与 worker 一起升级；`[storage_retention.spaces.mooxsys]`、`[storage_view.max_age.spaces.mooxsys]` 两段删掉（T2 留下）。
- 完成标准：本地用新包完成一次“空库安装 → 导入元数据 → 写入 → 周期完成 → View 就绪 → 查询”的全流程。
- 验证：`scripts/test/contract/` 下与 Storage、目录、构建相关的检查；CI 全绿。
- 验证记录（2026-11-12）：先在 48134b44 上跑全量；处理第 1 轮审查后（f15d406e）在新的临时 worktree 里重跑了 verify 三组与 `make test-go`，都通过，并另跑了 storage、collector、factor、strategy 全模块测试。
  - 在 HEAD 的临时 worktree 里（避开主仓库的未跟踪文件）跑 `make -k verify-ci-core verify-ci-contracts verify-ci-storage`（含 proto-check、gofmt、边界检查、test-skill-contracts、Storage 契约）与 `make test-go`（Go 全工作区测试与 vet），全部通过；`pnpm docs:build` 通过。
  - 前端（web 没有改动）：vitest 223 个文件、1645 个用例，`vue-tsc --noEmit`、`scripts/check-*.mjs` 七个、prettier 检查全部通过。
  - 本机多进程全流程（macOS，新构建的 moox-eventbus、moox-storage、moox-storage-cli）：`moox-storage-cli init` 与 `import-seed` 建空库并导入种子 → 启动 EventBus（开发配置，无 TLS 与鉴权）、storage-primary、storage-view → View 自动建好 stockus 日线索引 → `UpsertFields` 写 3 行并 `ReportDatasetPeriodCompleted` → 写入后 14ms 收到 ViewDataReady → `WaitViewApplied` 后 `QueryTimeSeriesRows` 查到 3 行；读不存在的数据集返回 NOT_FOUND；storage-view 只监听 DataView 20103 与健康、管理、指标端口。不经网关与 Access，种子里只有一个时序 View，账本判定完成的路径由进程内的 `TestPrimaryAndViewProcessesCompletePeriodFlow` 覆盖。
  - 没跑：`test-rust`（本机没有 cargo）、eslint（前端没有改动）、Linux 上的 `setup deploy-unit` 真实安装。

## 5. Monitor：主机快照改存自己的库（T2）

**现状**

- Storage 元数据检查没通过时，主机快照直接丢弃，在线登记也不更新：`modules/monitor/internal/bootstrap/metrics_runtime.go:241-245`。
- 写 Storage 成功后才更新最新快照、才评估 CPU、内存、磁盘阈值：`modules/monitor/internal/hostmetrics/hostmetrics.go:266-292`。
- 每分钟十几次元数据调用，只为确认 4 个系统数据集的结构：`modules/monitor/internal/hostmetrics/storage_gate.go:44-100`。
- 后果：存储机不可达或磁盘写满时，阈值告警停掉，3 分钟后所有主机被判“停止上报”。

**改动**

- `modules/monitor/schema/monitor.sql` 新增 `t_monitor_host_samples(c_agent_id, c_observed_at, c_snapshot)`，保留 7 天，由现有清理循环删除。4 台主机约 4 万行。
- 处理顺序改为：登记在线 → 评估阈值 → 写本地表。
- `QueryHostMetricHistory` 改读本地表，可查范围从 72 小时放宽到 7 天。
- 删除 `hostmetrics/storage_writer.go`、`storage_reader.go`、`storage_gate.go`，以及 `storagegateway/client.go` 里只为它们服务的方法。
- Monitor 配置：删 `modules/monitor/config/app.yaml:91-100` 的主机快照写 Storage 配置段，以及 `modules/monitor/internal/config/config.go:513-514` 对它的校验。

**完成标准**：停掉 Storage 时，主机在线状态和阈值告警照常工作。

**mooxsys 空间的处理**（2026-11-12 逐处核实后由用户确认：Storage 里不再登记这个空间，只在代码里留常量）

`mooxsys` 现在有两种互不相干的用途，只是名字相同。

用途一：Storage 里的一个真实空间，内容只有主机指标。本步整体删除。

- `config/setup/metadata.yaml` 里所有 `space_id: mooxsys` 的条目。已逐段核对，全部属于主机指标：
  - 空间（33 行）、数据源 `moox_host_agent`（108 行）、4 个数据集（213～241 行）。
  - `host_*` 字段（1134～1329 行）、数据集列（1511～1810 行）。
  - 4 个 View（1836～1872 行）、View 列（1935～2223 行）。
- 保留期配置：
  - `moox.toml.example` 与 `modules/cli/internal/configinit/moox.toml.example` 的 `[storage_retention.spaces.mooxsys]`、`[storage_view.max_age.spaces.mooxsys]`。
  - `modules/cli/internal/setup/config/config.go:205` 的默认保留期。
  - `modules/cli/internal/configinit/editform.go:100,148` 的空间显示名与排序。
- 只为这个空间写的特判：
  - `modules/storage/internal/bootstrap/metadata/seed.go:236`。
  - `modules/cli/internal/command/metadata_implementation.go:32,41,924`（显示名与内部空间导入）。
  - `modules/cli/internal/command/metadata_spaces.go:41` 的 `scope=internal` 跳过分支：种子里不再有内部空间。
- Monitor 里因“主机快照写在 Storage 的系统数据集里”才存在的特判：
  - `internal/hostmetrics/hostmetrics.go:20` 的 `SpaceID`。
  - `internal/bootstrap/business_freshness.go:238`（不查新鲜度）、`internal/healthview/pipeline.go:56-57`（不进链路）。
  - `internal/metrics/storage.go:255,271`（不算未归档）、`internal/metrics/bar_arrivals.go:59,82`。
  - `internal/bootstrap/default_alerts.go:114`（View 只留 5000 根的采样说明）、`internal/hostmetrics/rule_cache.go:103` 的注释。
  - `internal/metrics/scope.go` 的 `ValidateMetricSpace`：没有调用方，删除。
- `packages/report/handler.go:84` 的“系统数据不补报”特判：理由是 Monitor 往系统数据集写快照、水位会前进。这个理由不存在了，一并删除。
- 前端里只因 Storage 返回过这个空间的数据集才存在的过滤：`web/src/views/ops/monitor/arrival-model.ts:20`、`web/src/views/archive/shared/archive-model.ts:386`。
- `web/src/store/modules/space.ts:42` 的空间列表过滤也删。空间列表来自 Admin 的 `ListSpaces`，而 `metadata_spaces.go:41` 从来不把内部空间写进 Admin，这处过滤在线上本来就不起作用。只有 `modules/admin/cmd/e2e-console/main.go:117` 的测试种子带它，随之改掉。

用途二：表示“不属于任何市场”的范围标签。行为不变，保留。

- Admin 的系统密钥（网关密钥环、EventBus 凭据）挂在它下面：`modules/admin/internal/service/keys/store.go:235`、`modules/admin/cmd/cli/eventbus_credentials.go:260,264,283`。`modules/admin/internal/service/secret/model/secret.go:35,46` 按前缀识别系统密钥，前缀匹配的语义保留。
- 事件信封的空间字段：下架事件 `packages/events/instrument_delist.go:30`、主机快照 `modules/hostagent/internal/eventpublisher/jetstream.go:58`、事件中心的测试事件 `modules/callbackdispatcher/internal/rpc/service.go:130`。
- Monitor 里与空间无关的告警和检查按它归类：
  - `internal/metrics/scope.go:11` 的 `InternalMetricSpaceID`，被 `module_health.go:53`、`kline_freshness.go:194`、`business_freshness.go:88` 用作检查的空间标签。
  - `internal/store/alert.go:60`、`internal/store/check.go:189`、`internal/observability/overview.go:1086`。
- 指标上报的默认空间 `packages/report/config.go:12`；Admin 业务重置命令的默认值 `modules/admin/cmd/cli/reset_business.go:28`。
- 前端：首页告警的“系统”标签（`web/src/views/home/home.vue:458`）、设置页把它标为不能设为当前空间（`web/src/views/settings/spaces/index.vue:51-52`），保留 `isSystemSpace`；事件中心的字段说明 `web/src/views/events/shared/event-center-utils.ts:294` 不变。

常量收口：`"mooxsys"` 只在 `packages/events` 定义一处（例如 `events.SystemSpaceID`），现在的 `DelistSystemSpaceID` 和 Monitor 的 `InternalMetricSpaceID` 改为引用它。Admin、Monitor、HostAgent、事件中心、`packages/report` 都已经依赖 `packages/events`，改为引用这个常量不新增依赖。

## 6. 风险与已知差别

| 项 | 说明 | 处理 |
| --- | --- | --- |
| View 应用延迟 | 应用路径刚做过耗时优化；改成“读日志 + 回读整行”后，每期多一次按时间范围的读取 | T0 先测基线；T6 压测三种场景，数字不达标不进 T7 |
| 字段级增量变成整行回读 | 旧事件带变更的字段值，新路径读整行再写；因子结果逐成员写入时，同一行会被多次整行写入索引 | 同一数据集连续的行变更合并后再读 |
| 完成判定重写 | 账本是“周期是否完成”的唯一权威 | T4 先固化金样再改，保留全部现有判定用例 |
| 就绪事件可能重复 | 发布成功后游标只在内存里推进，崩溃后会重发少量就绪事件；EventBus 只在 2 分钟内去重 | 已知差别。Strategy 按 `BarEnd` 去重（`modules/strategy/internal/trigger/handler.go:321-326`）；事件中心可能把重复事件转发给用户回调（未核实它是否去重） |
| EventBus 故障时 View 停在完成标记上 | 就绪事件发不出去，该 View 不再往后应用行，DataView 查询停在旧数据 | 已知差别，和现在相同：现在 EventBus 故障时 View 完全收不到行 |
| EventBus 故障期间重启的 View | storage-view 启动时要先连上 EventBus（建就绪事件发布器）才开始跟随变更日志和启动维护：这期间不应用任何行、也不建新索引，`/readyz` 不就绪，已建好的索引照常可查（停在重启前的数据） | 已知差别（T6）：与旧路径相同，旧路径也要连上 EventBus 才消费；EventBus 恢复后自动接着跟随 |
| View 停机超过 7 天 | 游标早于日志保留起点，索引要整体重建 | 已知差别，写进存储文档 |
| 记录型 View 重建后为空 | Bleve 建索引不读存量（`build.go:202-206`），断档重建会清空记录索引，事实仍在 Pebble 里 | 已知差别（用户已接受）。有了新的游标语义，只有 View 停机超过 7 天才会发生 |
| stockus 日线 View 多三列 | View 列等于数据集启用列后，多出 `provider_id`、`source_id`、`provider_symbol` 三个文本列 | 已知差别，写进存储文档 |
| 写入方上报的完成标记随保留期清理 | 超过保留期后，按“触发事件 + 周期”的幂等查询查不到旧记录 | 已知差别：超过保留期的周期不会再被重报 |
| 提交标记只保留 7 天 | 同一 `commit_id` 7 天后重放会被当作新提交 | 已知差别：最长的重投来源是 MOOX_STORAGE 的 72 小时 |
| 不再有离线修复命令 | `reset-view-consumers`、`purge-dataset-events`、账本盘点随旧机制删除，`repair-view` 只剩“重建指定 View” | 已知差别（用户已同意）：出问题时重建 View，或清库重装 |
| 跨模块改动面 | T3、T7、T8 要同时改 Collector、Factor、Strategy、Monitor、Archive、CLI、Admin、前端 | T1 先保留旧方法名让调用方能编译，T3 改调用方后再删 |
| 与批 2、批 3 的交界 | 批 2 会把 CloudFunction 并入 Collector；批 3 会改因子的按序列口径，并承接“完成事件对所有数据集都带序列全集” | 本批不动这两处的逻辑，只做字段和接口适配 |
| 与批 4 的交界 | 批 4 把空间收到只在 Storage 存一份后，Admin 校验密钥所属空间时会去查 Storage，而 Storage 里已经没有 mooxsys | 批 4 必须保留 `secret.go:46` 的系统密钥前缀判断，不经 Storage 校验，否则建不了网关与 EventBus 密钥。批 4 的计划写好前先记在这里 |
| 本批合入后线上不能再发布 | 服务目录和事件定义变了，新旧二进制不能混跑 | 已与用户确认：线上保持旧版本不动或停机，直到全部批次完成后全新部署 |
| 不可变字段等错误改成 INVALID_PARAM（T10） | 原来按英文子串落到 INNER_ERR 的不可变字段、中文参数错误、重名、字段组非空等改为参数错误、冲突或不存在；Factor 对账结果数据集遇到参数错误时把因子任务标为未就绪、触发事件 NAK 重试，而不是继续计算、写入时再被拒绝 | 已知差别（2026-11-12 主会话接受）：写进存储文档的错误码一节 |

压测数字：

- 旧路径基线（T0，2026-11-12，本机 Apple M4、10 核、32GB，分支 `feature/storage_merge_view_follow`，基于 main `cbee766e`）：

  | 场景 | 提交到 `ViewDataReady`：中位数 / 最大 | 写入调用：中位数 / 最大 | 完成标记写入后到就绪：中位数 / 最大 |
  | --- | --- | --- | --- |
  | K 线：501 标的、5m 一期，一次 `CommitTimeSeriesBatch`，账本判定完成 | 77ms / 85ms | 22ms / 35ms | 53ms / 55ms |
  | 因子结果宽行：501 标的 × 20 列（每期请求约 285KB），`UpsertFields`（带 commit_id）+ `ReportDatasetPeriodCompleted` | 119ms / 121ms | 40ms / 43ms | 78ms / 84ms |
  | 导入/补算：单标的 5000 根，`UpsertFields` 每批 1000 行，最后一条 producer 完成标记 | 370ms / 379ms | 204ms / 219ms | 166ms / 169ms |

  - 每个场景 1 轮预热不计入，之后 5 轮。各轮“提交到就绪”：K 线 85、76、75、77、81ms；因子 118、119、121、118、121ms；导入 379、370、373、363、369ms。
  - 运行方法（在 `modules/storage` 下）：`MOOX_VIEW_READY_BENCH=1 go test ./internal/service/e2e/ -run TestViewReadyLatencyBench -count=1 -v -timeout 60m`，全程 213 秒，其中装配与预填 209 秒。
  - 压测代码：
    - `S/internal/service/e2e/view_ready_latency_test.go`：场景、数据和统计，与传输方式无关。
    - `view_ready_latency_legacy_test.go`：旧路径的装配。T6 只要另写一份新路径装配，实现同一个 `readyBenchEnv` 接口；T7 删除旧装配。
  - 参数用环境变量调整：`MOOX_VIEW_READY_BENCH_ROUNDS`、`_SUBJECTS`、`_KLINE_BATCHES`、`_FACTOR_COLS`、`_IMPORT_BARS`、`_PREFILL_BARS`。本次全部用默认值：5 轮、501 标的、K 线 1 次提交、因子 20 列、导入 5000 根、预填 10000 根/序列。
  - 口径：
    - 终点是订阅端收到 `ViewDataReady` 的时刻。收到后再查一次 View，确认该期的行数（501，或导入的 5000 根）已全部可查。
    - K 线 View 和因子 View 先直接写入 501 × 10000 根历史，让 DuckDB 索引规模接近生产。DuckDB 内存上限按生产设为 967MB。
    - 导入写进同一个 K 线数据集，每轮用一个新标的，区间与预填不重叠。
  - 与生产的差别：
    - Primary、DataNode、View 都在一个进程内，没有 RPC。
    - EventBus 是内嵌 NATS JetStream，文件存储，本机回环连接。Outbox 转发、View 消费者参数（1/1/1、ack 120s）、Stream 主题与 8MB 上限都按生产配置。
    - View 周期状态（`UpsertViewPeriodDatasetState` 等）用内存实现，不经 SQLite 和元数据 RPC。生产的账本场景还要多两次元数据调用，所以这份基线偏快，对 T6 是更严的标准。
    - 三个数据集共用一个静态消费者，生产是每个数据集一个。场景串行执行，两者等价。
    - CLI 导入实际等的是同步点（`WaitViewSyncPoint`，50ms 轮询）。同步点在新路径里删除，这里统一用完成标记的就绪事件作终点。
  - 观察：旧路径每个行事件处理后都有一次“围栏落盘”（`applied.json`），日志里单次几十到一百多毫秒，是导入场景“标记后到就绪”的主要部分之一。
- 新路径（T6，2026-11-12，同一台机器，分支 `feature/storage_merge_view_follow`，提交 `dbbe20ec`）：

  | 场景 | 提交到 `ViewDataReady`：中位数 / 最大 | 写入调用：中位数 / 最大 | 完成标记写入后到就绪：中位数 / 最大 | T0 基线（中位数） | 同一轮复测旧路径（中位数） |
  | --- | --- | --- | --- | --- | --- |
  | K 线：501 标的、5m 一期，账本判定完成 | 52ms / 62ms | 22ms / 37ms | 29ms / 33ms | 77ms | 82ms |
  | 因子结果宽行：501 标的 × 20 列 | 83ms / 88ms | 42ms / 42ms | 41ms / 46ms | 119ms | 126ms |
  | 导入/补算：单标的 5000 根，每批 1000 行 | 264ms / 268ms | 205ms / 211ms | 59ms / 63ms | 370ms | 411ms |

  - 各轮“提交到就绪”：K 线 58、50、50、52、62ms；因子 80、83、87、80、88ms；导入 266、268、262、264、254ms。三种场景都低于 T0 基线，约快三成。
  - 再加 40 个没有写入的数据集与 View（`MOOX_VIEW_READY_BENCH_IDLE_VIEWS=40`，它们的跟随器一直在服务端等待新变更）：K 线 49ms、因子 84ms、导入 267ms（中位数），与不加时持平，几十个空闲跟随器没有可见开销。
  - 同一轮用 `MOOX_VIEW_READY_BENCH_LEGACY=1` 复测旧路径：K 线 82ms、因子 126ms、导入 411ms，比 T0 稍慢，说明机器状态略差，新旧对比的结论不变。
  - 运行方法同 T0（默认就是新路径）：`MOOX_VIEW_READY_BENCH=1 go test ./internal/service/e2e/ -run TestViewReadyLatencyBench -count=1 -v -timeout 60m`。新路径装配在 `view_follow_env_test.go`：View 进程启动前直接建好索引并预填 1 万根/序列，记下当时的日志头部作为跟随起点。
  - 变快的原因：旧路径每个行事件后要同步落盘写入位置（`applied.json`）、就绪事件先进落盘队列；新路径行与游标同一个 DuckDB 事务、完成标记直接发布，没有 JetStream 往返。导入场景“标记后到就绪”从 166ms 降到 59ms。
  - 与生产的差别（新增）：Primary 与 View 之间没有 RPC，回读整行是进程内调用；生产多一次回环 RPC（每期一次按时间范围的读取，501 行约 100KB）。也没有测到几十个长轮询连接在 tRPC 连接池上的占用。

## 7. 已确认的决定（2026-11-12）

1. **Storage 维护命令**：同意删除。`reset-view-consumers`、`purge-dataset-events`、周期账本盘点随旧机制一起删除，`repair-view` 只保留“重建指定 View”。出问题时重建 View 或清库重装。依赖它们的 `moox-cli system reset` 改为“停 Storage → 删 Pebble 和 View 索引目录 → 启动”。
2. **变更日志保留期**：沿用 7 天。View 的游标按“已扫描到的位置”推进，空闲数据集不会因长假断档；只有 View 停机超过 7 天才要整体重建。
3. **mooxsys 空间**：Storage 里不再登记，只在代码里留常量。逐处核实后的删除与保留清单见第 5 节。

审查后新冒出的取舍，按以下默认处理（理由见第 8 节），用户如不同意再改：

4. 建索引期间的周期完成不补发就绪事件，保持现有约定。
5. EventBus 故障期间 View 停在完成标记上、不再往后应用行，接受（和现在相同）。
6. Archive 按节点限并发改成全局并发上限，数值沿用。
7. 完成事件对所有数据集都带序列全集，推迟到批 3。

8. **记录型 View 断档重建后为空**：用户已接受（2026-11-12）。Bleve 建索引不读存量，断档重建后记录索引是空的；有了新的游标语义，只有 View 进程停机超过 7 天才会发生。不为它新增按数据集扫描记录的读取。

目前没有待确认的问题，可以开始编码。

## 8. 审查意见的处理

审查结论是“现稿不能直接编码”。必须修改项全部采纳；建议修改项除注明的以外也已采纳。

| 编号 | 问题 | 处理 |
| --- | --- | --- |
| M1 | 只在写行时推进游标，空闲数据集会在长假后断档；全局读取循环会被单个出问题的 View 堵住 | 游标改为“已扫描到的位置”，定时落盘；改成每个 View 一个跟随协程，删掉“`dataset_id` 可为空”和分发器（3.3） |
| M2 | 账本判定的完成标记有第二个写入点；日志条目内容不够组装就绪事件 | 两个写入点收成一个函数，条目内嵌整条标记消息（3.3、T4、T5） |
| M3 | 原 T10 写错了位置，单序列数据集填序列全集会让因子上报失败 | 整体移到批 3（1.2） |
| M4 | `c_subject_tags_json` 不是冗余列；`collector_task_id` 的归属写错；改名牵动的触发器漏了 | 保留该列；`collector_task_id` 不提升；改名清单补全（2.6、3.5） |
| M5 | 提交标记键里带时间桶会让查重点不中，过期也会让重放盖掉新结果 | 固定 7 天按写入日分桶，查重读 8 个日桶（3.4） |
| M6 | 回读区间的开闭和精度对不上，会漏行 | 结束时间加一个频率步长，日志时间改纳秒（3.3） |
| M7 | 新的建索引方式会补发建索引期间的就绪事件 | 区分开始建与建成两个头部序号，其间的完成标记只推进游标、不发布（3.3、T6） |
| M8 | 同步点的替代方案和现状不符 | 无等待方的同步点和字段直接删；`WaitViewApplied` 由服务端自取头部，写入响应不带序号（3.2、T7） |
| M9 | 合并进程与删激活的先后反了；共用文件的步骤不能并行 | 合并进程与删激活放进同一步；Monitor 一步提前；步骤改为串行（第 4 节） |
| M10 | 漏掉大量调用方 | 补进 2.5 表和 T3、T7 |
| M11 | “View 列等于数据集列”有反例；EventBus 去重只有 2 分钟 | 写进 2.6 和第 6 节 |
| 建议 1 | 新旧双路径开关、写入响应带序号、元数据缓存去深拷贝属于过度设计或超出范围 | 前两项删掉，改为 T0 先测基线；缓存移出本批 |
| 建议 2 | 发布就绪事件后不必单独开事务写游标 | 采纳 |
| 建议 3 | 删掉墓碑后删除与写入可能并发留下孤儿行 | 采纳，见 3.4 |
| 建议 4 | 记录型 View 重建后为空 | 用户已接受，列为已知差别（第 7 节第 8 条） |
| 建议 5 | 回读前先按 `max_age` 丢掉过期范围；压测加宽行与导入、补算 | 采纳 |
| 建议 6 | 需要 View 落后的监控 | 采纳，见 3.3、T6 |
| 建议 7 | 合并后 primary 不能因 EventBus 不可用而退出 | 采纳，见 3.1、T1 |
| 建议 8 | 因子机的旧游标是三段格式 | 全新部署清空因子机本地库，T11 写进部署说明 |
| 建议 9 | 目录、前端、构建与契约脚本不要攒到最后 | 采纳，每步顺带改 |
| 建议 10 | 部署前要清空 JetStream 数据 | 采纳，见 T11 |
| 建议 11 | 删 `maintenance.go` 里的英文子串死代码；验证要覆盖 Collector、Factor 的错误分类 | 采纳，见 3.6、T10 |
| 建议 12 | schema 版本号要升 | 采纳，见 3.5 |
