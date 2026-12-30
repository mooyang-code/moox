# 全新部署（清空生产后按默认配置重装）

适用：用户明确说“全新部署 / 清空重装 / 数据全部可以删、配置重建”，并要求用仓库默认配置初始化。
这是破坏性运维：**必须先得到用户的明确确认**，并复述要清空的主机和数据。升级已安装的环境不走这里，见 [`source-deploy.md`](source-deploy.md)。
本文是维护者在源码仓库里重装自己生产环境的记录（四台主机、从源码构建）；外部用户第一次安装按 [`install.md`](install.md)，用发布产物，不需要构建。

整体顺序：核对前提 → 备份 → 构建二进制 → 清空 → 安装（一条 `setup install`）→ 验收。
耗时的命令都放后台运行，用日志文件加 Monitor 盯结果。

## 0. 前提与约定

- 两份配置：明文的 `moox.toml`（主机、部署、部署参数）和同目录加密的 `moox.secrets.toml`（管理员、腾讯云密钥与可选的初始告警渠道）。交易所密钥不在秘密文件里，安装完成后在管理台录入；告警渠道以管理台为准（秘密文件里的初始渠道只在 Monitor 一条都没有时写入）。清空重装时两者都通过本机 `moox.backup` 自动备份与恢复。可以放在任意目录，命令用 `--file <moox.toml 路径>` 指过去。
  Agent 不直接读秘密文件、不打印密钥，要看用 `moox-cli config get`（默认打码）。改之前先备份两份文件。
- 代码在独立 worktree 时，用 worktree 里构建的 CLI，并用 `--source-dir <worktree>` 指向源码：配置模板、systemd 单元模板、元数据种子（`config/setup`）、云函数代码包（`modules/collector`）、默认因子任务和默认策略都从这里取，不看运行命令时的当前目录。
  `setup install` 把同一个目录传给它里面的每一步；单独跑 `setup deploy`、`setup init`、`setup start-space` 时各自带上同一个 `--source-dir`，否则按当前目录取（在主仓库根运行就会把主仓库那个分支的云函数代码传上去）。种子不在 `<源码目录>/config/setup` 时才写 `--config-dir`。
  产物包（没有源码）安装也是这个参数：指到解压后的产物包目录，云函数程序按清单下载预编译的，不在本机编译。
- 跑 CLI 前 `env -u HTTP_PROXY -u HTTPS_PROXY`（本机代理会挡住到主机的直连）。
- 本机就是编译机：所有二进制都在本机构建（纯 Go 交叉编译，Storage 与前端进本机 Docker），不登录任何主机去编译。
- 每台主机一个部署根（默认 `/data/moox`），组件是 systemd 用户服务 `moox-<组件>`。布局见仓库 `docs/部署与运维.md`。
- 每台主机的部署用户都要开 linger（`sudo loginctl enable-linger <用户>`，要用户自己执行）；`setup validate` 的 `manual_steps` 会列出没开的主机。

## 1. 清空前核对

1. Trade 只有纸面账户：`moox-cli trade account list --space-id <空间>`、`trade order list --space-id <空间> --only-open`（每个空间各查一次）看有没有实盘账户、持仓和未完成订单；有就停下来问用户。
2. 四台主机（control、storage、trading、factor）`setup validate` 都通过；控制机磁盘小，先确认有余量（部署盘可用空间不足 2 GB 时 `setup validate` 的 `warnings` 会提醒）。
3. 记下要保留的东西：因子机 `/data/moox/import`（历史导入包，重新下载很贵，清空前挪到 `~/moox-import-keep`）。其余数据按用户说法全部删除。
4. 全部密钥与告警渠道会在 `setup wipe` / `setup install --wipe` 清空前自动加密备份到同目录的 `moox.backup`（交易账户与组合账户不纳入备份），并在重装控制机 Admin 起来后先覆盖导入密钥（确保后续部署 `archive-worker` 等组件时能从 Admin 读到对象存储密钥）、全部组件就绪后再导入告警渠道（完整安装时本机有 `moox.backup` 就导入，不想导入先移走）；也可以提前跑一次 `moox-cli setup backup` 做手动备份（只在控制机装好时执行）。
5. 手工调过的组件配置应该已经写在 `moox.toml` 的 `[overrides]` 里（重装自动带上，`setup install` 预检会先对全部主机和组件试渲染一次，键路径写错时在清空主机之前即拒绝）；没写进去的手工改动清空后会丢，汇报时一并说明。保留期以 `[storage_retention]` 为准。

## 2. 构建二进制（清空之前做完）

构建失败发生在清空之后，生产会长时间空着，所以先把二进制都构建并验证。

```bash
WT=<worktree 绝对路径>          # 代码所在目录
# 本机 CLI（来自要发布的提交）
cd "$WT" && env -u HTTP_PROXY -u HTTPS_PROXY ./scripts/build/build.sh cli
CLI="$WT/bin/moox-cli"
# 全部组件的 Linux 二进制（纯 Go 交叉编译；Storage 与前端在本机 Docker 里，macOS 先 colima start），产物在 $WT/bin-linux
# 目标清单只有一份：scripts/build/targets.sh（storage 目标连带编出 moox-storage-cli）
cd "$WT" && source scripts/build/targets.sh && env -u HTTP_PROXY -u HTTPS_PROXY \
  bash scripts/build/build-linux-local.sh --out "$WT/bin-linux" "${MOOX_SERVER_TARGETS[@]}"
```

- 部署时缺哪个组件的哪个文件，`setup deploy` 会直接报出来（`binary_missing`）。
- **前端随 admin 现场构建**：`build.sh admin` 编译时按当前源码构建前端并内嵌；`web/dist` 缺少 `static/js` 时构建直接失败。
  想先跑前端测试和代码检查：`cd $WT && bash scripts/build/build-web-docker.sh --check`。
- 不要在模块目录里 `go build ./cmd/...`（不带 `-o` 会把二进制留在目录里，`git add -A` 会把它们提交）。
- 改动已提交并推送，CI 通过；线上二进制必须能对应到一个提交。

## 3. 清空

清空一律用 `setup wipe`，不要手工 `rm`。它逐台停用并删除全部 `moox-*` 用户服务，杀掉可执行文件在部署根里的进程，清空部署根下的内容（保留目录本身，否则要 sudo 重建），再删掉这台电脑上的操作员身份（`moox-cli` 的签名私钥、控制机根证书与它的指纹）。

因子机的 `/data/moox/import` 和本地归档文件 `/data/moox/archive` 都在部署根下，会一起清掉；预览里单独列出归档文件的大小。导入包要留下先挪走：`mkdir -p ~/moox-import-keep && mv /data/moox/import/* ~/moox-import-keep/`。

```bash
"$CLI" setup wipe --file ./moox.toml                                   # 预览：主机、条目、单元、归档的大小、digest
"$CLI" setup wipe --file ./moox.toml --yes --expect <预览里的 plan.digest>
"$CLI" setup validate --file ./moox.toml                               # deployment.route 应为 fresh
```

中途失败后再运行一次会接着清。CLI 默认不清理云函数：重装后 Collector 按函数名接管同名函数，计划外的旧函数被停掉定时器、等人工删除，见第 6 节“全新部署后的验收”第 4 步。

**清云函数的顺序**：Collector 还在运行时用 `collector function delete` 删计划内的函数，下一轮对账（几分钟内）会把它们重新建出来，清空前删等于白删。正确做法是先清空、重装，新 Collector 把旧函数列为计划外（`collector function list` 的 `unplanned`，定时器已被停用），这时再按第 6 节“全新部署后的验收”第 4 步删除，不会重建。

## 4. 安装

```bash
SRC=(--file ./moox.toml --source-dir "$WT" --binary-dir "$WT/bin-linux")
"$CLI" setup install "${SRC[@]}" --space-id crypto         # 预检
"$CLI" setup install "${SRC[@]}" --space-id crypto --yes
```

下文单独出现的 `setup deploy`、`setup install` 都要带这三个参数（`"${SRC[@]}"`，即 `--file ./moox.toml --source-dir "$WT" --binary-dir "$WT/bin-linux"`）：
源码部署没有产物包清单，缺了 `--binary-dir` 找不到二进制，缺了 `--source-dir` 会按当前目录取模板与云函数代码。表格里的步骤是 `setup install` 自己执行的，已经带上。

预检输出安装步骤（`steps`），每一步带可以单独运行的命令。带 `--yes` 后依次：

| 步 | 做什么 | 备注 |
| --- | --- | --- |
| 0 | `setup operator` | 这台电脑没有 `~/.config/moox/moox-cli.key` 就生成一把签名私钥，有就复用（重跑不换） |
| 1 | 防火墙 | 放行各主机对外的端口 |
| 2 | `setup deploy --host control --component admin,host-gateway,host-agent` | 先在控制机上执行 `moox-admin-cli bootstrap`（建库、CA、主密钥、登记这台电脑的 `moox-cli` 公钥、签发控制机的签名密钥，只建不改；全部主机与部署连同启停状态按 `moox.toml` 整份覆盖），再执行 `eventbus-credentials ensure`（EventBus 凭据只建不改）与 `user apply`（按秘密文件覆盖管理员用户名与密码，重装、更新时用的就是配置页刚填的值），然后装这三个组件；控制机的根证书同时记到这台电脑 |
| 3 | 导入本机备份里的密钥 | 本机有 `moox.backup` 就在部署其余主机前先导入密钥（`SecretMgr.ImportSecrets`，保留原密钥 ID），使部署 `archive-worker` 等组件时能读到 `[archive_object_store]` 等外部密钥；新装与重装按密钥 ID 覆盖已有的，`--keep` 续装只补缺；导入不改备份文件，中途失败重跑幂等 |
| 4 | `setup deploy --host storage` | Storage、EventBus，存储机的网关同时开外部入口（11004）；Storage 主库启动前自动初始化元数据库 |
| 5 | `setup init --stage storage` | 业务空间、默认云账号密钥（`tencent-default`）、元数据。Collector 启动时要核对内置任务的元数据，所以排在控制机其余组件之前 |
| 6 | `setup deploy --host control` | 控制机其余组件（Monitor、Collector、因子管理、归档管理、策略、日志中心 `logcenter`） |
| 7 | `setup deploy --host trading`，再 `--host factor` | 交易机（Trade、出口代理、collector-stream，网关开外部入口）；因子机（因子引擎、归档 worker）排最后 |
| 8 | 等全部组件就绪 | 各台的本机 `/readyz`，最长 5 分钟 |
| 9 | 导入本机备份里的告警渠道 | 本机有 `moox.backup` 就在完整初始化前按地址导入告警渠道（`MonitorMgr.ImportNotificationChannels`；新装与重装覆盖同地址的，续装只补还没有的地址）；无备份则跳过并提示 |
| 10 | `setup init` | 默认云账号密钥（只建不改）、告警渠道检查（Monitor 一条都没有且填了初始渠道时先写入，仍为空时提醒）、云函数代码包、登录校验、输出管理台入口地址（这些要等 Collector、Monitor 起来） |
| 11 | `setup start-space --space-id crypto` | 启动空间，导入默认因子任务与示例策略 |
| 12 | `doctor bootstrap --node <主机>` | 逐台启用主机执行安装后自检（本机探测 + Monitor 上报、就绪与严重告警，失败报错 `doctor_failed` 并中止，不进入验收） |
| 13 | `setup verify --space-id crypto` | 按空间验收真实数据；通过后在控制机部署根写出完成标记 `install-complete.json` |

- 部署了 `archive-mgr` 时，ArchiveMgr 会自动为所有已激活且有限保留期的时序数据集（含内置原始 K 线数据集与新建的因子结果数据集）补齐归档任务，不再由 `setup init` 或 `setup start-space` 代建；**手工删除的归档任务会被 ArchiveMgr 重新建出来，不想归档某个数据集应把任务停用（停用的任务不会被重建）**。
- 全新安装时数据集首次接入要补历史（crypto 两个 1m 数据集要几小时），补齐期间因子任务不计算：`setup verify` 把这些任务算通过，因子检查的说明写“补历史中，下游待生效”，不用为了验收先 `collector history-seed skip`。
- 任何一步失败先看原因和日志（`setup logs --host <主机> --component <组件> --journal`），修好后重跑同一条 `setup install`：每一步都可以重做，没有变化的组件不重启。
- 改了代码要重新构建二进制再重跑；`setup deploy` 按二进制摘要判断哪些组件有变化。
- 另一个空间装完后再启动：`$CLI setup start-space --source-dir $WT --space-id stockcn`（`setup start-space` 没有预览，不带 `--yes`）、`$CLI setup verify --space-id stockcn`。
- 交易所密钥与告警渠道：若没有从 `moox.backup` 恢复，安装完成后由用户在管理台「系统设置 › 密钥管理」（`/#/settings/secrets`）与「资源与运维 › 监控告警」（`/#/ops/monitor`）录入。Trade 装好后对非只读交易所密钥可在管理台点「测试连接」或执行：
  `$CLI trade inspect-credential --exchange binance --environment ACCOUNT_ENVIRONMENT_PRODUCTION --credential-secret-id <密钥 ID>`
  （OKX 用 `okx`，测试网用 `ACCOUNT_ENVIRONMENT_TESTNET`，密钥 ID 可经 `$CLI secret list` 查到），看 `blockers` 有无阻断项；`检测没有完成` 只是交易所接口暂时不可用，稍后重试。
- 因子引擎的窗口与内存：模板默认回看上限 50000 根（窗口实际按成员回看推导）、计算内存 4GiB、进程预算不限。要调就运行 `$CLI factor engine tune`（封装因子机 `/data/moox/bin/moox-factor-engine tune`）看建议值，
  写进 `moox.toml` 的 `[overrides."factor-engine"."engine.yaml"]`，再 `"$CLI" setup deploy "${SRC[@]}" --host factor --component factor-engine`。不要直接改目标机上的配置文件，下次部署会被覆盖。

### 信任 MooX CA（用户自己做）

安装不碰信任库，也不等这一步。信任要这台电脑的管理员授权，Agent 的 shell 没有终端，做不了。安装结束时转告用户：

```bash
# macOS
sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ~/.moox/certs/moox-ca-<控制机地址>.crt
# Linux
sudo "$WT/scripts/deploy/install-moox-ca.sh" --ca-file ~/.moox/certs/moox-ca-<控制机地址>.crt
```

先运行 `"$CLI" setup trust-browser --check --file ./moox.toml` 检查这台电脑打开管理台会不会提示不安全（`trusted` 就不用装，`unreachable` 是连不上管理台）。要装时，Windows、macOS 上 Agent 可以直接运行 `"$CLI" setup trust-browser --file ./moox.toml --source-dir "$WT"`（先告诉用户会弹系统确认框、由用户自己点），Linux 要用户在自己的终端运行。不做时管理台能打开，但浏览器有安全提示；其他设备从登录页下载根证书。重装后 CA 是新的，所有设备要重新装一次根证书；上一套的根证书留在钥匙串里，由用户自行清理。

### `setup start-space` 的已知限制

`setup start-space` 会逐项导入 `config/setup/factor-tasks.yaml` 里这个空间的因子任务；**任一任务的源数据集不存在就整体失败**，后面的任务不会建。默认有六个因子任务：crypto 的 `ftask_spot_1m`、`ftask_swap_1m`、`ftask_swap_5m`，A 股的 `ftask_cn_5m`，港股的 `ftask_hk_5m` 与美股的 `ftask_us_5m`（源数据集都由 Collector 的默认采集任务或合成任务创建）；没有因子机时跳过因子；crypto 要交易机，没有交易机时 `setup start-space --space-id crypto` 本来就不能运行。
全新安装时 Collector 可能比交易机的出口代理先起来，首轮标签巡检里 crypto 标签同步失败（要到下一次 `sync.cron` 才重试）；`setup start-space` 启用任务被拒时会立即同步任务绑定的标签，巡检占着同步锁时排队等，最多 5 分钟（实测首轮巡检约 2.5 分钟），所以不用手工同步。
导入中断（成员加进去了、还没启用）后重跑 `setup start-space` 会接着启用。已知差别：它分不清“导入中断”和“人工停用”，在管理台手工停用的默认因子成员，重跑 `setup start-space` 后会被重新启用，要停用的重跑后再停一次；手动的 `factor task apply --file` 不会替你启用线上停用的成员，仍按差异报出来。
**有交易时段的空间（stockcn、stockhk、stockus）最后一步补算因子历史**：因子任务只从就绪后的第一根实时 K 线起连续计算，补进来的历史不会自动算（休市日装好的任务一期都不算，结果视图也接不上）。`setup start-space` 在创建示例之后给每个任务提交一次补算，覆盖 `[补齐起点, 现在)`，作业 ID 是 `setup-start-<任务>`，30 天内重跑不会重复提交（已完结的补算作业保留 30 天）；同 ID 的作业已经失败或取消（例如写 Storage 超时）时，依次改用 `setup-start-<任务>-r1`…`-r5` 再交，停在第一个没失败的作业上（重跑仍不重复提交）；补齐记录为 `failed`（历史没补）的不提交；提交失败（例如补齐区间里没有交易 K 线）只写进提示、不让 `setup start-space` 失败；输出里 `recalc` 为 `submitted`。**不等补历史**：源数据集还在补或者记录读不出来时 `recalc` 为 `waiting`，提示（`setup install` 的输出里是 `start_notes`）先给**补完后重跑 `setup start-space --space-id <空间>`**（不用填参数），再给手工 `factor recalc submit` 作为备选——补齐起点已知时直接填进 `--from`，不知道时才留占位符（看 `collector history-seed list` 的 `target_from`）。还没有补齐记录的单独给话：可能是巡检还没建，也可能这个数据集本来就不补历史，后者不用管。要不要补算按交易日历定（`packages/barclock` 登记的 session 市场），crypto 这类 7×24 的市场不补：实时从装好起就连续，一年的 1m 补算量也太大。源数据集是合成结果的因子任务（例如读合约 1m 合成 5m 的 `ftask_swap_5m`）随合成的源一起算“补历史中”：上游 1m 补历史期间它和模拟盘示例显示“待生效”、不计算，补完后重新预载再开始。已知差别：预载时 Storage 里还没有数据、之后才补上的标的（例如补历史有分块失败、后来重试补上），因子引擎不会自己拉，补算里这些标的会失败（作业 `degraded`），重启 factor-engine 后再提交一次补算（换一个作业 ID）。
自己的因子任务文件里指向自定义数据集的任务（例如手工建的 5m 采集任务的数据集）在全新系统里没有源数据；建好对应采集任务后再 `factor task apply --file` 导入。

## 5. 默认初始化的范围

“系统默认配置”取字面意思：仓库 `config/setup/*.yaml` 的种子（Space、元数据、默认采集任务、数据集健康策略、默认因子任务 `factor-tasks.yaml`）。Collector 首次启动会把随部署放到 `<部署根>/config/collector/collection-tasks.yaml` 的种子写成默认采集任务
（只在任务表为空时写，任务 ID 固定，因子任务的源数据集依赖这些 ID；不足时 `moox-cli setup init` 补种）。默认有币安现货 1m、币安合约 1m、合约 1m 合成 5m、币安合约 1h（含资金费率 `funding_rate`）（crypto 空间；合成任务没有标签，`setup start-space` 启用完 K 线任务后再启用源任务已启用的合成任务）、A 股 5m、两条 A 股日线与一条 A 股 1h（stockcn，沪深 300 成分股；日线一条纯日线，一条带复权、申万行业、财务、换手率、股本等附加字段，见 [`ashare-daily.md`](ashare-daily.md)；1h 含复权因子）、港股 5m（stockhk，恒指成分 `hk_hsi`）和美股 5m（stockus，标普 500 成分 `us_spx`），都是停用状态，`setup start-space --space-id <空间>` 才启用（会启用这个空间里停用的 K 线任务；stockcn 的两条日线与 1h 任务标了 `start: manual`，`setup start-space` 跳过并在输出里提示，要用 `collector task update --space-id stockcn --task-id <任务> --enabled=true` 显式启用），安装开始时问用户选哪个空间；crypto 的 1h 只内置币安合约一条（带资金费率，随 `setup start-space --space-id crypto` 启用并自动补历史），现货 1h、OKX 等其他 1h 需要时用 `moox-cli collector task create` 自己建。内置任务只在 Collector 启动时检查，运行中删空任务不会重新写入。crypto 的内置任务采集方式是 `stream`（由 collector-stream 推送采集并补采，市场默认值），A 股与港美股是 `scf`，不需要手工切换；crypto 不依赖云函数，首份计划要等 collector-stream 在线，用 `moox-cli collector status --space-id crypto` 和 `setup verify --space-id crypto` 确认。`collector ingest-mode get --space-id <空间>` 建好任务就能查到。

### 默认展示策略（合约双均线）

`setup start-space --space-id crypto` 自动创建：`examples/strategies/dual_ma_swap_1m.yaml`，绑定合约 1m 因子任务 `ftask_swap_1m`，固定 ID `default_dual_ma_swap_1m`，观察实例，不挂账户、只计算不投递。重复运行不会重复创建。

快线 `ma__5` 在慢线 `ma__10` 之上的合约按高出幅度排名取前 20，分两批、每批每 60 根（1 小时）重选一次、错开 30 根，每只 2.5%。前几根 `ma__10` 为空时记 `too_many_missing`，第一个 ok 之前按积累处理，上限是 30 分钟与 20 个周期中较长的那个；`ma__10` 攒够 10 根 1m K 线就有值，所以十几分钟内看到第一个结果。示例不写 `factor_params`，不独占关联因子任务：用户自己的实例也引用 `ftask_swap_1m` 时照常创建，两个实例共用这个任务。

### 默认模拟组合示例（合约 5m 双均线）

部署了 Trade 时，`setup start-space --space-id crypto` 还会：导入合约 5m 因子任务 `ftask_swap_5m`（源是内置合成任务 `dasftksvjhj2jom4vhm0` 的结果 `dataset_dasftksvjhj2jom4vhm0`，导入前等它在 Storage 登记，最多 5 分钟）；建两个永续模拟账户“默认OKX合约模拟账户”（场所 okx）和“默认币安合约模拟账户”（场所 binance），都是全仓、2 倍杠杆、初始 50000 USDT、费率与 `trade paper create` 默认值相同；再建组合“默认合约模拟组合”（新建时资金预留 5%，并恢复自动执行：Trade 新建的组合默认暂停），把两个账户按 OKX 优先级 1、币安优先级 2 加进组合。这是唯一的多子账户默认组合，用来展示一个组合跨两家交易所：示例策略从币安永续里选币，约一半的币 OKX 没有；OKX 有的币先进 OKX 账户，OKX 没有的进币安账户，两家的持仓在组合里合在一起看。2 倍杠杆让两户权益接近初始值时每个账户都装得下整个目标，一般不会因为一个账户资金用完、另一个账户又没有这个币而阻塞（两户之间不划转资金，某一户长期亏得多、目标又集中在它身上时仍可能记资金不足）；组合总敞口仍约为权益的 95%（A 股、港股、美股的默认组合都只有一个子账户）；再建策略 `default_dual_ma_swap_5m`（`examples/strategies/dual_ma_swap_5m.yaml`，双均线选前 20 名、分两批每 24 小时各换一次，挂模拟盘不会高频调仓）和挂这个组合的实例 `default_dual_ma_swap_5m_paper` 并启用。账户与组合按名称复用，组合已存在时不改它的资金设置；实例已存在时只启用、不再动账户和组合。账户名在空间内唯一（关闭的账户也占名），任一子账户的同名账户不是启用中的模拟账户时，整个示例按观察实例建（不挂账户，一个账户都不新建）并在输出里说明。种子在 `config/setup/strategy-examples.yaml`，组合的 `accounts` 列表顺序就是成员优先级。

新建的实例直接确认按目标下单，不停在试运行：只有模拟账户，不碰实盘；组合里有用户自己加的不是模拟账户的成员时不自动确认，输出里给出 `strategy instance confirm` 命令。补历史放行、`ma__10` 攒够 10 根 5m 后开始下单。实例已存在时不再确认（用户可能自己选了试运行）。没部署 Trade 时示例按观察实例建并在输出里说明。A 股、港股、美股的示例同样挂各自的默认模拟组合（见下面三节）。

`setup start-space --space-id crypto` 还会登记两份资金费套利的示例策略定义（`default_funding_carry_leveraged_1h`、`default_funding_carry_spot_swap_1h`，输出里的 `definitions`），**只有定义、没有实例，不会计算也不会下单**；要用时按 [funding-arbitrage.md](funding-arbitrage.md) 先建因子任务，再建实例。已有的定义不改，删掉的重跑会再建。

### A 股空间（stockcn）

`config init` 第一步验证密钥时同时取到账号 AppId，识别服务器时拿到它们的 VPC、子网与私网 IP，据此自动生成 `[scf_plan]`：配了交易机且存储机开着外部入口时默认生成 crypto 的首尔（`ap-seoul`）、东京（`ap-tokyo`）公网地域（经公网直写存储机 11004 加速首次接入历史补齐，`setup firewall` 自动放行 11004）；同时为 stockcn 生成 VPC 云函数计划，函数入口优先选存储服务器所在地域（函数与 Storage 同地域，写入全程走内网），存储服务器不可用时退而选其他开了外部入口（`external_entry = true`）且有可用 VPC 的主机（如交易服务器）（`[scf_plan.cloud_account]` 的密钥 ID 引用 Admin 里的 `tencent-default`，代码包桶 `moox-scf-<管理台地域>-<AppId>` 首次上传时自动创建）；stockus 与 stockcn 放同一个地域；没有任何可用入口主机时不生成 stockcn、stockus，要手工补（入口主机要有可绑定的 VPC、所在地域支持云函数、同地域的其他主机在同一个 VPC），子用户没有 CAM 读权限取不到 AppId 时整个 `[scf_plan]` 都不生成（页面会提示）。交易机是满足同样条件的 CVM 时，再把它当所在地域的 VPC 入口（地域跟着交易机走，不固定香港），生成 stockhk：定时函数放交易机所在地域，有存储机入口且不同地域时补采放存储机地域，每函数只数沿用市场默认 25；这个地域不再放 crypto 补齐（量大，不能经交易机的小带宽转发）。只给 VPC 地域的入口主机写 `private_address`。空间不启动时 Collector 不建函数，先写好不产生费用；取舍见 [private-network.md](private-network.md)。

`setup start-space --space-id stockcn` 的前提是 `[scf_plan]` 打开并配了 stockcn（见 `moox.toml.example`：`[[scf_plan.spaces]] space_id = "stockcn"`，`markets.equity` 写入口主机所在地域，优先存储机所在地域，该地域要有写了 `external_entry = true`、配了 `private_address` 的主机）。它依次：

1. 启用任务时，任务绑定的标签还没有成员（全新部署时自动标签要等 Collector 下一轮标签巡检才首次同步）就先立即同步再启用；Collector 首轮巡检正在依次同步所有空间的标签时排队等，最多 5 分钟（标准错误里会打一行在等什么），到时限报错并提示看 `collector subjects status`：沪深 300 成分标签 `cn_hs300`（属性 `sync.index = "000300"`，东方财富成分接口，之后每天 08:40 自动同步，接口失败时保留旧成员）；
2. 启用“A 股 K 线 5m”任务并触发对账，Collector 建出 SCF 计划（300 只；函数个数由每个函数带多少标的决定：空间写了 `symbols_per_function` 就按它切分，否则按 `auto_size` 用各源权重、限速和标的数估算；每 5 分钟触发一次、收盘后 1 秒同时取数，午休、收盘后、非交易日函数直接返回 `no_work`）；
3. 导入因子任务 `ftask_cn_5m`（只有 `ma__5`、`ma__10`）；部署了 Trade 时建 A 股模拟账户“默认A股模拟账户”（CNY 1000 万，佣金 0.025%、最低 5 元）和组合“默认A股模拟组合”（资金预留 2%），创建挂这个组合的实例 `default_dual_ma_cn_5m`（`examples/strategies/dual_ma_cn_5m.yaml`，前 20 名分两批、每批每个交易日重选一次，预算 0.98）并直接确认下单，规则同上一节的 crypto 模拟组合示例；没部署 Trade 时按观察实例建。

补进来的历史要补算才会算：`setup start-space` 最后给每个因子任务提交一次补算，补历史还没结束时 `recalc` 为 `waiting`，**补齐结束后重跑一次 `setup start-space --space-id stockcn`** 即可（见第 4 节）。

A 股按交易时段推进：每个交易日 48 期（09:30～11:25、13:00～14:55），11:25 那根之后是 13:00 那根；午休、隔夜、周末 Monitor 不报停滞。
数据是不复权 5m（通达信、东方财富按权重 4:2 对股票固定分配，每家最多试 3 次，失败时依次换下一家，新浪、腾讯只做备源——它们收盘后头几秒给未定稿值，理由见 `docs/模块/采集.md`；腾讯成交额由收盘价 × 成交量估算），除权日前后跨越除权的均线会有一次跳变。A 股实例可以挂 A 股模拟账户（交易模块新建账户时选“A 股”）；A 股实盘的 QMT 执行端还没接入。

### 港股空间（stockhk）

全新部署时标签 `hk_hsi` 与任务“港股 K 线 5m”已由种子建好（默认停用）；交易机是带 VPC 的云服务器时 `config init` 已生成 `[scf_plan]` 的 stockhk 段，否则要按 `docs/模块/采集.md` 第 4c 节手工加。`setup start-space --space-id stockhk` 在启用采集之后：

1. 导入因子任务 `ftask_hk_5m`（只有 `ma__5`、`ma__10`）；
2. 部署了 Trade 时建港股模拟账户“默认港股模拟账户”（HKD 1000 万，佣金 0.03%、最低 3 港元）和组合“默认港股模拟组合”（资金预留 2%），创建挂这个组合的实例 `default_dual_ma_hk_5m`（`examples/strategies/dual_ma_hk_5m.yaml`）并直接确认下单；没部署 Trade 时按观察实例建。
   这个策略分两批、每批每个交易日重选一次（两批错开半天），预算 0.98（留 2% 现金）。

补进来的历史要补算才会算：`setup start-space` 最后给每个因子任务提交一次补算，补历史还没结束时 `recalc` 为 `waiting`，**补齐结束后重跑一次 `setup start-space --space-id stockhk`** 即可（见第 4 节）。

港股按交易时段推进：完整交易日 66 期（09:30～11:55、13:00～15:55），半日市（圣诞前夕、新年前夕、农历新年前夕）只有上午 30 期。港股实例可以挂港股模拟账户（交易模块新建账户时选“港股”，按港元结算）：
整手（每手股数逐只不同，取自腾讯实时快照）、当日买入可卖、没有涨跌停、港股费用；只有模拟盘，没有实盘通道。规则与已知差别见 `docs/模块/交易.md` 的“港股模拟盘”一节。

部署了数据归档时，ArchiveMgr 会自动为所有已激活且有限保留期的时序数据集（含默认和手工新建的因子结果数据集）补齐归档任务；不想归档某个数据集应将对应任务停用（手工删除会被重新建出来）。

### 美股空间（stockus）

`setup start-space --space-id stockus` 在启用采集之后：

1. 导入因子任务 `ftask_us_5m`（只有 `ma__5`、`ma__10`）；同样提交一次因子补算，补历史还没结束时补齐后重跑一次 `setup start-space --space-id stockus`。
2. 部署了 Trade 时建美股模拟账户“默认美股模拟账户”（USD 10 万，佣金 0.01%、最低 1 美元，卖出另收 SEC 费）和组合“默认美股模拟组合”（资金预留 2%），创建挂这个组合的实例 `default_dual_ma_us_5m`（`examples/strategies/dual_ma_us_5m.yaml`）并直接确认下单；没部署 Trade 时按观察实例建。
   这个策略前 20 名分两批、每批每个交易日重选一次，每只约 2.45%（约 2450 美元），买不起一股的高价股不买，预算 0.98。
   实例已存在时 `setup start-space` 只启用、不改挂账户：以前按观察实例建过的（Trade 有美股场所之前），手工建模拟账户和组合，`strategy instance disable` 后用 `strategy instance update` 挂上组合，再 enable、confirm。不要删实例重建：`strategy instance delete` 会连同绑定的因子任务和结果数据集一起删掉。

美股按交易时段推进：完整交易日 78 期（纽约时间 09:30～15:55，北京时间夏令时 21:30 起、冬令时 22:30 起），半日市 42 期。

### 交易日历的年度更新

交易日历内嵌在 `packages/marketcalendar/data/`（由 `moox-collector`、`moox-collector-stream`、SCF 函数、`moox-factor-engine`、`moox-factor-mgr`、`moox-strategy`、`moox-trade`、`moox-monitor`、`moox-cli` 共用），每份日历两个文件、各自更新：A 股是 `cn_stock.json` 与 `cn_stock.manifest.json`，港股是 `hk_stock.json` 与 `hk_stock.manifest.json`，美股是 `us_stock.json` 与 `us_stock.manifest.json`。A 股覆盖期到当年 12 月 31 日，每年 11 月前后国务院公布下一年节假日安排后：

1. 把落在工作日上的休市日写进 `packages/marketcalendar/internal/gencn/main.go` 的 `closures`，在 `packages/marketcalendar` 下运行 `go run ./internal/gencn -year <下一年>`（调休补班的周末照样休市）；它同时重写 `cn_stock.manifest.json` 的 `valid_through` 与 `sha256`，`go test ./packages/marketcalendar/` 校验。交易所 12 月公布休市安排后核对一遍，有出入就改 `closures` 用同一条命令重新生成；交易所日历已进 AkShare 时也可以用 `scripts/marketdata/update-calendar.sh` 整体替换（这个脚本只管 A 股 `cn_stock`；港股、美股没有对应脚本，只用下面第 2、3 项的 `genhk`、`genus`，更新时分别执行）；
2. 港股：联交所发出下一年的证券市场假期通告后（2026 年是 [CT/075/25](https://www.hkex.com.hk/Services/Circulars-and-Notices/Participant-and-Members-Circulars/SEHK/2025/SEHK_CT_075_2025?sc_lang=en)，2027 年是 [CT/077/26](https://www.hkex.com.hk/Services/Circulars-and-Notices/Participant-and-Members-Circulars/SEHK/2026/SEHK_CT_077_2026Jun01162846?sc_lang=en)），把落在工作日上的休市日和半日市（圣诞前夕、新年前夕、农历新年前夕，只开上午市）写进 `packages/marketcalendar/internal/genhk/main.go` 的 `closures`、`earlyCloses`，通告网址写进 `source`，在 `packages/marketcalendar` 下运行 `go run ./internal/genhk`（整份重新生成，只写港股的两个文件）。补登或改动半日市会让之后的交易序号整体平移，因子本地存储要重建；
3. 美股：纽交所公布下一年的假期表后（[假期与提前收市日](https://www.nyse.com/trade/hours-calendars)），把落在工作日上的休市日和半日市（感恩节次日、平安夜等，13:00 收市）写进 `packages/marketcalendar/internal/genus/main.go` 的 `closures`、`earlyCloses`，网址写进 `source`，在 `packages/marketcalendar` 下运行 `go run ./internal/genus`（整份重新生成，只写美股的两个文件）。不套“节假日逢周六提前一天补休”之类的规则，一律照假期页逐日登记；夏令时不用管，`barclock` 按纽约时区换算。补登或改动半日市会让之后的交易序号整体平移，因子本地存储要重建；
4. `scripts/marketdata/validate-calendar.sh` 校验全部日历后，重新构建并发布全部消费交易日期的程序入口：`moox-collector`、`moox-collector-stream`、`moox-factor-engine`、`moox-factor-mgr`、`moox-strategy`、`moox-trade`、`moox-monitor`、`moox-cli`，并重新上传全局 SCF 代码包（`"$CLI" collector function upload --collector-root "$WT/modules/collector"`，默认包名 `moox-collector-plan`，全局一份、全部空间共用）。日历编在代码包与各二进制里：漏传代码包，旧日历的覆盖期一过，对应函数每期都返回 `no_work`，不报错；漏发 `moox-trade`，覆盖期一过股票模拟盘全部按 `ReasonCalendarExpired` 拒单。`moox-storage`（含 `moox-storage-cli`）、`moox-archive-mgr` 与 `moox-collector-cli` 不读交易日期，豁免年度重发；清单由 `scripts/check/check-calendar-release-list.sh` 在 CI 中自动核对。

**必须在 12 月中旬前完成**：采集计划预检要求日历覆盖期至少还剩 14 天，否则拒绝新计划，不足 60 天时 Collector 每次预检记一条告警日志；Strategy 把可用截止日算在日历最后一个交易日往前 2 个交易日，到它之前 30 天起提示日历将到期，过了就报未就绪。

## 6. 验收

1. 四台主机的组件都在运行：`"$CLI" setup status --file ./moox.toml` 里每台 `installed: true`、各组件 `state: active`；再逐台 `"$CLI" doctor bootstrap --file ./moox.toml --node <主机>`（`control`、`storage`、`trading`、`factor`）做安装后自检，核对本机探查（服务目录摘要、身份、`/healthz`、目录权限、systemd 自启、`/readyz`）和 Monitor 的上报、就绪与严重告警结论（均应通过）。没开 linger 的主机在 `setup install` 预检的 `manual_steps` 里就会列出。
2. `"$CLI" doctor alerts --file ./moox.toml`：新对象会先有“尚未上报 / 尚无成功运行”，等一个周期；1h 数据集要等第一个整点之后。长时间不消的告警按提示排查。
3. 一条链路至少跑通一期：`"$CLI" collector status --space-id crypto`（各数据集 `level: ok`）→ 因子引擎的输出（`"$CLI" setup logs --host factor --component factor-engine --journal --grep factor_period_done`）里 `factor_period_done ... status=complete rows=<标的数>`
   （`status=degraded rows=0` 说明有问题，常见是 `factor_memory_budget_exceeded`，看内存配置）。
4. 管理台能打开：`curl --cacert <CA> --resolve <控制机>:9527:<控制机> https://<控制机>:9527/`，首页返回 200 且引用的 `static/js/*.js` 也返回 200、体积正常；返回 503 和“前端没有打包进这个程序”说明 admin 编译时没带上前端。

### 全新部署后的验收

在上面四项之外逐项核对：第 1～13 步是采集与云函数，第 14～23 步是因子、策略与回放，第 24～33 步是控制面与部署。
`CLI` 与 `SRC` 同第 2、4 节，`STOCKCN_DATASET`、`CRYPTO_SPOT_DATASET` 与 `<…>` 换成实际的 ID，时间用 RFC3339。写操作照常先预览、给用户确认后再加 `--yes`；
第 8、9 步要在腾讯云控制台动手，第 21 步会真实下单、只在测试网或模拟盘账户上做，第 29、30 步会停组件、触发告警，这几步都先问用户。

1. **配置**：`$CLI setup validate --file ./moox.toml` 通过。
2. **进程与库**：`$CLI setup status --file ./moox.toml`、`$CLI doctor bootstrap --file ./moox.toml --node control` 的组件清单与 `[deployments]` 一致。
   主机装了 `sqlite3` 时只读看表：Collector 库（`/data/moox/data/collector/moox_collector.db`）有 `t_collector_series_timeline`、`t_collector_function_packages`（云账号不入库）。命令形如 `$CLI host exec --host control -- sqlite3 -readonly <库文件> .tables`。
3. **代码包**：`$CLI collector package list` 有可用（`available`）的代码包（全局一份，全部配置了云函数的空间共用）；云配置看 `moox.toml` 的 `[scf_plan.cloud_account]`。
4. **自动接管与计划外函数**（验收前先不清腾讯云上已有的函数）：
   ```bash
   $CLI setup start-space --file ./moox.toml --source-dir $WT --space-id stockcn
   $CLI collector fetch-plan show --space-id stockcn
   $CLI collector function list --space-id stockcn
   ```
   等计划变成已生效，Collector 日志里没有 `already exists`；函数列表里每个函数存在、定时器一致、代码包最新。上一次安装留下、不在计划里的函数列在 `unplanned`，第一次读回之后定时器都是停用（第二片及以后的命名空间里的也是）。
   按各行给出的删除命令（`collector function delete --space-id stockcn --name <函数名> --namespace <命名空间> --region <地域>`，先不带 `--yes` 看预览）清掉之后，列表里不再出现。
   全新库里 crypto 的内置任务采集方式是 `stream`，Collector 启动没有因为写内置任务失败而退出。
5. **采集方式**：`"$CLI" collector ingest-mode get --space-id crypto` 全是 `stream`，`--space-id stockcn` 全是 `scf`。再选内置的 crypto 现货 1m 数据集（或先新建一个测试用 1h 任务数据集）做一次往返切换（分钟第 20～40 秒执行）：
   ```bash
   "$CLI" collector ingest-mode set --space-id crypto --dataset-id CRYPTO_SPOT_DATASET --ingest scf --yes
   "$CLI" collector status --space-id crypto
   "$CLI" collector ingest-mode set --space-id crypto --dataset-id CRYPTO_SPOT_DATASET --ingest stream --yes
   ```
   两次都生成交接计划并生效，切换前后的周期在 Storage 里都完成，随后 `collector kline check` 覆盖切换前后的区间没有缺口。
6. **实时采集与时间线**：开盘后 `$CLI collector status --space-id stockcn` 里第一个 5 分钟周期已完成；`$CLI collector kline check --space-id stockcn --dataset-id STOCKCN_DATASET --from START --to END` 没有缺口。
   Collector 库的 `t_collector_series_timeline` 每个采集数据集每个频率有一行，合成目标数据集不在里面。
7. **补采**：
   ```bash
   $CLI collector kline backfill --avoid auto --space-id stockcn --dataset-id STOCKCN_DATASET --from START --to END --force
   $CLI collector function list --space-id stockcn
   ```
   补采函数被建出来（列表里出现 `backfill` 一项），作业完成；再提交一次不会重建函数。
8. **读回修复**：在腾讯云控制台手工删掉一个采集函数、停掉另一个的定时器，`$CLI collector function list --space-id stockcn --drift` 先列出这两个；下一次读回（最长 1 小时，重启 Collector 会立即做首轮读回）之后两个都恢复，`--drift` 为空。
9. **暂停与恢复**：
   ```bash
   $CLI collector fetch-plan pause --space-id stockcn --yes
   $CLI collector function list --space-id stockcn
   $CLI collector fetch-plan resume --space-id stockcn
   $CLI collector function list --space-id stockcn
   ```
   暂停命令返回完成时全部定时器已停用，5 分钟后复查仍是停用（没有后台操作把它重新打开）；恢复后一轮内全部启用。在计划还没生效、函数还在创建时再做一遍，结果相同。
10. **代码包升级**：`$CLI collector function upload --version <新版本> --collector-root $WT/modules/collector`（代码包为全局一份，用配置里那一份云配置）之后几分钟内，`collector function list --space-id <空间>` 里全部函数的代码包变成新版本，期间采集不中断（有缺口由自动补采补上）。
11. **重启续做**：在第 4 步计划还没生效时重启 Collector，计划仍然走完，腾讯云上没有重复或残缺的函数。
12. **监控**：在管理台“系统设置 › 密钥管理”停用云账号密钥，Monitor 报“调用腾讯云失败”，恢复密钥后告警消除（这一步要用户在管理台操作）。
13. **依赖边界**（在仓库里）：
    ```bash
    cd $WT/modules/collector && go list -deps ./cmd/scf/market_data ./cmd/stream | grep -E 'sqlite|gorm|internal/store|internal/fetchplan|moox/modules/cloud|scfinvoker'; echo "exit=$?"
    ```
    没有输出，`exit=1`。不要直接 grep `cloudfunction`：云函数程序引的第三方包 `scf-go-lib/cloudfunction` 是正常依赖。
14. **策略定义**：`examples/strategies/` 的示例各用头部注释里说的因子任务试算一次（默认部署已有 `ftask_spot_1m`、`ftask_swap_1m`、`ftask_swap_5m`、`ftask_cn_5m`、`ftask_hk_5m`、`ftask_us_5m`，其余按注释先建任务；`ma_var_5m` 写了 `factor_params`，试算只校验 DSL）：
    ```bash
    $CLI strategy validate --space-id crypto --dsl-file $WT/examples/strategies/dual_ma_swap_1m.yaml --factor-task swap=ftask_swap_1m
    ```
    再写一份带 `type: signal` 的规则、一份带 `tranche:` 字段的规则各试算一次，前者报 type“只能是 rank”，后者报未知字段；把 dual_ma 的规则改成 `holding: {bars: 24, offsets: all}` 能通过。
15. **固定标的择时**：按 `docs/策略DSL手册.md` 第 6 节的 BTC 规则（列名换成任务里有的，例如 `ma__5`、`ma__10`）建一个定义和观察实例，跑过至少一次入场和一次出场后，
    `$CLI strategy result show --space-id crypto --result-id <结果>` 的明细里有 `hold_entered`、`exit_condition`。
16. **共用任务与删除**：
    - 两个不调参的实例选同一个任务都能启用：`$CLI strategy instance create --space-id crypto --strategy-id default_dual_ma_swap_1m --factor-task swap=ftask_swap_1m --enable`，与默认示例 `default_dual_ma_swap_1m` 同时出结果（`strategy result list`）。
      停用并删除新建的那个（`strategy instance disable`、`strategy instance delete`，预览里 `ftask_swap_1m` 在 `keep_factor_tasks`），之后 `$CLI factor task show --space-id crypto --task-id ftask_swap_1m` 仍在，默认示例照常出结果。
    - 建一个 crypto 5m 的因子任务，加可变成员 `$CLI factor member add --space-id crypto --task-id <5m 任务> --factor-id ma --kind var`，用 `ma_var_5m` 建观察实例并启用；`factor task show` 里 `bound_instance_id` 是这个实例。
      再用同一份定义建第二个实例选这个任务，启用被拒（“关联的是实例 X，不是本实例”）；再建一个不调参的实例（例如 `dual_ma` 的规则换成 `ma__var` 列）引用它，能启用。
    - 这时删除 `ma_var_5m` 的实例被拒，提示里列出那个不调参的实例；先删引用方，再删 `ma_var_5m` 的实例，预览里这个任务在 `delete_factor_tasks`，删完 `factor task show` 返回不存在、结果数据集一起删掉。
17. **`__params`**：默认合约任务只有固定成员，结果行的 `__params` 为空：
    ```bash
    $CLI data view query --space-id crypto --dataset-id dataset_factor_swap_1m --column __params --limit 3 \
      --selectors '[{"subject_id":"BTC-USDT","frequency":"1m"}]'
    ```
    第 16 步那个调参任务的 `__params` 只有 `ma__var` 一个键，`$CLI factor task params --space-id crypto --task-id <5m 任务>` 有 `ma__var` 最近一次提交（`t_factor_member_params` 的一行）。
    对固定成员发起一次补算（`factor recalc submit --space-id crypto --avoid auto --task-id ftask_swap_1m --member ma__5 --from START --to END`），完成后同一区间的 `ma__5` 与补算前逐位相同，`__params` 仍为空。
18. **标的全集**：周期完成事件只带按标的的 `universe_subject_ids` 与 `failed_subjects`（失败是全集的子集，不合格的事件发不出去），所以看下游：crypto 现货、合约与 A 股的因子任务都出结果
    （`$CLI factor status`，因子引擎的输出里 `factor_period_done ... status=complete`）；对 `ftask_cn_5m` 发起一段补算能算出结果。
19. **方式 A 仍可用**：现货、永续各一个任务（`--factor-task spot=ftask_spot_1m --factor-task swap=ftask_swap_1m`）的 `market: {select: both, prefer: spot}` 观察实例能启用并出结果；用同样的 `--factor-task` 做一次 View 来源的回放能跑完。
20. **回放**：
    ```bash
    $CLI strategy replay start --space-id crypto --strategy-id default_dual_ma_swap_1m --factor-task swap=ftask_swap_1m --from START --to END --swap-fee-bps 5
    $CLI strategy replay start --space-id crypto --strategy-id default_dual_ma_swap_1m --factor-task swap=ftask_swap_1m --from START --to END --swap-fee-bps 5 --slippage-bps 20
    $CLI strategy replay show --space-id crypto --replay-id <回放>
    ```
    两次都完成，带滑点的累计收益更低。`ma_var_5m` 不加 `--input` 时提交被拒（只能用“因子现算”），加 `--input compute` 能跑完，`strategy replay bars` 每期的 `params_json` 里有 `ma__var`。
    选一个起点早于 View 保留根数的区间：View 来源提交即拒绝，`--input compute` 能跑（因子机本地数据要覆盖这段，必要时先做初始数据导入）。
21. **归属（测试网或模拟盘账户，先问用户）**：
    - 启用挂了这个组合账户的实例：确认之前 `$CLI trade shadow list --space-id crypto --instance-id <实例>` 里有影子目标、没有订单；`$CLI strategy instance confirm --space-id crypto --instance-id <实例>` 预览拿到会话号，再 `$CLI strategy instance confirm --space-id crypto --instance-id <实例> --session-id <会话> --yes`（或管理台实例列表的“确认实盘”）之后，`$CLI trade logical target --space-id crypto --logical-account-id <组合>` 里是这个实例的会话，Trade 下单。
    - 停用：几秒内这份目标变为过期、目标挂单被撤（挑一份已收敛并带挂单的目标验证，`trade order list --space-id crypto --logical-account-id <组合> --owner-type TARGET --only-open` 变空），持仓不动。
    - 停用后把同一会话更晚的一份目标事件重放进 `MOOX_TRADE`：Trade 日志（`$CLI setup logs --host trading --component trade --lines 2000`）里这条投递的 `error_code` 是 `superseded`，没有新订单。
      仓库里没有重放单个事件的命令，做不了就在汇报里写明没有线上验证，这一条由 Trade 的单测与本机 e2e（`scripts/test/e2e/test-strategy-trade-event-e2e.sh`）覆盖。
    - 再启用：新会话的第一份目标被接受。
    - 停掉 Trade（`$CLI setup stop --host trading --component trade --yes`）后停用：实例显示已停用，并提示“Trade 未确认”；恢复 Trade（`$CLI setup start-component --host trading --component trade --yes`）后再执行一次 `strategy instance disable`，目标变为过期。
    - 停用后把实例改到另一个组合账户（`strategy instance update`），再执行一次 `disable`，关闭仍落在原组合上（原组合的目标过期，新组合没有变化）。
    - 管理台的组合账户详情页能看到关联的实例；`$CLI trade logical show --space-id crypto --logical-account-id <组合>` 的输出里没有归属相关的字段（归属只记在 Strategy）。
22. **因子侧**：新建因子任务后几分钟内 `$CLI factor task status --task-id <任务>` 显示计算中（检查全部通过）；第 17 步已看过 `t_factor_member_params`；
    补算作业开始后切换自定义算子版本（`udf activate`）或改定义（`factor update`）都被拒绝，前提检查列出这条作业：
    `$CLI udf activate <名称>@<哈希>` 不带 `--yes` 只预览，看“受影响任务没有已经开始的补算作业”这一项。
23. **EngineControl 与模板**：`"$CLI" host routes --host-id factor` 里有 `trpc.moox.factor.EngineControl` 的 10 条路由（其中 3 条回放计算路由调用方为 `strategy`，其余生命周期与本地序列探查/导入等 7 条路由调用方为 `moox-cli`）；因子机上 `ss -ltn | grep ':11423 '` 只监听 `127.0.0.1`。
24. **逐台核对部署**（`$CLI host exec --host <主机> -- <命令>`；因子机只出站，这一步在局域网里做）：
    ```bash
    systemctl --user list-units 'moox-*' --no-legend     # 只有这台主机该有的组件，全部 active
    cat /data/moox/version.json                          # 版本与提交是这次的，四台一致
    ls /data/moox                                        # bin config secrets data logs version.json（因子机另有 archive）
    ss -ltn | grep -v 127.0.0.1                          # control: 9527 11003；storage: 11003 11004 4222；trading: 11003 11004；factor: 只有 11003
    ls /data/moox/secrets                                # storage、factor 上只有本机密钥、主机证书、根证书、EventBus 角色文件（及本机的对象存储凭据）
    ```
25. **管理台登录**（用户在浏览器里做）：装根证书后打开 `https://<控制机>:9527` 没有证书警告；登录响应带 `Set-Cookie`，有 HttpOnly、Secure、SameSite=Strict；接口响应带 gzip。
    打开控制机终端、下载一个归档分区都成功。重启 Admin 之后要重新登录（会话只在进程内存里）。
26. **跨主机与出站主机**：`$CLI trade account list --space-id crypto`、`$CLI data kline get …` 成功（经控制机到交易机、存储机）；
    `$CLI host agent status --host factor`、`$CLI lifecycle status --module factor-engine` 成功（经控制机中转）。
27. **外部入口**：`setup start-space --space-id stockcn` 之后等一期，A 股云函数以 `scf-collector` 身份经外部入口 11004 写入成功（第 6 步）。
28. **隔离**：仓库里没有在真机上发伪造请求的命令，这一条由 `make test-e2e-gates` 的主机网关联调覆盖（场景 `external-entry-local-and-cross-host-forward-acl-and-origin-caller-rules`）。
    要在真机上做时，在因子机上用本机主机密钥对交易机 `11003` 发 Trade 下单请求，四次都应被拒：以 `factor-engine` 身份，被调用名单拒绝；
    以 `host-gateway` 身份带 `X-Moox-Origin-Caller: moox-cli` 或 `scf-collector`，原因都是 `origin_host`（先判签名主机，因子机不是入口主机）；
    在存储机上以 `host-gateway` 身份带 `X-Moox-Origin-Caller: moox-cli`，原因是 `origin_identity`。原因看目标主机网关 `/metrics` 的 `moox_gateway_external_denials_total{reason=…}`。
29. **系统暂停与恢复**（先问用户）：`$CLI system pause --yes`，等过一个 1m 周期，`$CLI system resume`：采集、因子、策略依次追平后放行（耗时随暂停时长与补采量而定；因子追赶可能要等一次缺口巡检，巡检每 5 分钟一轮），期间没有下单，“K 线结果”不出新告警；首页依次显示全部暂停、恢复追赶、正常。
30. **健康上报与直推**（在测试窗口内做，先问用户；每一项做完恢复再做下一项）：
    - 停掉交易机的 `egress-proxy` 两分钟（`setup stop` / `setup start-component`）：Monitor 报“停止上报”，恢复后自动消除。
    - 停掉存储机的 `eventbus` 五分钟：组件上报不经 EventBus，不出“停止上报”；连 EventBus 的组件可能报未就绪（如策略的“出站 EventBus 未连接”），事件驱动的环节停产，数据集与“K 线结果”可能另有告警，恢复后自动消除。
    - 停掉控制机的 `monitor` 五分钟再启动：其他三台各推一条“控制机或 Monitor 不可达”；Monitor 起来后不推成批的“停止上报”“失联”（启动后 3 分钟内主机类与业务检查不判定，之后各上报方已重新报过）。
    - 停掉控制机的 `host-gateway` 五分钟：其他三台各推一条“控制机或 Monitor 不可达”；这三台的上报都到不了 Monitor，它同时推出这三台的“失联”、它们上面组件的“停止上报”和“host-gateway（control）”的停止上报，控制机本身不判失联（已知差别，见 `docs/模块/监控.md` 第 9 节）；恢复后各自恢复。
    - 十分钟内重启 `monitor` 三次（`setup restart`）：其他三台各推一条“Monitor 反复重启”。
31. **因子引擎重启与本地写入**：`$CLI setup restart --host factor --component factor-engine --yes` 后 `$CLI factor task status`，载入期间显示未通过的检查项，之后自动开始计算；
    `$CLI import --pack <导入包> --target factor --min-rows <预期最少行数> --dry-run` 通过，再实际导入一个小包（经引擎的入站服务）。`$CLI storage repair-view …` 的预览里停启 storage-view 用的是 systemd。
32. **升级与重跑**：
    - 改一行日志后重新构建，`"$CLI" setup deploy "${SRC[@]}" --host trading --component trade`：只重启 Trade，`version.json` 更新，数据目录没动。
    - 给某个服务加一个方法后只部署该组件：这台主机的 `host-gateway` 被一起升级并重启。
    - 在已装好系统上执行 `"$CLI" setup install "${SRC[@]}" --keep --yes`（不需要 `--space-id`）：不报错，只重启有变化的组件，不重跑初始化和 `setup start-space`，操作电脑的 `~/.config/moox/moox-cli.key` 没有变，控制机完成标记 `install-complete.json` 保留；不带 `--keep` / `--wipe` 直接 `--yes` 应被拒绝（`install_choice_required`）。
    - 在控制机第一次装完、存储机装到一半时中断安装（状态 `incomplete`），带 `--keep --yes` 重跑 `setup install` 能接着装完并写出完成标记。
33. **换电脑与清空预览**：另一台电脑上放两份配置文件、SSH 私钥、解密密钥（在系统钥匙串里，没有钥匙串的机器在 `~/.config/moox/config.key`），执行 `"$CLI" setup operator --register`（一步完成本机签名私钥生成/复用、控制机根证书同步校验与公钥替换，无需 `setup deploy --host control`），约 10 秒后在新电脑执行 `"$CLI" doctor alerts` 与只出站中转命令 `"$CLI" host agent status --host factor` 均成功，原电脑的网关签名调用随即被拒（先问用户，做完要在原电脑上重新登记）。
    `"$CLI" setup wipe` 的预览单独列出本地归档文件的大小，并列出清空前将自动备份到 `moox.backup` 的密钥与告警渠道条数（同时说明交易账户与组合账户不纳入备份，装有 Trade 时提醒先确认没有持仓和挂单）。

## 7. 踩坑清单

| 现象 | 原因 | 处理 |
| --- | --- | --- |
| `linger_required` | 目标机的部署用户没开 linger | 让用户在那台机器上 `sudo loginctl enable-linger <用户>` |
| `binary_missing` | `--binary-dir` 里缺某个组件的二进制或配套命令行 | 按第 2 节的目标清单补编 |
| `not_ready`，某个组件一直 `readyz 503` 或健康端口连不上 | 组件启动失败或依赖没起来 | `setup logs --host <主机> --component <组件> --journal` 看启动输出，再看文件日志 |
| 控制机第一次部署时 `control_admin_failed` | `moox-admin-cli bootstrap` 失败 | 看报错最后一行；多半是配置里的主机地址、组件不满足服务目录的要求 |
| `operator_trust_failed` | 这台电脑记着上一套部署的控制机根证书（上次没用 `setup wipe` 清空） | 按报错删掉 `~/.config/moox` 下列出的两个文件再重跑 |
| 管理台打开是“前端没有打包进这个程序” | moox-admin 编译时没有带上前端 | 按第 2 节重新构建 admin 后 `"$CLI" setup deploy "${SRC[@]}" --host control --component admin` |
| `setup trust-browser` 报 `browser_trust_manual` | Linux 没有终端、sudo 失败，或 Windows/macOS 的系统确认框被取消、3 分钟内没处理 | 把错误里的分步说明原样转述给用户（命令里的证书路径与地址照抄），做完后 `setup trust-browser --check` 确认 |
| `setup start-space` 报 `CreateFactorTask failed ... metadata row not found` | 种子里有源数据集不存在的因子任务 | 见第 4 节“`setup start-space` 的已知限制” |
| 因子 `factor_memory_budget_exceeded`、`status=degraded rows=0` | 引擎 `compute.max_memory` 装不下一期计算 | 按第 4 节用 `tune` 的建议值写 `[overrides]` 后重新部署因子引擎 |
| 引擎重启后一段时间 `not_ready` | 各因子任务在重新载入窗口；`/readyz` 里 `lease_conflict=true` 则是另一个 `engine_id` 的引擎还在心跳 | 等窗口载入和 warming 结束；`lease_conflict` 时停掉多余的引擎 |
| 仓库里多出二进制文件 | `go build ./...` 交叉编译在单 main 模块里留了产物 | 立即删除；别 `git add -A` |

## 8. 收尾

- `setup wipe` 默认不清理腾讯云上的函数：同名的由 Collector 接管，计划外的按第 6 节第 4 步用 `collector function delete` 清掉（先预览、给用户确认）；换过云账号的，提醒用户到腾讯云控制台在命名空间 `moox-<空间>-plan` 里按 `moox-` 前缀找出旧账号下的函数并删除。
- 汇报：做了什么、验收结果、没做的事（第 5 节）、重建后丢失的手工配置、需要用户做的事（清理旧 CA 等）。
- 把发布过程中临时改过的代码或脚本提交并推送；配置有变更时提醒用户自己留好两份配置文件。
- 更新记忆（部署状态、踩坑）。
- 不要擅自合并 PR；合并要用户明确说。
