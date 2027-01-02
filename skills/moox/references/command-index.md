# moox-cli 命令清单

> 本文件由 `moox-cli` 命令树自动生成，请勿手工修改。改动命令或说明后在 `modules/cli` 目录运行 `MOOX_UPDATE_COMMAND_INDEX=1 go test ./internal/command -run TestSkillCommandIndexMatchesCommandTree` 更新。

`moox-cli` 的全部命令，按一级命令分组；每个命令的参数用 `./bin/moox-cli <命令> --help` 查看（帮助里写明对应的接口与默认值）。
说明里写“默认只预览，--yes 才执行”的是破坏性命令：不带 `--yes` 只输出将要发出的请求，把预览给用户确认后再加 `--yes`。
用法速查与场景见 [`modules.md`](modules.md)，管理台页面到命令的对照见 [`api-recipes.md`](api-recipes.md)。

## archive：数据归档：任务、运行与分区（调用 ArchiveMgr）

| 命令 | 说明 |
| --- | --- |
| `archive overview` | worker、正在执行的运行与告警总览 |
| `archive partitions download` | 经归档 worker 数据端口流式下载分区文件并校验 SHA-256（本地已存在时默认预览，--yes 才覆盖） |
| `archive partitions get` | 查看分区详情（状态、文件、sha256、预览） |
| `archive partitions list` | 列出分区 |
| `archive recent` | 经归档 worker 数据端口查看暂存库中指定标的最近若干行 |
| `archive runs cancel` | 取消排队中或运行中的运行 |
| `archive runs get` | 查看一次运行（含无法补齐的区间） |
| `archive runs list` | 列出归档运行记录（manual、range、import） |
| `archive tasks backfill` | 补拉指定数据时间区间 |
| `archive tasks clear-unrecoverable` | 清除任务累积的无法补齐区间（--start 与 --end 都留空清空全部，都填写则删掉整段落在 [start, end) 里的区间；默认只预览，--yes 才执行） |
| `archive tasks create` | 创建归档任务（之后由 worker 每分钟按 Storage 变更日志本地跟随；首次运行从回补起点整段读到现在） |
| `archive tasks delete` | 删除没有分区的任务（默认只预览，--yes 才执行） |
| `archive tasks list` | 列出归档任务（--space-id 为空表示全部空间） |
| `archive tasks prepare` | 查看数据集的频率、保留期、最早回补起点与建议的目录名 |
| `archive tasks run` | 整段重读线上保留期内的全部数据（之后每分钟的跟随分段读完，数据量大时要几个小时） |
| `archive tasks update` | 启停归档任务（停用时默认只预览，--yes 才执行） |
| `archive worker check-config` | 在归档机上离线校验 archive-worker 配置文件（只读） |
| `archive worker check-objectstore` | 在归档机上执行对象存储 S3 冒烟自检或核对指定对象的 SHA-256（无损，不输出凭据） |
| `archive worker probe` | 以归档 worker 身份探针式试读几页 Storage 数据并打印每页耗时（只读） |

## collector：采集：任务、运行状态、补采与合成、标的、采集方式、云函数与代码包

| 命令 | 说明 |
| --- | --- |
| `collector data-type list` | 列出采集数据类型及其频率与输出字段 |
| `collector delist register` | 手工登记标的下架，补漏报或演练（会发布“标的即将下架”事件，Trade 随即禁止买入，到 T−24h 自动卖出策略持有的仓位；默认只预览，--yes 前向用户确认标的和下架时间；演练用 --paper-only） |
| `collector fetch-plan pause` | 暂停空间的采集：停用全部 SCF 定时器，并停止采集计划对账与补采（默认只预览，--yes 才执行） |
| `collector fetch-plan reregister` | Storage 数据被清空后，让采集计划重新登记序列快照并重置补采状态（默认只预览，--yes 才执行） |
| `collector fetch-plan resume` | 恢复空间的采集：重新启用 SCF 定时器并继续采集计划对账与补采 |
| `collector fetch-plan show` | 查看空间的采集计划：函数分配与变更进度 |
| `collector fetch-plan trigger` | 立即触发空间的采集计划对账（不必等待下一轮定时对账） |
| `collector function attach-vpc` | 为腾讯云函数绑定 VPC 子网（直调腾讯云 SCF；默认只预览，--yes 才绑定） |
| `collector function delete` | 按名字或前缀删除空间的云函数（计划里的函数删掉后下一轮对账会重建；默认只预览，--yes 才执行） |
| `collector function inspect` | 检查腾讯云函数网络配置（直调腾讯云 SCF） |
| `collector function invoke` | 直接调用腾讯云函数（直调腾讯云 SCF） |
| `collector function list` | 列出空间的采集函数与补采函数：计划里应有的内容、云上读回的状态，计划外的函数单列（--drift 只看不一致的） |
| `collector function package` | 构建数据采集器 SCF zip 包 |
| `collector function probe-egress` | 调用已生效计划里的各采集函数，取它们此刻的公网出口 IP |
| `collector function upload` | 构建（或使用现成的）SCF 代码包并只上传，不创建函数 |
| `collector history-seed list` | 列出首次接入的历史补齐记录（--space-id 为空表示全部空间） |
| `collector history-seed skip` | 不等历史补齐了，立即放行下游：取消剩余分块，状态记为已手动放行，已经补进去的数据保留（默认只预览，--yes 才执行） |
| `collector ingest-mode get` | 查看各 K 线任务的采集方式、交接中的生效周期与 collector-stream 实例状态 |
| `collector ingest-mode set` | 切换采集方式（按生效周期交接；不带 --dataset-id 表示空间全部 K 线任务；默认只预览，--yes 才执行） |
| `collector kline absences-clear` | 清掉数据集已确认的“行情源缺失”（行情源后来补上数据时），之后的检查与补采重新判断这些 K 线 |
| `collector kline backfill` | 补采缺失的 K 线（默认补检查出的缺口，--force 强制重拉整个范围；--avoid 必填，避开正在运行的策略收线时刻） |
| `collector kline backfill-cancel` | 取消补采作业（运行中的分块等其结束） |
| `collector kline backfill-list` | 列出空间最近的 K 线补采作业 |
| `collector kline backfill-retry` | 重试已失败补采作业的失败分块 |
| `collector kline backfill-status` | 查看单个 K 线补采作业的进度与失败分块 |
| `collector kline check` | 按采集计划检查时间范围内的 K 线是否齐全，输出缺口 |
| `collector package delete` | 删除代码包（先删 COS 对象再删记录；默认只预览，--yes 才执行） |
| `collector package list` | 列出云函数代码包（按上传先后倒序，每个包名保留最新 3 个） |
| `collector resample backfill` | 提交历史合成作业：把时间范围内的目标 K 线按源数据重新合成 |
| `collector resample cancel` | 取消排队或运行中的历史合成作业（已写入的保留） |
| `collector resample jobs` | 列出空间的历史合成作业 |
| `collector resample preview` | 预览合成的源任务与目标频率是否可行 |
| `collector resample show` | 查看单个历史合成作业的进度与跳过样例 |
| `collector status` | 查看空间的采集运行状态：总体健康、各数据集的自动巡检进度与缺口、补采汇总、首次接入的历史补齐进度 |
| `collector subjects exclude` | 把标的从采集计划里临时去掉（交易所公告下架、数据异常等；默认只预览，--yes 才执行） |
| `collector subjects exclusions` | 列出空间当前生效的排除（设置人、原因、设置与到期时间） |
| `collector subjects listers` | 列出可用的标的来源（交易所列表器） |
| `collector subjects status` | 各标签最近一次标的同步的状态 |
| `collector subjects sync` | 立即同步标的标签成员（币安、OKX、东方财富等），不等整点定时任务 |
| `collector subjects unexclude` | 解除排除：标的从新的生效周期起回到采集（期间的历史需要时用补采） |
| `collector task create` | 创建 K 线采集任务或合成任务（--source-task-id） |
| `collector task delete` | 删除采集任务及其结果（默认只预览，--yes 才执行） |
| `collector task delete-result` | 删除没有任务引用的采集结果（数据集、行数据与它的查询索引；默认只预览，--yes 才执行） |
| `collector task disable` | 停用采集任务（默认只预览，--yes 才执行） |
| `collector task inventory` | 查看采集结果清单（任务拥有的结果数据集） |
| `collector task list` | 列出采集任务 |
| `collector task show` | 查看一个采集任务 |
| `collector task update` | 修改采集任务的名称、说明、启用状态或采集参数（停用或改输出字段/公告分组时默认只预览，--yes 才执行） |

## config：管理本机的 moox.toml 与 moox.secrets.toml

| 命令 | 说明 |
| --- | --- |
| `config encrypt` | 把明文保存的 moox.secrets.toml 加密保存 |
| `config get` | 读取 moox.toml 或 moox.secrets.toml 里的配置（默认自动查找，--secrets 读秘密文件，密钥类默认打码） |
| `config init` | 在本机打开一次性表单，填写部署信息，默认写入 ~/.config/moox/moox.toml 与 moox.secrets.toml |
| `config path` | 查看当前生效的 moox.toml、moox.secrets.toml、备份文件与操作员身份目录路径 |
| `config set` | 修改 moox.toml 或 moox.secrets.toml 里一个已有的单值配置（默认只预览） |
| `config unset` | 删掉 moox.toml 或 moox.secrets.toml 里若干已有的单值配置（默认只预览） |

## console：Web 管理台：用系统默认浏览器打开指定管理页面

| 命令 | 说明 |
| --- | --- |
| `console open` | 在系统默认浏览器中打开管理台指定页面（默认 home；密钥和通知渠道的增删改请在页面完成） |

## data：量化数据读写工具

| 命令 | 说明 |
| --- | --- |
| `data kline get` | 获取 K 线数据 |
| `data records search` | 检索记录型数据集（Bleve 索引）的数据 |
| `data rows count` | 按标的统计主库里时间范围内已有的时序行数（同一时间点多个序列只计一次，一次至多 2000 个标的） |
| `data rows export` | 导出 Dataset 行为 JSON |
| `data view query` | 按数据集查询时序行（读它的查询索引；管理台看采集结果、因子结果用的接口；selectors、过滤与排序写在 --data 或对应参数里） |
| `data view state` | 查看数据集查询索引（View）的状态：活动索引、代次、已建列、覆盖范围与跟随变更日志的进度 |
| `data view wait-applied` | 等数据集的查询索引跟上此刻的变更日志头部（之前的写入都已可查） |

## doctor：安装后自检与监控告警查看

| 命令 | 说明 |
| --- | --- |
| `doctor alerts` | 读取 Monitor 的告警与不健康项，供 Agent 处理 |
| `doctor bootstrap` | 安装后自检一台主机：核对本机事实并读取 Monitor 的上报、就绪与严重告警 |

## eventbus：EventBus：流、消费者、事件概览与凭据轮换

| 命令 | 说明 |
| --- | --- |
| `eventbus consumer` | 查看一个消费者的积压与投递状态 |
| `eventbus consumers` | 列出消费者 |
| `eventbus events` | 列出已注册的事件定义与主题拓扑 |
| `eventbus migrate-format` | 在流拓扑未变且事件协议向后兼容时刷新 EventBus data-format（默认只预览，--yes 才执行） |
| `eventbus overview` | EventBus 概览：连接数、流、消费者与积压 |
| `eventbus rotate` | 在控制机轮换指定 NATS 角色的 EventBus 凭据，并给出全集群下发清单（默认只预览，--yes 才执行） |
| `eventbus streams` | 列出流 |

## factor：因子定义、分类、计算任务、成员与补算（调用 FactorMgr）

| 命令 | 说明 |
| --- | --- |
| `factor category assign` | 把因子归入分类 |
| `factor category delete` | 删除因子分类（默认只预览，--yes 才执行） |
| `factor category list` | 列出因子分类 |
| `factor category upsert` | 新建或修改因子分类 |
| `factor create` | 创建因子定义（表达式写在 --spec-file 里，写法见 skill 的 factor-dsl） |
| `factor delete` | 删除因子定义（默认只预览，--yes 才执行） |
| `factor engine backfill` | 离线把因子机本地源数据从 Storage 回补到指定根数（须先停引擎；默认只预览，--yes 才执行） |
| `factor engine check-subject` | 检查标的是否在因子引擎本地数据集的标签范围内 |
| `factor engine reconcile` | 离线对账因子任务源数据并重建变更日志位点（须先停引擎；默认只预览，--yes 才执行） |
| `factor engine reset-gap-log` | 离线清空因子机缺口日志（仅清待恢复缺口；Storage 全清重来请用 reset-local-state；须先停引擎；默认只预览，--yes 才执行） |
| `factor engine reset-local-state` | 离线清空因子机全部本地时序库、变更游标、连续水位、参数缓存与缺口日志（全库清数据重来时用，须先停引擎；默认只预览，--yes 才执行） |
| `factor engine series-bounds` | 查看标的在因子引擎本地存储的最早与最新时间边界 |
| `factor engine series-fields` | 查看因子引擎视角下数据集的字段类型与缺期填充规则 |
| `factor engine tune` | 在因子机上按本机内存与任务规模估算引擎内存配置与 moox.toml 覆盖建议（只读） |
| `factor functions` | 列出表达式里可用的函数 |
| `factor import` | 按目录批量导入因子定义（目录下全部 *.yaml；任一因子已存在或编译失败时整批拒绝） |
| `factor list` | 列出因子定义 |
| `factor local check` | 离线编译检查 YAML 因子库文件，输出类型、输入列、回看期与规范文本 |
| `factor local eval` | 离线在本地 K 线 CSV 或归档 .csv.gz 目录上试算因子表达式并输出 CSV |
| `factor local functions` | 离线列出因子表达式支持的全部函数（与引擎同源） |
| `factor local inspect` | 离线执行数据 6 Tips 体检（覆盖率、起止范围、真实更新频率、零值与分位数分布） |
| `factor local report` | 离线生成单因子或批量多因子信号评估报告（IC/RankIC、分层单调性、多空、衰减与分组中性化） |
| `factor local stress` | 离线执行因子六维鲁棒性压力测试（去量级、Delay+1、参数邻域、流动性收缩、分组中性化与 Deflated Sharpe） |
| `factor member add` | 给计算任务加因子成员（固定参数用 --param 名=数值；传 --status enabled 可一步加入并启用） |
| `factor member disable` | 停用因子成员（默认只预览，--yes 才执行） |
| `factor member enable` | 启用因子成员 |
| `factor member remove` | 移除计算任务的因子成员（默认只预览，--yes 才执行） |
| `factor preview` | 在真实数据上试算因子表达式（不落库） |
| `factor purge-dataset` | 删除没有因子任务引用的孤立因子结果数据集（行与元数据，不可恢复；默认只预览，--yes 才执行） |
| `factor recalc cancel` | 取消补算作业 |
| `factor recalc list` | 列出补算作业 |
| `factor recalc show` | 查看一个补算作业 |
| `factor recalc submit` | 提交历史补算（时间左闭右开；不给 --job-id 时自动生成；--avoid 必填，避开正在运行的策略收线时刻） |
| `factor show` | 查看一个因子定义（含各空间计算任务对它的引用） |
| `factor status` | 因子运行状态（各任务的预热、排队、暂停与计算前检查；单个任务的检查看 factor task status） |
| `factor task apply` | 按因子任务文件新建因子定义、任务与成员（只建不改；线上已有且内容不同时逐项列出差异，一项都不写） |
| `factor task create` | 创建计算任务（源数据集 + 频率 → 结果数据集）；批量配置优先写成因子任务文件后用 factor task apply |
| `factor task delete` | 删除计算任务（先 factor task disable 停用任务，再逐个 factor member disable、factor member remove 移除全部成员才能删；已关联策略实例的不能删，随实例删除；--purge 连结果一起删，不可恢复；默认只预览，--yes 才执行） |
| `factor task disable` | 停用计算任务（默认只预览，--yes 才执行） |
| `factor task enable` | 启用计算任务 |
| `factor task list` | 列出因子计算任务 |
| `factor task params` | 查看计算任务各成员当前的参数 |
| `factor task show` | 查看一个计算任务 |
| `factor task status` | 查看因子任务能不能计算：引擎计算前的逐项检查（窗口载入、数据覆盖、变更同步、回看数量、自定义算子模块） |
| `factor update` | 修改因子定义（被启用成员引用的定义不能改） |
| `factor validate` | 线上校验因子表达式（不落库） |

## gateway：直接调用内部服务（没有专用命令的管理接口）

| 命令 | 说明 |
| --- | --- |
| `gateway call` | 调用内部服务方法（JSON） |
| `gateway methods` | 列出 gateway call 可调用的内部服务与方法（只读，不连网） |

## host：主机：登记查询、远程执行、文件传输、诊断与重启

| 命令 | 说明 |
| --- | --- |
| `host agent run-once` | 让主机代理立即采集并上报一次 |
| `host agent status` | 主机代理的采集与上报状态 |
| `host catalog` | 服务目录：组件、端口与服务 |
| `host deployments` | 列出组件部署 |
| `host diagnostics` | 检查远端主机磁盘和服务进程 |
| `host exec` | 经 SSH 在 moox.toml 登记的主机上执行一条命令 |
| `host gateway check-config` | 校验指定主机上的 host-gateway 配置文件与身份证书密钥 |
| `host gateway health` | 在指定主机本机检查 host-gateway 的 /readyz 就绪状态 |
| `host gateway routes` | 查看指定主机本地磁盘保存的网关路由快照（与 Admin 视角的 host routes 交叉核对） |
| `host get` | 把主机上的文件下载到本地（本地已存在时需要 --yes 覆盖） |
| `host keys delete` | 删除控制机登记的指定外部身份签名公钥（默认只预览，--yes 才执行） |
| `host keys list` | 列出控制机已登记的全部主机与外部身份签名公钥 |
| `host list` | 列出 Admin 登记的主机（moox.toml 里的候选主机用 setup hosts） |
| `host put` | 把本地文件上传到主机（远端已存在时默认只预览，--yes 才覆盖） |
| `host reboot` | 重启无响应的腾讯云主机（默认只预览，--yes 才重启） |
| `host routes` | 查看一台主机的网关路由 |

## import：导入历史时序数据（写 Storage、因子机本地存储与归档）

| 命令 | 说明 |
| --- | --- |
| `import` | 导入历史时序数据（写 Storage、因子机本地存储与归档） |
| `import binance-vision` | 从 Binance Vision 本地目录或官方历史站生成标准 import-pack（支持合并 5m metrics 与月度 fundingRate） |

## lifecycle：查看和控制模块的生命周期（运行、暂停、恢复追赶）

| 命令 | 说明 |
| --- | --- |
| `lifecycle catchup` | 查看恢复追赶的进度 |
| `lifecycle pause` | 暂停：不再计算新周期、不下单（默认只预览，--yes 才执行；--for 可设定自动恢复） |
| `lifecycle release` | 放行：追赶已追平的模块回到运行 |
| `lifecycle resume` | 恢复：先追赶暂停期间的周期，追平后放行 |
| `lifecycle status` | 查看生命周期状态 |

## logs：日志中心：按条件检索各组件上报的日志（调用 LogCenter，只读；日志中心不可用时用 setup logs）

| 命令 | 说明 |
| --- | --- |
| `logs facets` | 统计 component、host、level、caller、event 各自最常见的 10 个取值与条数（管理台的字段侧栏），输出 JSON |
| `logs hits` | 按时间分桶统计各级别的日志条数（约 60 个桶，管理台的柱状图），输出 JSON |
| `logs query` | 按 LogsQL 或条件查日志：默认最近 1 小时、新的在前，输出 JSON；结果里的 next_cursor 传给 --cursor 接着翻页 |
| `logs tail` | 持续输出新日志：先打印最近的 --limit 行，之后每 2 秒按游标取一次，每行一个 JSON 对象，Ctrl-C 结束 |

## metadata：存储元数据管理工具

| 命令 | 说明 |
| --- | --- |
| `metadata apply` | 导入元数据种子：缺的建上，已有的核对一致（空间、标签以管理台为准不比对），可重复运行 |
| `metadata dataset add-column` | 给数据集加列（或修改已有列；已存在时保留未给出的字段与属性） |
| `metadata dataset columns` | 列出数据集的列 |
| `metadata dataset create` | 创建或覆盖数据集（保留期不在这里设：由 Storage 的保留策略文件按空间与频率决定） |
| `metadata dataset delete` | 删除数据集（服务端先删元数据再删行，查询索引由 storage-view 下一轮维护删掉；默认只预览，--yes 才执行；删除采集结果用 collector task delete-result） |
| `metadata dataset list` | 列出数据集 |
| `metadata dataset show` | 查看数据集 |
| `metadata dataset subjects` | 列出数据集里有数据的标的 |
| `metadata dataset update` | 修改数据集的名称、说明、状态与维护先后（数据来源、类型、频率创建后不可变；停用即摘掉它的查询索引，索引文件保留，停用时默认只预览，--yes 才执行） |
| `metadata source create` | 创建或覆盖数据来源 |
| `metadata source delete` | 删除数据来源（默认只预览，--yes 才执行） |
| `metadata source list` | 列出数据来源 |
| `metadata source show` | 查看数据来源 |
| `metadata source update` | 修改数据来源 |
| `metadata spaces` | 列出 metadata seed 可导入的业务空间 |
| `metadata subject list` | 列出标的 |
| `metadata subject resolve` | 把标签展开成标的 |
| `metadata subject show` | 查看标的 |
| `metadata subject upsert` | 新建或修改标的（已存在时保留未给出的字段与属性） |
| `metadata tag clone` | 由已有标签的前 N 个启用成员创建一个手动标签（用于 canary 等小规模验证） |
| `metadata tag delete` | 删除标签（被数据集引用时会被拒绝；默认只预览，--yes 才执行） |
| `metadata tag list` | 列出标签 |
| `metadata tag list-members` | 列出标签成员 |
| `metadata tag member-status` | 启用或停用标签成员（--status active\|inactive） |
| `metadata tag members` | 给手动标签增删成员（用于验证标的变更对采集计划的影响） |
| `metadata tag show` | 查看标签 |
| `metadata tag upsert` | 新建或修改标签（已存在时保留未给出的字段与属性） |

## monitor：Monitor：健康总览、数据到达历史、主机指标与告警屏蔽

| 命令 | 说明 |
| --- | --- |
| `monitor arrival` | 数据到达历史：某天每个周期何时到达 |
| `monitor channel list` | 列出已配置的告警通知渠道（Webhook 地址已脱敏，不含签名密钥） |
| `monitor channel open` | 在系统默认浏览器中打开管理台「资源与运维 › 监控告警」配置通知渠道 |
| `monitor health` | 健康总览：各模块、数据新鲜度与待处理项（排障先看 doctor alerts） |
| `monitor host-metrics` | 主机资源指标的历史曲线 |
| `monitor hosts` | 列出各主机最近一次资源上报（每台主机一行） |
| `monitor mute` | 屏蔽告警推送一段时间（到期自动恢复，最长 24 小时） |
| `monitor mute-status` | 查看告警屏蔽状态 |
| `monitor unmute` | 提前结束告警屏蔽，并补发一条汇总 |

## secret：密钥：只列清单与打码后的信息；新建、修改请用户在管理台“系统设置 › 密钥管理”填写

| 命令 | 说明 |
| --- | --- |
| `secret list` | 列出密钥（只含打码后的信息） |
| `secret open` | 在系统默认浏览器中打开管理台「系统设置 › 密钥管理」页面（新建、修改、启停、删除密钥） |
| `secret show` | 查看一个密钥的元信息（值已打码） |

## setup：部署与初始化：主机、组件部署、防火墙、发布与初始数据

| 命令 | 说明 |
| --- | --- |
| `setup backup` | 把全部密钥与告警渠道加密备份到 moox.toml 同目录的 moox.backup |
| `setup deploy` | 把一台主机部署成 moox.toml 描述的样子：放二进制、渲染配置、按顺序重启有变化的组件，等它们就绪 |
| `setup firewall` | 初始化所有目标主机的腾讯云防火墙端口（默认只预览，--yes 才执行） |
| `setup hosts` | 列出可选的部署主机（不输出密码） |
| `setup init` | 导入默认空间、元数据与内置采集任务，写入默认云账号密钥（只建不改）并检查告警渠道 |
| `setup install` | 统一部署入口：新安装、续装、保留数据更新与全部覆盖重装（默认只预检） |
| `setup logs` | 只读查看组件在主机上的日志：先看文件日志（logs/<组件>/），没有再看 journald 里这个服务的输出 |
| `setup operator` | 准备这台电脑的操作身份：生成 moox-cli 的签名私钥；--register 把公钥登记到已经装好的控制机 |
| `setup package-components` | 按服务目录把编译好的 Linux 二进制打成每个组件一个包（发布脚本用） |
| `setup restart` | 重启一个组件（systemctl --user restart；已被停用的组件会被拉起但不恢复开机自启，要恢复用 start-component）（默认只预览） |
| `setup restore` | 从本机 moox.backup 独立恢复密钥与告警渠道（默认只预览，--yes 才执行） |
| `setup set-password` | 交互式修改 Web 管理台管理员密码，并同步加密更新本机 moox.secrets.toml |
| `setup start-component` | 恢复一个被停掉的组件并开机自启（systemctl --user enable --now）（默认只预览） |
| `setup start-space` | 启动一个空间：启用采集任务，导入默认因子任务，创建默认示例策略；部署了 Trade 时 crypto、A 股、港股、美股的示例挂默认模拟组合并直接按目标下单 |
| `setup status` | 只读查看各主机的部署状态：version.json 里的版本，以及每个组件的用户服务是否在运行 |
| `setup stop` | 临时停掉一个组件并不再开机自启（systemctl --user disable --now）；不改登记，下次部署按 moox.toml 的声明重新拉起，长期停用写进 [deployments_disabled]（默认只预览） |
| `setup trust-browser` | 检查并安装管理台浏览器证书信任 |
| `setup trust-host` | 确认并记录 SSH 主机指纹 |
| `setup validate` | 校验两份配置和连接，检测每台主机上各组件是否已部署，给出可选的部署方式（modes）和接下来要运行的命令（next_steps） |
| `setup verify` | 验收一个空间：K 线入库、因子前进、策略在运行才算通过，只读 |
| `setup wipe` | 卸载：自动备份密钥与告警渠道后，彻底清空 moox.toml 所列主机上的 MooX 部署（默认只预览，不可恢复） |

## snapshot：研究快照：不可变多频率 Parquet 快照导出与完整性校验

| 命令 | 说明 |
| --- | --- |
| `snapshot decrypt` | 在交互式终端输入口令，流式解密加密封存快照目录至指定空目录并完成完整性自检 |
| `snapshot export` | 将本地归档或远端归档分区流式导出为不可变多频率 Parquet 研究快照（支持 --seal-from 物理封存切分） |
| `snapshot verify` | 校验快照目录的 manifest.json、逐文件 SHA-256 与 Parquet 行数（纯本地只读，支持加密封存目录） |

## space：空间：一组相互隔离的业务数据（只登记在 Storage）

| 命令 | 说明 |
| --- | --- |
| `space create` | 新建空间（建好即可建数据来源、数据集等元数据，见 metadata apply） |
| `space delete` | 删除空间：会清空该空间全部数据（数据集、查询索引与全部行情、因子数据），不能恢复；采集任务、交易、策略里按该空间存的记录不跟着删（默认只预览，--yes 才执行） |
| `space list` | 列出空间 |
| `space show` | 查看一个空间 |
| `space update` | 修改空间（停用后 Collector 不再采它；停用时默认只预览，--yes 才执行） |

## storage：存储维护：查询索引修复、元数据迁移与标签历史

| 命令 | 说明 |
| --- | --- |
| `storage derive-tag-history` | 按外部上市/下架清单 CSV 派生标签历史事件（默认只预览，--yes 才执行） |
| `storage export-tag-history` | 按确定顺序导出标签成员历史事件（JSONL） |
| `storage import-tag-history` | 幂等导入标签成员历史事件（JSONL，默认只预览，--yes 才执行） |
| `storage migrate-metadata` | 对已有元数据库执行增量 schema 迁移与标签历史基线补写（默认只预览，--yes 才执行） |
| `storage repair-view` | 重建指定数据集的查询索引（默认只预览，--yes 才执行） |

## strategy：策略定义、实例、结果、历史回放与展示设置（调用 StrategyMgr）

| 命令 | 说明 |
| --- | --- |
| `strategy create` | 创建策略定义（DSL 写在 --dsl-file 里，写法见 skill 的 strategy-dsl） |
| `strategy delete` | 删除策略定义（默认只预览，--yes 才执行） |
| `strategy display get` | 查看实例的展示设置 |
| `strategy display set` | 设置实例要隐藏的分类、成员与列 |
| `strategy instance confirm` | 确认试运行中的实例转为实盘：下一期起按目标下单（先用 trade shadow list 看影子目标；策略池预热没完成时被拒；默认只预览，--yes 才执行） |
| `strategy instance create` | 创建策略实例（默认停用，确认无误再 enable；带 --enable 创建即启用时默认只预览，--yes 才执行） |
| `strategy instance delete` | 删除已停用的策略实例，连同绑定到它的因子任务和结果数据集（默认只预览，--yes 才执行） |
| `strategy instance disable` | 停用策略实例；对已停用的实例再执行一次会重新通知 Trade 关闭最近一次挂账户的会话（默认只预览，--yes 才执行） |
| `strategy instance enable` | 启用策略实例（挂了账户的实例启用后先试运行：目标只记为影子目标、不下单，确认实盘后才下单；默认只预览，--yes 才执行） |
| `strategy instance list` | 列出一个空间的策略实例 |
| `strategy instance show` | 查看一个策略实例 |
| `strategy instance update` | 修改停用中的策略实例绑定的策略定义与账户（保留未给出的绑定，防止误摘实盘账户；因子任务创建时写定，不能改；默认只预览，--yes 才执行） |
| `strategy list` | 列出策略定义 |
| `strategy migrate-db` | 对已有策略 SQLite 库执行增量 schema 迁移并刷新 data-format（默认只预览，--yes 才执行） |
| `strategy replay bars` | 查看回放逐期明细 |
| `strategy replay cancel` | 取消回放 |
| `strategy replay compare` | 对多条回放按共同区间日频对齐对比、计算全样本/下跌日相关矩阵与策略池边际贡献 |
| `strategy replay events` | 查看回放单标的仓位状态变化与清算事件 |
| `strategy replay list` | 列出策略历史回放 |
| `strategy replay pin` | 固定回放基准（不受保留期与条数上限清理） |
| `strategy replay show` | 查看一次回放 |
| `strategy replay split` | 按切分时刻重算已有回放曲线的样本内（IS）与样本外（OOS）绩效对比 |
| `strategy replay start` | 开始一次策略历史回放（支持现货、永续与混合市场） |
| `strategy replay unpin` | 取消固定回放基准 |
| `strategy result list` | 列出实例每期的结果 |
| `strategy result show` | 查看一期结果 |
| `strategy show` | 查看一个策略定义 |
| `strategy target list` | 查看实例当前的目标权重 |
| `strategy update` | 修改策略定义（引用它的实例要先停用） |
| `strategy validate` | 试算策略 DSL（不落库） |

## system：系统级暂停与恢复（按依赖顺序逐个模块，恢复先追赶补采、全部追平后统一放行）

| 命令 | 说明 |
| --- | --- |
| `system pause` | 系统暂停：下游到上游逐个暂停（默认只预览，--yes 才执行） |
| `system resume` | 系统恢复：先追赶补采，全部追平后统一放行 |
| `system status` | 查看各模块的阶段与恢复追赶进度 |

## trade：交易：账户、组合、订单、成交、持仓、权益、收益拆解、操作记录、下架名单；写操作默认只预览，--yes 才执行

| 命令 | 说明 |
| --- | --- |
| `trade account create` | 新建实盘或测试网交易账户（默认只预览，--yes 才执行） |
| `trade account flatten` | 平掉交易账户的全部持仓（默认只预览，--yes 才执行） |
| `trade account leverage` | 设置杠杆（默认只预览，--yes 才执行） |
| `trade account list` | 列出交易账户 |
| `trade account reinspect` | 重新检测交易账户的类型与权限（检测出问题时可能连带暂停所在组合；默认只预览，--yes 才执行） |
| `trade account show` | 查看交易账户 |
| `trade account sync` | 立即同步交易账户的余额与持仓 |
| `trade account update` | 修改交易账户：只改给出的字段（默认只预览，--yes 才执行） |
| `trade action` | 查看一次操作的执行结果 |
| `trade actions` | 列出组合的人工操作记录（人工单、撤单、清仓、减仓、下架清仓） |
| `trade asset-detail` | 查询加密货币单标的近 N 天 1 小时公开 K 线、持仓成本线与成交打点 |
| `trade bills` | 查询交易账户的资金流水（手续费、资金费、已实现盈亏、划转） |
| `trade blocked list` | 列出下架名单（全局，名单里的标的只减不增） |
| `trade blocked unblock` | 解除下架禁止并取消进行中的下架处理（解除后策略会恢复买入，实盘前须用户明确同意；默认只预览，--yes 才执行） |
| `trade capabilities` | 查看交易账户的执行能力 |
| `trade cashflow create` | 手工补录一笔组合现金流（正数转入、负数转出；默认只预览，--yes 才执行） |
| `trade cashflow list` | 列出组合或标签的现金流记录 |
| `trade cashflow update` | 确认、忽略或修改现金流备注（默认只预览，--yes 才执行） |
| `trade delist list` | 列出下架记录（全局，按创建时间倒序）：状态、已规划轮次、各轮各组合的清仓动作 |
| `trade digest delete` | 删除资产日报计划（默认只预览，--yes 才执行） |
| `trade digest list` | 列出当前空间的资产日报计划 |
| `trade digest trigger` | 立即试发一条资产日报（不修改当日定时发送标记；默认只预览，--yes 才执行） |
| `trade digest upsert` | 新建或整条覆盖更新资产日报计划（需显式指定 --enabled 与 --redact-amount；默认只预览，--yes 才执行） |
| `trade exposure` | 查询某环境或标签下跨组合的净敞口与集中度占比 |
| `trade fills` | 列出成交 |
| `trade holders` | 列出策略持有某个标的的执行账户（跨空间，全局；零头和模拟盘有标记） |
| `trade inspect-credential` | 检测一把交易所密钥的账户类型和权限（只读，不落库，不下单） |
| `trade instruments` | 列出交易账户可下单的标的 |
| `trade logical add-member` | 把交易账户加进组合，或修改已有成员：每次整条覆盖，--enabled 与 --priority 都要给（默认只预览，--yes 才执行） |
| `trade logical create` | 新建逻辑账户（默认只预览，--yes 才执行） |
| `trade logical flatten` | 清仓整个组合（默认只预览，--yes 才执行） |
| `trade logical fund-settings` | 修改组合的资金设置：只改给出的字段，其余保持（默认只预览，--yes 才执行） |
| `trade logical list` | 列出逻辑账户 |
| `trade logical order-settings` | 修改组合的下单设置：只改给出的字段，其余保持（默认只预览，--yes 才执行） |
| `trade logical pause` | 暂停组合的自动执行（默认只预览，--yes 才执行） |
| `trade logical remove-member` | 把交易账户移出组合（默认只预览，--yes 才执行） |
| `trade logical resume` | 恢复组合的自动执行（默认只预览，--yes 才执行） |
| `trade logical show` | 查看逻辑账户 |
| `trade logical target` | 查看逻辑账户当前的目标 |
| `trade logical update` | 修改逻辑账户名称（默认只预览，--yes 才执行） |
| `trade order cancel` | 撤单（默认只预览，--yes 才执行） |
| `trade order list` | 列出订单 |
| `trade order show` | 查看订单 |
| `trade order submit` | 人工下单（默认只预览，--yes 才执行；超时后先用 trade actions 或 trade order list 查是否已下，重试要用 --data 带上原 action_id 和 client_order_id） |
| `trade pairs` | 列出组合的配对：两条腿的持仓与比例、状态，和建仓以来的资金费、价差、手续费（含最近 7 天退出的） |
| `trade paper close` | 关闭模拟账户（需先移出组合，仅限模拟盘账户，不可逆；默认只预览，--yes 才执行） |
| `trade paper create` | 新建模拟账户（与实盘建户一致，需另行加入组合；默认只预览，--yes 才执行） |
| `trade perf` | 查询组合、标签或某个环境全部组合的单位净值曲线、多周期收益、回撤与绩效指标 |
| `trade pnl` | 收益拆解：手续费、已实现盈亏、策略下单的滑点与挂单占比，和资金费（交易所流水，时间范围最长 90 天，取不全时标明截断） |
| `trade pnl-leaders` | 查询加密货币持仓过去 X 小时估算盈亏贡献榜（盈利前十与亏损前十） |
| `trade positions` | 列出持仓（统一含永续合约与现货/股票余额） |
| `trade quote` | 查看一个标的的最新报价（买一、卖一、最新价） |
| `trade risk events` | 列出风控触发记录（从新到旧） |
| `trade risk release` | 解除风控触发记录：自主下单组合解除开仓限制，只告警记录表示已知晓；策略组合恢复自动执行用 trade logical resume（默认只预览，--yes 才执行） |
| `trade risk settings set` | 修改风控设置：只改给出的规则和上限（默认只预览，--yes 才执行） |
| `trade risk settings show` | 查看风控设置：不给组合时是空间默认，给组合时还有单独设置与最终生效值 |
| `trade risk status` | 查看各组合的当前风险、上限、是否限制开仓与清仓进度 |
| `trade risk total events` | 列出本空间全部组合的风控触发记录（从新到旧） |
| `trade risk total release` | 解除本空间全部组合指定结算币分桶的风控记录，之后用 trade logical resume 分别恢复策略组合（默认只预览，--yes 才执行） |
| `trade risk total settings set` | 修改本空间一个环境指定结算币分桶全部组合的风控设置：只改给出的规则（默认只预览，--yes 才执行） |
| `trade risk total settings show` | 查看本空间一个环境指定结算币分桶全部组合的风控设置 |
| `trade risk total status` | 查看本空间全部组合（按环境与结算币分桶合计）的当日亏损、上限与未解除记录 |
| `trade shadow list` | 列出试运行中的策略实例最近的影子目标（权重、换算出的数量，从新到旧） |
| `trade tag create` | 新建组合标签（默认只预览，--yes 才执行） |
| `trade tag delete` | 删除组合标签（默认只预览，--yes 才执行） |
| `trade tag list` | 列出当前空间的组合标签及成员列表 |
| `trade tag set-members` | 整体设置标签的成员组合（同环境且同结算币；默认只预览，--yes 才执行） |
| `trade tag update` | 更新组合标签信息（默认只预览，--yes 才执行） |
| `trade transfer resolve` | 人工结束超时未对账的钱包划转记录（须先由用户到交易所核对是否到账；默认只预览，--yes 才执行） |

## udf：自定义算子（wasm UDF）：new → build → publish → preview → activate

| 命令 | 说明 |
| --- | --- |
| `udf activate` | 切换启用版本（默认只看影响清单与前提，--yes 才切换） |
| `udf build` | 本地检查、测试并打包 |
| `udf list` | 列出自定义算子 |
| `udf new` | 生成 UDF 骨架 |
| `udf preview` | 用未启用的版本在真实数据上试算 |
| `udf publish` | 上传并复核，存为不可变版本（未启用） |
| `udf show` | 查看一个自定义算子的版本、引用与引擎模块状态 |
