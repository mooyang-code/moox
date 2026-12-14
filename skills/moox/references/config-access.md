# 读取与修改 moox.toml 与 moox.secrets.toml

部署配置是同一目录里的两份文件（`config init` 默认写入全局目录 **`~/.config/moox/`**）：`moox.toml` 是明文，只有拓扑与部署参数，不含秘密；
`moox.secrets.toml` 只保存部署启动所需的秘密（管理员、腾讯云密钥与可选的初始告警渠道 `[notification]`），整份 AES-256-GCM 加密，密钥在本机钥匙串，文件里只有信封。交易所密钥不写进秘密文件，安装完成后在管理台录入（用 `"$MOOX_CLI" secret open` / `monitor channel open` 弹出页面），清空重装时通过 `moox.backup` 备份与恢复。
**Agent 不能 `cat`、`grep`、用 Python 解析秘密文件，也不要 `source` 或复制它**，一律通过 `moox-cli config` 的子命令，用 `--secrets`（或 `--file <秘密文件路径>`）指定它。

所有 `moox-cli` 命令按以下优先级自动定位配置文件，无需固定工作目录：
`显式 --file` > `环境变量 $MOOX_CONFIG` > `当前目录 ./moox.toml` > `全局 ~/.config/moox/moox.toml`。
随时可用 `moox-cli config path` 查看当前生效的 `moox.toml`、`moox.secrets.toml`、`moox.backup` 与操作员身份目录。

## 读：`moox-cli config get`

```bash
moox-cli config path                                  # 查看当前生效的配置文件、秘密文件与操作员身份路径
moox-cli config get                                   # 整份 moox.toml（JSON，明文文件里没有秘密）
moox-cli config get hosts.storage                     # 一个表
moox-cli config get storage_retention.defaults.5m     # 一个值
moox-cli config get deployments.control.0            # 数组用序号，从 0 开始
moox-cli config get --secrets admin                   # 管理员：username 可见，password 显示为 ***
moox-cli config get --secrets tencent_cloud           # 腾讯云密钥：secret_id、secret_key 均显示为 ***
moox-cli config get hosts.storage.address
```

- 路径用点号分隔；路径不存在时报错并列出该层可用的键。
- 秘密文件默认整份打码：只有用来辨认账号的 `username` 可见，其余的值（管理员密码、腾讯云密钥）都显示为 `***`。空值不打码，看得出没填。
- `moox.toml` 是明文，正常不含秘密；万一写了，键名含 `password`、`passphrase`、`secret`、`token`、`api_key`、`access_key`、`private_key` 的值也显示为 `***`（以 `_file`、`_path` 结尾的路径类键不打码）。
- `--reveal` 输出明文。**只有任务确实需要这个值才用**（例如用管理员账号登录管理台做页面检查），并且：只把值放进环境变量或标准输入传给下一条命令，不要打印到对话、日志、文档、提交里。要登录管理台时读 `admin.username` 与 `admin.password` 两项即可，不要取整份。
- 需要的只是“某项有没有配、是什么模式”时，用不加 `--reveal` 的结果就够了。

## 改：`moox-cli config set`

```bash
moox-cli config set hosts.storage.label=存储主机          # 只预览，不写回
moox-cli config set hosts.storage.label=存储主机 --yes     # 校验通过后写回
moox-cli config set --secrets admin.password --yes        # 不写值：终端提示输入且不回显（由用户自己跑）
<取秘密的命令> | moox-cli config set --secrets admin.password --yes   # 值从标准输入来
```

- 写法 `表名.键=值`，根部的键直接写键名。
- 秘密值不要写在命令行上（会进 shell 历史）：只写 `表名.键`，在终端上命令会提示输入且不回显；标准输入是管道时，整段内容就是新值（只去掉结尾的换行）。读到的新值是空的就报错不写回（空的标准输入、粘贴失败只按了回车都不会把原值清掉），确实要清空就写成 `表名.键=`。不要先把明文写进文件，用取秘密的命令直接管道过来。这一步由用户自己在终端跑，Agent 不代填。
- 修改线上 Web 管理员密码时，优先让用户在自己的终端运行 `./bin/moox-cli setup set-password`（一次同步更新控制机 `admin.db` 与本机加密 `moox.secrets.toml`）。
- 新值按**原来那个值的类型**写入：原来是整数、小数、布尔就还写成整数、小数、布尔，新值对不上类型就报错（报错里不带值）；原来是字符串就加引号，首尾空格原样保留（纯数字的新密码仍是字符串）。
- 只改**已有的单值键**，只动那一行，注释与其余内容原样保留；表或键不存在、表是 `[[数组表]]`、键的现值是数组或多行值，都会报错，不会凭空创建。报错会按改的是哪一份文件指路：`moox.toml` 直接编辑；秘密文件是加密的、没法手工编辑，要么把两份文件改名备份后用 `config init` 重新生成（它拒绝覆盖已存在的文件），要么自己写一份明文的 `moox.secrets.toml` 再 `config encrypt`（见下面「其余情况」）。
- 改后先按这份文件的格式校验，通过且带 `--yes` 才写回：原文件备份为 `<文件名>.bak-<时间>`，秘密文件的新内容重新加密。预览与写回的输出里都没有配置值；秘密文件的报错也不含值。
- 改的是本机文件；要让线上生效，还得按下表重新部署对应主机或组件。

## 删：`moox-cli config unset`

下面的例子删掉 `[scf_plan.cloud_account]` 里已取消的两个旧键（云账号不再入库之后，旧配置里留着它们会让严格解析失败）：

```bash
moox-cli config unset scf_plan.cloud_account.account_name scf_plan.cloud_account.app_id          # 只预览，不写回
moox-cli config unset scf_plan.cloud_account.account_name scf_plan.cloud_account.app_id --yes    # 校验通过后写回
```

- 写法 `表名.键`（不带值），根部的键直接写键名；`--file`、`--yes`、备份、秘密文件重新加密都和 `config set` 一样，输出里也没有配置值。
- **一次把要删的键全写上**：它们一起删，删完只按这份文件的格式校验一次。一组已取消的字段只删一半时，剩下的那个仍然让严格解析失败，分几次删就谁也写不回去。
- 只删那一行（键上方的注释不动）；不存在的表或键、数组、数组表（`[[...]]`）、多行值都会报错，不会静默跳过。
- 用途：配置字段被取消后，把 `moox.toml` 里残留的那几行删掉——留着它们会让 `setup deploy` 等命令在严格解析时直接失败。

## 结构性改动：直接编辑 `moox.toml`

`moox.toml` 是明文、不含秘密：数组（`[deployments]`、`http_domains`）、`[scf_plan]`、`[archive_object_store]`、`[overrides]`、主机改名这类 `set` 管不了的改动，直接编辑这份文件，改完用 `config get` 核对，再按下表重新部署对应主机生效（注意：`[overrides."<组件>"."<文件名>"]` 下的带点键路径**必须用双引号括起**，如 `"runtime.live_trading_enabled" = true`，不加引号会被 TOML 解析为嵌套子表并触发 `config_invalid`）。因子任务不在配置文件里，用 `factor task apply --file` 导入。

## 配置项变更 → 生效重部署主机对照表

每次 `setup deploy` 都会从模板与 `moox.toml` 重新渲染组件配置，只重启配置有变化的组件；切勿直接上机手改配置文件。

| 变更的配置段 / 字段 | 必须重新部署的主机 / 组件 | 生效说明与注意事项 |
| --- | --- | --- |
| `[egress_proxy]` (`http_domains`) | **`trading`（`egress-proxy`）与 `control`（`collector`）两台同时部署** | **漏部署任意一台都会失败**：Collector 只把命中自己白名单的域名发给出口代理，出口代理只放行自己白名单的域名。 |
| `[overrides."<组件>"."<文件名>"]`（如 `[overrides."trade"."app.yaml"]`、`[overrides."factor-engine"."engine.yaml"]`、`[overrides."logcenter"."app.yaml"]`） | 该组件所在主机（加 `--component <组件>`） | 带点键路径须加双引号：如开实盘总开关 `"runtime.live_trading_enabled" = true` 部署 `trading --component trade`；调大日志盘上限部署 `control --component logcenter`。 |
| `[archive_object_store]` | `factor`（`archive-worker` 所在主机，`--component archive-worker`） | 自动从 Admin 取出 `secret_id` 凭据写入 `secrets/archive-object-store.env` 并渲染 `object_store` 段；换 S3 密钥值后同样须重新部署。 |
| `[storage_retention]`、`[storage_view]` | `storage`（`storage-primary` 与 `storage-view`） | 渲染两份 `storage-policy.json`；**缩短 Primary 保留期会在下次清理删数据**，须先确认；缩短 View `max_age` 仅过滤后续写入。 |
| `[collector_retention]`、`[scf_plan]`（含 `cloud_account`、`regions`、`spaces`） | `control`（`--component collector`） | 改 `cloud_account` 的 COS 桶或地域后还须手工 `collector function upload`；新增 `network = "public"` 地域须同步跑 `setup firewall --yes` 给入口主机放行 `11004`。 |
| `[eventbus]`（端口或迁机） | 先部署 `eventbus` 新所在主机，再逐台部署其余全部主机 | Broker 用户表与各客户端角色配置里的地址随部署自动更新，无需轮换令牌。 |
| `[hosts.<ID>]`（地址、内网地址、`region`、`external_entry`、`enabled`、`label`、`ssh`） | ① 该主机本身（改地址/内网地址还须 `setup restart --component host-gateway --yes` 换主机证书；`eventbus` 同机时也重启 `eventbus`）；② 涉及 `external_entry` 入口主机的地址/内网地址/地域/开关变更时，**须同步重部署 `control --component collector`**（刷新 `scf_entry` 与 `entry_routes`）；③ 改 `control` 的 `address` 时，**须重部署其余全部主机**（刷新各机 `host-gateway` 的 `control.target`）；④ 改 `eventbus` 所在主机的 `address` 时，**须先部署该机再逐台重部署其余连 EventBus 的主机**（刷新 `secrets/eventbus/*.yaml`） | 改 `enabled = false` 停用主机时即使目标机不可达，执行 `setup deploy --host <ID>` 仍会更新控制机 Admin 登记并撤销路由。 |
| `[deployments]`、`[deployments_disabled]` | 涉及增减/启停组件的主机（跨机迁移组件时先停旧机再布新机） | 拓扑与启用清单同步到 Admin 后，各主机网关约 5 秒拉取新快照生效。 |
| `moox.secrets.toml` 的 `tencent_cloud.*` | 仅本机生效（若要同步线上默认云账号密钥需在管理台「系统设置 › 密钥管理」修改 `tencent-default`） | `setup init` 对已有 `tencent-default` 密钥只保留不覆盖。 |
| `moox.secrets.toml` 的 `admin.username`、`admin.password` | 以秘密文件为准：每次 `setup deploy` 部署控制机都用 `user apply` 按它覆盖线上管理员；不想重新部署时用 `./bin/moox-cli setup set-password` 两端同步 | 重装、更新前在配置页重填的账号密码，部署控制机时自动生效，不用让用户再运行 `set-password`。 |

改了 `[hosts]` 或 `[deployments]`、`[deployments_disabled]` 时，`setup deploy` 会先列出与线上登记的差异并停下（`registry_changed`）；把差异给用户确认后加 `--accept-registry-changes`。没改这些却报差异，说明手上的 `moox.toml` 不是线上在用的那份，不要加参数。

## 其余情况

- 秘密值（`admin.password`、`tencent_cloud.secret_key` 等）：让用户自己在终端跑 `moox-cli config set --secrets <表.键> --yes`，只写键名，命令会提示输入且不回显（也可以用取秘密的命令管道过来；不要先把明文写进文件）。Agent 不代填也不读回。
- 交易所密钥已从 `moox.secrets.toml` 移除：不要往秘密文件里手写 `[[exchange_keys]]`（解析时会作为未知字段拒绝）；请用户在管理台「系统设置 › 密钥管理」（`secret open`）录入，备份与恢复走 `setup backup` / `setup restore`。
- `[notification]`（`channel_type`、`webhook_url`、`secret`）是 `config init` 页面里「告警渠道」一步填的初始渠道：`setup init` 发现 Monitor 里一条渠道都没有时写入；已有渠道就不写，之后增删改都在管理台「资源与运维 › 监控告警」（`monitor channel open`）完成，改这里不会同步。`webhook_url` 带着机器人令牌，和密码一样 Agent 不读取、不打印、不代填。不要用 `config set` 单键改这一段：每改一个键都要整段校验，类型、地址、密钥互相对应，单键改动大多过不了；要换渠道，装完到管理台改。
- 手写的明文 `moox.secrets.toml`：`moox-cli config encrypt` 加密。
- 新电脑：从原电脑拷两份文件和解密密钥（系统钥匙串里的，或 `~/.config/moox/config.key`）。
- `config get` 报“这台电脑上没有解密秘密文件的密钥”：文件来自另一台电脑或钥匙串条目被删，把原电脑的解密密钥带过来；不要重新生成密钥覆盖。

## 不经录入页生成两份配置（Agent 已知全部取值时）

`config init` 是本机网页表单，Agent 填不了。全部取值已知时手工生成：

1. **`moox.toml`**：复制 `moox.toml.example`，改 `[hosts.*]`（地址、`private_address`、地域、SSH 用户与 `private_key_file`；只支持密钥登录）、`[deployments]`、`[storage_retention]`、`[scf_plan]`（云配置 `[scf_plan.cloud_account]`、地域的 VPC 与子网、各空间；某个空间的每函数标的数写在它自己的 `[[scf_plan.spaces]]` 里）。
   `credential_secret_id` 填 `tencent-default`。因子任务不写在这里（默认任务在 `config/setup/factor-tasks.yaml`，自己的任务用 `factor task apply --file`）。文件权限 0600。
2. **`moox.secrets.toml`**：按 `moox.secrets.toml.example` 的结构写出明文文件（0600，`O_EXCL` 新建；取值只在写文件的脚本进程内，不打印），随即 `moox-cli config encrypt --file ./moox.toml` 加密。
   之后用 `moox-cli config get --file ./moox.secrets.toml` 核对（除 `admin.username` 外应全是 `***`）。
3. `moox-cli setup validate --file ./moox.toml`：每台 `valid`、`route: fresh`、`manual_steps` 为空（没开 linger 的主机会列在这里）。

## 例子：把 5m 保留期调到 240 天

```bash
moox-cli config get storage_retention.defaults.5m                         # 先看现值
moox-cli config set storage_retention.defaults.5m=240d                    # 预览
moox-cli config set storage_retention.defaults.5m=240d --yes              # 写回
moox-cli setup deploy --host storage                                      # 自动读取全局/当前目录 moox.toml 并重部署存储机生效
```
