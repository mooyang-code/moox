# 安装、部署与初始化（基于发布产物）

外部用户第一次安装 MooX 时按本文执行：下载发布产物，不需要在本机编译。
维护者自己清空重装生产按 [`fresh-deploy.md`](fresh-deploy.md)，从源码目录部署和升级按 [`source-deploy.md`](source-deploy.md)。

## 下载源

所有下载默认走 CNB（cnb.cool），只有 CNB 下载失败才改用 GitHub，不用先测网络。不要手工改从 GitHub 下载，国内直连 GitHub 可能只有几十 KB/s。

## 0. 不用先问前置条件，直接弹出配置页

用户要安装时，准备好 `moox-cli`（第 1 节）后**直接运行 `config init`**（第 2 节）弹出配置页，**不要先逐项问“云账号、服务器、管理员账号准备好了吗”**。配置页的欢迎屏、云厂商说明、腾讯云子用户创建指引、服务器与免密登录步骤都已经写明了要准备什么，用户在页面里边看边填，缺什么当场补；Agent 先问一遍只是重复，还会让用户多等一轮。

配置页的欢迎屏先让用户选部署方式，Agent 不用替用户选，也不用提前问：

- **标准部署**：多台腾讯云服务器，股票行情用云函数采集，适合长期运行。下面的云厂商、云账号、服务器要求都是说它的。
- **极速体验**：只要一台 Linux 机器（x86_64、Ubuntu 24.04/26.04，建议 8 核 16 GB、部署目录所在分区 100 GB），**不需要腾讯云账号**，家里、局域网里或任意云厂商的机器都行，只要这台电脑能直接连到它。
  全部组件装在这台机器上（主机 ID `control`，名字“一体机”），只做行情采集、因子、策略和模拟盘；不开云函数采集，股票行情由这台机器自己定时拉取。
  页面会登录这台机器检测系统（不满足的项给出要执行的 `sudo` 命令）并测各市场行情源能不能连上，连不上的市场不能勾；大陆机器一般连不上币安、OKX，只能选股票市场。
  用户说“没有腾讯云”“想先试试”“只有一台机器”时，就告诉用户在配置页选极速体验。

只有用户主动提问（“要什么配置的服务器”“轻量还是 CVM”“云厂商不是腾讯云行不行”）时，才按下面的内容回答：

- **云厂商**：**当前所有服务器必须部署在腾讯云上**（轻量应用服务器或 CVM），只有因子机例外（可以是家里或局域网的 Linux 机器）。配置页第一步已经有这条说明，不用 Agent 提前确认。
  - 用户说他用其他主流云厂商：如实告诉用户其他云厂商正在支持中，现在不能用 `config init` 自动初始化，不要硬跑。
  - 用户只是想试用，或只有一台机器：在配置页选**极速体验**，不需要腾讯云。
  - 用户用小众云厂商，或不想用腾讯云、又要多台机器：告诉用户可以手动部署，参考 GitHub 源码（<https://github.com/mooyang-code/moox>）里的 `docs/部署与运维.md` 和 `moox.toml.example`，自行初始化各模块配置；不要代为猜测配置。

- **云账号**：需要调用云厂商接口的操作（识别服务器、防火墙、采集云函数）目前对接腾讯云 API，其他云厂商后续接入。需要一个腾讯云子用户的 API 密钥，授权 5 个预设策略：
  `QcloudSCFFullAccess`、`QcloudCOSFullAccess`、`QcloudLighthouseFullAccess`、`QcloudCVMFullAccess`、`QcloudVPCFullAccess`。
- **服务器**（Linux x86_64，SSH 能登录，部署目录要让 SSH 用户可写，不可写时报错里有要运行的 `sudo` 命令；除因子机外，必须是上面腾讯云账号下的轻量应用服务器或 CVM，`config init` 按 IP 识别地域与规格）：

  | 角色 | 必需 | 建议配置 | 跑什么 |
  | --- | --- | --- | --- |
  | 存储机 | 是 | 4 核 16G、100G 磁盘，带宽 3 Mbps 以上 | Storage、EventBus，网关开外部入口 |
  | 管理台 | 是，可与存储机或交易机共用 | 2 核 4G | Admin、管理台、Monitor、Collector、因子管理、归档管理、策略、日志中心（`logcenter`） |
  | 交易机 | 使用交易（模拟盘、实盘）或加密货币行情时需要；机上的 collector-stream 与出口代理要直连币安、OKX，须在中国大陆以外（建议香港），放在大陆地域时 `setup validate` 报错 | 2 核 2G | WS 行情推送、出口代理、交易执行 |
  | 因子机 | 可选，可以是家里或局域网的 Linux 机器 | 8 核 16G | 因子引擎、归档 Worker（systemd 用户服务） |

  **轻量应用服务器还是云服务器（CVM）**：区别只在走 VPC 接入的云函数能不能接进来。股票行情（A 股、港股、美股）由云函数采集；
  同地域 VPC 模式（默认）下，云函数写数据经**同地域**一台开了外部入口的主机的内网地址进来，这台主机必须是 CVM（轻量应用服务器的内网在腾讯云内部单独的网络里，
  云函数绑不上，建函数报 `ResourceNotFound.Vpc`，且部署规则禁止云联网）。没有 MooX 主机的地域也可在 `[scf_plan.regions.<地域>]` 写 `network = "public"` + `entry_host` 经公网连入口主机 `11004`（详见 [`private-network.md`](private-network.md)）。按要采的市场选：

  | 角色 | 只采加密货币 | 还要采股票（云函数） |
  | --- | --- | --- |
  | 存储机 | 轻量或 CVM 都行 | **CVM**，放在云函数要用的地域（A 股、美股一般放南京）。它是默认的云函数入口，写入全程走内网 |
  | 管理台 | 轻量或 CVM 都行（不做入口） | 轻量或 CVM 都行。用轻量时它不能做入口，云函数地域里要另有 CVM |
  | 交易机 | 轻量或 CVM 都行 | 要采港股时用 **CVM**：`config init` 会把它当所在地域的 VPC 入口并生成港股云函数（地域跟着交易机走）；用轻量服务器时不生成港股，只跑 WS 推送、出口代理、交易执行 |
  | 因子机 | 局域网机器 | 局域网机器 |

  - 加密货币不需要 CVM：WS 推送在交易机上直连交易所，首次补历史的云函数在首尔、东京经公网直写存储机，都不走 VPC。
  - 买 CVM 时不用专门设置 VPC：腾讯云的 CVM 一定在某个 VPC 里，购买页不选就放进该地域的默认 VPC（VPC、子网免费）。
    `config init` 识别服务器时自动读出 VPC、子网与内网 IP 写进配置，用户不用填；云函数放进这个 VPC 由 Collector 在启动空间时完成。
    MooX 不会替用户改服务器所在的 VPC（换 VPC 会改内网 IP、要重启）：同地域两台主机在不同 VPC 时（轻量服务器算没有 VPC），那个地域不生成云函数入口，配置页最后的复核一步会用黄字提示；要用户在控制台把它们放进同一个 VPC 后回到第 2 步重新识别。
  - 走 VPC 模式的云函数地域里都要有一台 CVM 入口主机，同地域的其他主机要和它在同一个 VPC；无主机地域可用 `network = "public"` 指向已有公网入口主机（含 `backfill_region`，详见 [`private-network.md`](private-network.md)）。
  - 轻量服务器套餐自带流量包、单价低，适合管理台；CVM 按配置与带宽计费，存储机要 16G 内存，选 CVM 也不会贵太多。
  - 交易机带宽通常很小，不要从它往回拉大文件。
  - 判断一台机器是哪种：`config init` 识别服务器时会显示“轻量应用服务器”或“云服务器”。
  - 当前作者的部署：管理台是广州的轻量服务器（4 核 4G）；存储机是南京的 CVM（4 核 16G，A 股、美股云函数与港股补采函数的入口）；
    交易机是香港的 CVM（2 核 2G，港股定时函数的入口，也跑加密货币 WS 推送与交易执行）；因子机在局域网。

- **本机**：macOS、Linux 或 Windows，能 SSH 到上面的服务器。用户用 Windows 时看下面的“Windows 用户”。
- **有没有装过**：不用先问，填完配置后第 3 节自动检测每台机器上的每个组件，再按检测结果决定新安装、保留数据续装/更新（`--keep`）或全部覆盖重装（`--wipe`）；彻底卸载用 `setup wipe`。
  只有用户说机器已经装好、但这台电脑上没有原来的两份配置（换了电脑）时，先按“保留数据与换电脑”取回配置，不要重新 `config init`。
- **启动哪个空间**（配置页里不填，等 `setup install` 预检时再问）：加密货币用 `crypto`（需要交易机），A 股用 `stockcn`、港股用 `stockhk`、美股用 `stockus`（股票空间需要配 `[scf_plan]`）。采集任务默认停用，安装时只启动选定的空间。
- **告警渠道**（可选，不是前置条件）：企业微信、飞书、钉钉群机器人的 Webhook 地址，或一个接收告警的公网 HTTPS 地址（飞书机器人开了“签名校验”、钉钉机器人启用了“加签”时还要它的密钥）。用户可以在配置页第 4 步「管理员与告警渠道」里填，也可以留空，装完再到管理台「资源与运维 › 监控告警」的“消息通知设置”添加；Agent 不用先问。

## Windows 用户：直接用 Windows 版 `moox-cli`

安装、部署、升级、卸载都在 Windows 本机用 PowerShell 执行，**不需要 WSL 或 Linux 虚拟机，不要让用户安装 Ubuntu**。远端服务器仍是 Linux。遇到报错时把原始输出交给用户，不要改写命令绕过。

- 按 [`cli-bootstrap.md`](cli-bootstrap.md) 的“Windows PowerShell”一节安装 Skill，之后每个新的 PowerShell 会话先加载自举脚本：
  ```powershell
  . "<SKILL_DIR>\find_bin.ps1"
  & $env:MOOX_CLI --version
  ```
- 不要用 Git Bash：它会把以 `/` 开头的参数（远端路径）改写成 Windows 路径。
- 下载一律用自带脚本，不要自己手写下载步骤；首次加载要下载约 15MB，把命令超时设到 5 分钟以上或放后台运行。
- 执行策略阻止脚本加载时，先向用户说明；同意后每条命令都用下面的写法（Agent 客户端通常每条命令开一个新进程，进程级放开和 `$env:MOOX_CLI` 都不会保留到下一条命令）：
  ```powershell
  Set-ExecutionPolicy -Scope Process -ExecutionPolicy Bypass -Force; . "<SKILL_DIR>\find_bin.ps1"; & $env:MOOX_CLI --version
  ```
- 脚本被客户端的安全钩子拦截时，停下来把报错告诉用户，不要照着脚本内容自己重写一遍来绕过。
- 本文的命令写法是 bash，在 PowerShell 里把 `"$MOOX_CLI"`（或 `./bin/moox-cli`）换成 `& $env:MOOX_CLI`，参数不变。
- `config init` 要放后台运行并保持到用户填完。它会自己在浏览器里打开页面，输出里只有监听端口、没有带一次性令牌的完整地址，不要等这个地址出现；只有打开浏览器失败时，错误输出里才会打印完整地址，转给用户打开。服务器的 SSH 密码在页面里输一次即可开通免密登录，不需要 `ssh-copy-id`。
- 信任管理台证书由 Agent 直接运行 `setup trust-browser`（先告诉用户会弹出 Windows 的“安全警告”，由用户点“是”），导入当前用户的受信任根证书库，不要管理员权限。
- 客户端的沙箱或安全策略拒绝某条命令（例如禁止出站 SSH）时，告诉用户被拒的命令，请用户在客户端设置里放行。

## 1. 准备 `moox-cli`（推荐直接用 Skill 自举，离线时可手工下载产物包）

### 推荐方式：已装 `moox-skill` 时直接自举（无需手动下载 `moox-bundle`）

如果用户已经按 [`cli-bootstrap.md`](cli-bootstrap.md) 安装了轻量独立包 `moox-skill_<VER>`，在**任意目录**加载自举脚本即可直接进入第 2 节：

```bash
source "<SKILL_DIR>/find_bin.sh"   # 自动按当前系统与架构从 CNB/GitHub 拉取并校验 moox-cli
"$MOOX_CLI" --version
```

- `config init` 默认把 `moox.toml` 与加密 `moox.secrets.toml` 写入本机全局目录 **`~/.config/moox/`**，后续在电脑任意目录调用 `"$MOOX_CLI"`（以及以后升级版本）都能自动找到配置，无需搬移文件；
- 运行 `setup install`、`setup deploy`、`setup init` 或 `setup start-space` 时，若当前目录没有 `moox-bundle.json` 且不是源码仓库，正式版 `moox-cli` 会自动从 CNB/GitHub 下载并按 `SHA256SUMS` 校验同版本的 `moox-bundle_<VER>_linux_amd64.tar.gz`，缓存到系统缓存目录（macOS `~/Library/Caches/moox/bundles/<VER>`、Linux `~/.cache/moox/bundles/<VER>`）；目标云服务器再按清单并行下载各组件包。

### 可选方式：手工下载部署产物包（离线环境或独立工作目录）

在离线环境或希望将产物包与配置放在独立目录时，可手工下载两样东西：部署产物包（仓库文件快照和附件清单，不含服务器程序，各组件的包由目标机按清单下载）和本机系统对应的 `moox-cli`。版本以发布页的最新版本为准（下面用 `VER`）。

| 文件 | 说明 |
| --- | --- |
| `moox-skill_${VER}.tar.gz` / `moox-skill_${VER}.zip` | 轻量独立 Skill 包（**推荐唯一入口**：纯文档与自举脚本，不含二进制；解压到 Agent 技能目录后，首次加载 `find_bin` 自动拉取对应平台 `moox-cli`，`setup install` 自动按需拉取缓存 `moox-bundle`，见 [`cli-bootstrap.md`](cli-bootstrap.md)） |
| `moox-bundle_${VER}_linux_amd64.tar.gz` | 部署产物包：仓库文件快照和附件清单，约 12MB，不含服务器程序（正式版 `moox-cli` 会自动按需拉取缓存；离线场景可手工下载后传 `--source-dir`） |
| `moox-<组件>_${VER}_linux_amd64.tar.gz` | 每个组件一个包，目标机自己并行下载，不用手工下载 |
| `moox-cli_${VER}_darwin_arm64.tar.gz` / `darwin_amd64` / `linux_amd64` / `linux_arm64` / `windows_amd64.zip` | 本机命令行 |
| `SHA256SUMS` | 校验和 |

下载地址（优先用 CNB）：

- CNB：`https://cnb.cool/mooyang-code/moox/-/releases/download/${VER}/<文件名>`
- GitHub（CNB 下载失败时）：`https://github.com/mooyang-code/moox/releases/download/${VER}/<文件名>`

```bash
VER=v1.0.0
# 自动识别当前平台（也可直接 source "<SKILL_DIR>/find_bin.sh" 自动识别并下载当前平台 CLI，见 cli-bootstrap.md）
case "$(uname -s | tr '[:upper:]' '[:lower:]')/$(uname -m | tr '[:upper:]' '[:lower:]')" in
  darwin/arm64)          OS=darwin_arm64;  CLI_EXT=tar.gz ;;
  darwin/x86_64|darwin/amd64) OS=darwin_amd64;  CLI_EXT=tar.gz ;;
  linux/x86_64|linux/amd64)   OS=linux_amd64;   CLI_EXT=tar.gz ;;
  linux/aarch64|linux/arm64)  OS=linux_arm64;   CLI_EXT=tar.gz ;;
  mingw*/x86_64|msys*/x86_64|cygwin*/x86_64) OS=windows_amd64; CLI_EXT=zip ;;
  *) echo "不支持的平台：$(uname -s)/$(uname -m)" >&2; exit 1 ;;
esac
GITHUB=https://github.com/mooyang-code/moox/releases/download/${VER}
CNB=https://cnb.cool/mooyang-code/moox/-/releases/download/${VER}
BASES=("$CNB" "$GITHUB")
# CNB 失败时自动换 GitHub；连接超时、重试和断点续传都由 curl 负责
fetch() {
  local base
  for base in "${BASES[@]}"; do
    curl -fL --connect-timeout 10 --retry 2 --retry-delay 2 -C - -O "$base/$1" && return 0
    echo "从 $base 下载 $1 失败，换另一个源" >&2
  done
  return 1
}
fetch moox-bundle_${VER}_linux_amd64.tar.gz
fetch moox-cli_${VER}_${OS}.${CLI_EXT}
fetch SHA256SUMS
shasum -a 256 -c SHA256SUMS --ignore-missing          # Linux 用 sha256sum -c --ignore-missing SHA256SUMS
tar -xzf moox-bundle_${VER}_linux_amd64.tar.gz
if [[ "$CLI_EXT" == zip ]]; then
  unzip -oq moox-cli_${VER}_${OS}.zip -d moox-${VER}/bin
else
  tar -xzf moox-cli_${VER}_${OS}.tar.gz -C moox-${VER}/bin
fi
cd moox-${VER}
source ./skills/moox/find_bin.sh
"$MOOX_CLI" --help
```

- 如果未手动把当前平台的 `moox-cli` 解压到 `moox-${VER}/bin/moox-cli`，或要在多台不同架构的机器/WSL/容器间共用目录，直接执行 `source ./skills/moox/find_bin.sh`（见 [`cli-bootstrap.md`](cli-bootstrap.md)）：它按当前平台下载并保存带后缀的 `moox-cli-<os>-<arch>`，此时将下文所有 `./bin/moox-cli` 统一替换为 `"$MOOX_CLI"`。
- 无论采用自动拉取还是手工解压，都无需 git、Go、Docker 或 Node；目标机按清单自行并行下载组件包（最多 4 条连接，校验 SHA-256），都下载不了时由本机代下推送。

## 2. 生成配置（用户在自己的浏览器里填写）

**先看本机有没有配置**：运行 `"$MOOX_CLI" config path`（只看路径与是否存在，不读内容）。

- `exists` 为 `false`：直接运行下面的 `config init`。
- `exists` 为 `true`：不要自己决定，先问用户。把 `config_path` 和 `"$MOOX_CLI" config get hosts` 列出的主机（ID 与地址）给用户看，问：
  > 这台电脑上已经有一份 MooX 配置（`<config_path>`，登记了 `<主机列表>`）。要**沿用这份配置**，还是**重新填写**？重新填写时，你提交新配置后，旧的两份会自动改名备份为 `.bak-<时间>`；中途关掉页面则旧配置不变。
  - 用户选**沿用**：跳过 `config init`，直接到第 3 节做检测与预检。
  - 用户选**重新填写**：运行 `"$MOOX_CLI" config init --replace --output <config_path>`。一定要带上 `--output <config_path>`：配置不在 `~/.config/moox/`（例如当前目录的 `./moox.toml`）时，不带它新配置会写到 `~/.config/moox/`，之后的命令仍会先读到旧的那份。输出里的 `backups` 是旧配置的备份路径，告诉用户。
  - 机器已经装好、只是这台电脑上没有原来的配置（换了电脑），按“保留数据与换电脑”取回，不要重新填写。

```bash
"$MOOX_CLI" config init
```

命令在本机起一个一次性页面并打开系统浏览器。页面先显示欢迎屏，用户选好部署方式（标准部署或极速体验）、点「开始设置」后按页面分步填写。标准部署：

1. 腾讯云密钥（先验证）；
2. 各台服务器的 IP、SSH 端口和用户名（地域、规格按 IP 自动识别）；
3. **免密登录**：页面在本机生成 MooX 专用密钥 `~/.ssh/moox_ed25519`，逐台确认主机指纹，用户输入一次 SSH 密码装上公钥（密码不保存），
   密码或用户名填错时，页面直接让用户重新填写用户名和密码；也可以按页面给出的 `ssh-copy-id` 命令自己在终端执行；因子机在免密开通后自动做环境检测；
4. 管理员账号（管理台登录用）与可选的告警渠道（类型、机器人 Webhook 地址、选填的签名密钥；留空表示不配）；
5. 极速体验没有第 1 步，第 2、3 步换成一台服务器的地址与免密登录，之后多一步“检测与市场”：检测系统（x86_64、systemd、linger、部署目录可写，以及 CPU、内存、磁盘是否低于建议）和各市场行情源，勾选要采集的市场；
6. 确认后默认在 **`~/.config/moox/`**（权限 `0700`）写出两份文件（权限 `0600`）：明文的 `moox.toml`（主机、部署和部署参数，没有秘密）与加密的 `moox.secrets.toml`（仅含管理员与腾讯云密钥；解密密钥在系统钥匙串）。后续任何目录下运行 `"$MOOX_CLI"` 都会自动找到它们（查看当前生效路径用 `"$MOOX_CLI" config path`；如需写到其他路径可传 `--output <路径>`）。

规则：

- 命令结束后立即告诉用户：配置已保存，页面可以关，之后不用重填。
- 命令输出里的 `mode` 是部署方式（`standard` 或 `express`）。极速体验时 `spaces` 是用户勾选的市场空间，第 4 步安装时用逗号拼成 `--space-id`（例如 `spaces` 为 `["stockcn","stockus"]` 时写 `--space-id stockcn,stockus`），不用再问用户启动哪个空间。
- Agent **不打开、不填写、不读取**这个页面和 `moox.secrets.toml`；页面地址没能自动打开时，把命令打印的地址原样转给用户。`moox.toml` 是明文拓扑，可以直接看和改。
- 之后看配置用 `"$MOOX_CLI" config get`，看秘密用 `"$MOOX_CLI" config get --secrets`，改单个值用 `config set`（见 [`config-access.md`](config-access.md)）；`moox.toml` 也可以直接编辑。秘密值由用户自己跑 `config set --secrets <表.键> --yes`（终端提示输入、不回显），Agent 不代填。
- 交易所密钥不在配置文件里填写，安装完成后把 `setup install` / `setup init` 输出的 `console` 入口地址交给用户在管理台页面录入；告警通知渠道可以在配置页第 4 步填（存进加密的 `moox.secrets.toml`，只在 `setup init` 时、Monitor 里一条渠道都没有的情况下写入），没填的也在管理台录入：
  - **交易所密钥**（`https://<管理台地址>:9527/#/settings/secrets`）：在「系统设置 › 密钥管理」新增，类别选“交易所”，填交易所（`binance` / `okx`）、环境（生产 / 测试网）、是否只读与 OKX 口令。录入后可在页面点「测试连接」或运行 `moox-cli trade inspect-credential --exchange <交易所> --environment <环境> --credential-secret-id <密钥 ID>` 检测（只读密钥不检测）；输出里有阻断项就告诉用户原因，`检测没有完成` 是交易所接口暂时不可用，稍后重试。
  - **币安只读 Key**（可选）：Collector 的下架检测用它读币安现货下架计划，按属性自动匹配任一把启用的币安生产环境只读密钥（类别“交易所”、厂商 `binance`、环境“生产”、勾选“只读”，不依赖固定 ID）。不配也能装完：Monitor 只报一条 warning“下架检测缺少币安只读 Key”，不挡 `setup verify`；缺 Key 期间现货下架只能手工登记（`moox-cli collector delist register`，默认只预览、`--yes` 才执行，或管理台“交易管理 › 下架名单”页的“手工登记下架”；登记后到下架前 24 小时自动卖出实盘持仓，`--yes` 前先向用户确认标的和下架时间；演练用 `--paper-only`）。之后在管理台「系统设置 › 密钥管理」补建或启用，下一轮轮询即自动恢复。
  - **告警通知渠道**（`https://<管理台地址>:9527/#/ops/monitor`）：配置页里填过的会在 `setup init` 一步写入（输出里 `notification.seeded` 为 true），之后一切以管理台为准：增删改都在「资源与运维 › 监控告警」的“消息通知设置”，改 `moox.secrets.toml` 里的 `[notification]` 不会同步，`--keep` 更新也不会再写。没填、或备份已恢复过渠道时 `setup init` 只读检查 Monitor 渠道数，若尚未配置（`notification.warning`）会在结果里提醒；写入失败也只提醒、不拦安装。交付时务必把这条提醒和监控页地址给用户，未配置前出了故障不会通知到群里。
- 不配交易机（没有出口代理）时 Collector 连不上币安、OKX，安装渲染会把 Collector 的 `delist.auto_detect` 设为 false，不自动检测下架，手工登记照常可用；配了交易机时为 true。
- 免密登录开通后，Agent 就能通过 `moox-cli` 登录这些服务器完成后续所有步骤。
- MooX 密钥不是 OpenSSH 的默认身份文件。手工验证要写 `ssh -i ~/.ssh/moox_ed25519 <用户>@<IP>`，普通 `ssh` 询问密码不代表公钥没装上。

## 3. 检测已有部署，选择保留数据还是全部覆盖

`config init` 一结束（用户填完各台机器）就运行，不用等用户开口：

```bash
./bin/moox-cli setup validate
```

它校验两份配置和到各台服务器的连接，并只读检测每台机器（部署根、`version.json`、控制机完成标记 `install-complete.json`、各组件数据格式 `data-format`、`moox-*` 用户服务、部署根里的进程），不改任何东西。输出的 `deployment` 里：

| 字段 | 含义 | 怎么做 |
| --- | --- | --- |
| `route` = `fresh`（`modes` = `["install"]` 或含 `"wipe"`） | 每台机器都没有 `version.json` 与完成标记，没装过；若某台部署根残留旧文件或目录，预检会给出 `wipe.digest` | 无残留时直接走**新安装**（第 4 节）；有残留数据时把 `notes` 给用户看，确认后可带 `--wipe <预检里的 wipe.digest> --yes` 先清空再装 |
| `route` = `incomplete` | 至少一台机器有 `version.json`，但控制机没有完成标记 `install-complete.json`（上次安装没装完） | 跑 `setup install` 预检，把结果给用户看，问清**保留数据续装（`--keep`）**还是**全部覆盖（`--wipe`）** |
| `route` = `installed` | 控制机已有完成标记 `install-complete.json`（已装好） | 跑 `setup install` 预检，把结果给用户看，问清**保留数据更新（`--keep`）**还是**全部覆盖（`--wipe`）** |
| `data_format` | 本版本与目标机上各组件的数据格式比对（`can_keep` 为 `false` 时，`incompatible` 列出格式变化或未知的组件） | `can_keep` 为 `false` 时 `--keep` 会被拒绝，必须走 `--wipe` 全部覆盖 |
| `components` | 每台主机：`version`（这台装的版本）、`components`（`moox.toml` 要求的每个组件：`installed` 为 `version.json` 里有记录，`state` 为 `active` / `inactive` / `missing`；`extra: true` 是已不属于这台主机的组件） | 一个组件 `installed` 为 true 或 `state` 不是 `missing` 就算已部署 |
| `notes` | 部分主机没装过、装过的主机缺组件（上次安装没做完，或 `moox.toml` 新加的主机、组件）；主机上有东西但没有 `version.json`（失败的部署尝试或别的文件） | 原样告诉用户 |
| `manual_steps` | 要用户在目标机上自己做的事（需要 sudo），最常见的是开 linger | 把命令原样交给用户，做完再继续；没做完时安装和更新都会停下 |
| `warnings` | journald 没有持久化、磁盘余量小 | 告诉用户，不拦安装 |

- **linger**：组件都是 systemd 用户服务，部署用户没开 linger 时登出后服务会被停掉。`manual_steps` 里是 `sudo loginctl enable-linger <用户>`，要用户在那台机器上执行。
- **journald**：组件的标准输出与标准错误（崩溃信息、启动失败的原因）在 journald 里。没有持久化（`/var/log/journal` 不存在）时重启后看不到之前的输出，建议用户执行 `warnings` 里的命令。

### 装过时：先跑预检，再问用户保留还是覆盖

**CLI 不做交互式提问。** 检测到目标机装过（`route` 为 `incomplete` 或 `installed`）时，先运行一次不带 `--yes` 的只读预检：

```bash
./bin/moox-cli setup install                                 # 已装好时可不带 --space-id；没装完或要覆盖时也可先带上 --space-id <空间>
```

先确认配置来源：这台电脑上的 `moox.toml`、`moox.secrets.toml` 是不是当初装这套系统用的那两份（换电脑时从原电脑拷过来的也算）。
刚在这台电脑上用 `config init` 重新生成的（例如换了电脑）就停下，按“保留数据与换电脑”取回原来的配置再回到这里：用新生成的配置保留更新会登记新的操作身份、按新配置重新渲染全部主机。

把预检输出的部署状态（`route`）、各主机组件、`data_format` 格式比对结果，以及并排列出的 `options.keep` 与 `options.wipe`（含将自动备份的密钥与告警渠道条数 `backup`、本地归档目录大小 `archive_kb`）完整给用户看，再问清选择（对整套部署统一选，不逐台选）：

> 检测到目标机已经装过 MooX（状态：`<没装完 / 已装好>`，涉及 `<主机、IP、版本、组件>`）。数据格式比对结果：`<全部兼容 / 以下组件格式已变化或未知：...>`。请确认选择哪种方式：
> 1. **保留数据（`--keep`）**：`<若为已装好>`只换新版本的二进制与配置，K 线、因子、策略、交易记录、管理台账号等数据全部保留，不重新初始化，也不重新启用手工停掉的任务（需更新/新装/删掉的组件与换主机列表见预检 `options.keep.hosts` / `moves`）；`<若为没装完>`保留已有数据，接着跑完剩余安装步骤并验收；`<若 data_format.can_keep 为 false>`**本次不可选**，因格式已变化或未知。
> 2. **全部覆盖（`--wipe`）**：先自动将全部密钥与告警渠道加密备份到本机 `moox.backup`（预计备份 `<secret_count>` 把密钥、`<channel_count>` 个告警渠道；**交易账户与组合账户不纳入备份**），再清空全部主机的部署根——**归档文件（`archive/`，当前 `<大小>`）会一起清掉，它是唯一可能补不回来的数据**（外部 `[archive_object_store]` 远端桶不删）——然后全新安装，在控制机 Admin 起来后先自动覆盖导入密钥，全部组件就绪后再导入告警渠道。

- 用户选**保留数据**：带 `--keep --yes` 执行（`installed` 不要求 `--space-id`；`incomplete` 带 `--space-id <空间>`）。
- 用户选**全部覆盖**：带 `--space-id <空间> --wipe <预检里的 wipe.digest> --yes` 执行；若清空前自动备份失败，命令会立即停下不清空任何主机，修好后重试，或经用户明确同意加 `--no-backup` 跳过在线备份（本机已有 `moox.backup` 时原样沿用，重装时导入）。
- 用户只想**单独卸载**（不马上重装）：走下面的 `setup wipe`。
- 带 `--yes` 但既没给 `--keep` 也没给 `--wipe` 时，CLI 会直接报错（`install_choice_required`），不动任何主机。

### 卸载（单独卸载）

先取预览（不会改动任何东西）：

```bash
./bin/moox-cli setup wipe
```

预览会输出清空范围（`plan.hosts`，含每台主机的 `archive_kb` 归档目录大小与 `plan.digest`）、不会动的东西（`left_behind`），以及清空前将自动备份的密钥与告警渠道条数（`backup`）。按以下内容向用户确认，不能只问“要覆盖吗”：

> 卸载会先自动把全部密钥与告警渠道加密备份到本机 `moox.backup`（预计备份 `<secret_count>` 把密钥、`<channel_count>` 个告警渠道；交易账户与组合账户不纳入备份；若在线备份失败会停下不清，除非带 `--no-backup`）。
> 随后停掉并删除这些机器上全部 MooX 服务：`<主机、IP>`，删除部署目录里的全部内容：程序、配置、K 线、因子、策略、任务、交易记录、管理台账号与操作记录，
> 以及本地归档文件（`<大小>`；**它是唯一可能补不回来的数据**；配了 `[archive_object_store]` 外部对象存储时，远端桶里的归档不删）。删除后无法恢复。
> 如果启用过云函数采集且卸载后不再重装，请你到腾讯云控制台删除命名空间 `moox-<空间>-plan` 里 `moox-` 开头的函数（或者让我带 `--clean-functions --expect-functions <functions_digest>` 一起删）；不删会继续定时触发并产生费用（若随后重装同空间，新 Collector 会自动接管同名函数并停用计划外函数定时器）。
> 卸载不会动这些：`<left_behind>`，需要时你自己处理。

- **用户同意卸载**：`./bin/moox-cli setup wipe --yes --expect <预览里的 plan.digest>`。卸载后马上重装的，也可以直接用 `setup install --space-id <空间> --wipe <预检里的 wipe.digest> --yes`，卸载和重装合并在一次确认内。
  - `moox.backup` 只在控制机是装好的状态（有完成标记）时才被覆盖：控制机没装完或已清空时，卸载不重新导出，原样沿用本机已有备份（预览 `backup.status` 为 `reuse_existing`），防止中途失败再卸载时用半成品盖掉完好备份。带 `--no-backup` 卸载时同样沿用本机已有备份。之后完整安装时本机有 `moox.backup` 就导入，不想导入先把它移走。
  - 卸载会同时删掉这台电脑上的操作员身份（`~/.config/moox` 下 `moox-cli` 的签名私钥、控制机根证书与它的指纹）：重装的控制机会生成新的 CA，`moox-cli` 的密钥也在下一次安装的第一步重新生成。
  - 中途失败后再运行一次会接着清：重新取预览，范围变了要重新询问。
  - 云上的采集计划函数默认不删：同一云账号可能有其他环境。要清理时加 `--clean-functions` 预览，用户确认后再带 `--clean-functions --expect-functions <functions_digest>`。
- 只拆掉一台机器（其余保留）不用卸载，按 [`host-registry.md`](host-registry.md) 移除主机。

#### 连本机文件一起清掉（不再重装时）

`setup wipe` 只清主机上的部署和 `~/.config/moox` 下的操作员身份，这台电脑上还留着下表的东西。用户说“彻底卸载”“不再用了”时，卸载完成后把下表给用户看，问清要删哪些。删本机文件、钥匙串条目和系统信任证书由用户在自己的终端执行（有的要 sudo），Agent 只列出命令，不代为执行。**要重装就一项都别删**：重装要靠 `moox.backup` 和解密密钥恢复密钥与告警渠道。

| 留下的东西 | 位置 | 怎么清 |
| --- | --- | --- |
| 配置文件与备份：`moox.toml`、`moox.secrets.toml`、`moox.backup` | 默认在 `~/.config/moox/`（可用 `"$MOOX_CLI" config path` 查看；如手工放在自定义目录或 `moox-${VER}/` 目录下则在该目录） | 删除对应文件（`moox.secrets.toml` 与 `moox.backup` 里是加密的云账号、交易所等密钥，删掉后无法再恢复）；若曾手工下载解压 `moox-${VER}` 目录与压缩包也一并删除 |
| 解密上面两个文件的密钥 | macOS 钥匙串里服务名 `MooX`、条目名 `moox.toml 加密密钥`；没有钥匙串时是 `~/.config/moox/config.key` | macOS：`security delete-generic-password -s MooX -a "moox.toml 加密密钥"`；文件形式直接删 `~/.config/moox/config.key`，`~/.config/moox` 空了就一起删 |
| `moox-cli` 的下载与产物包缓存（自动缓存的 `bundles/<VER>`、云函数程序与代下组件包，可能有几百 MB） | macOS `~/Library/Caches/moox`；Linux `~/.cache/moox`（或 `$XDG_CACHE_HOME/moox`） | 直接删掉整个目录 |
| 管理台根证书缓存目录 | `~/.moox`（卸载已删掉当前控制机的证书文件，目录还在；装过多套时可能还有别的控制机的证书） | 删掉 `~/.moox` |
| 系统信任的管理台根证书（证书名 `MooX Private CA`；每次重装控制机都会生成新的，可能有好几张） | macOS 系统钥匙串；Debian/Ubuntu `/usr/local/share/ca-certificates/moox-*.crt`；RHEL 系 `/etc/pki/ca-trust/source/anchors/moox-*.crt`；Windows 当前用户的“受信任的根证书” | macOS：`security find-certificate -a -c "MooX Private CA" -Z /Library/Keychains/System.keychain` 列出每张的 `SHA-1 hash`，逐张 `sudo security delete-certificate -Z <SHA-1> /Library/Keychains/System.keychain`；Debian/Ubuntu：`sudo rm /usr/local/share/ca-certificates/moox-*.crt && sudo update-ca-certificates --fresh`；RHEL 系：`sudo rm /etc/pki/ca-trust/source/anchors/moox-*.crt && sudo update-ca-trust`；Windows：在“管理用户证书”的“受信任的根证书颁发机构”里删掉名为 `MooX Private CA` 的证书 |
| SSH 密钥 | 本机 `~/.ssh/moox_ed25519`（含 `.pub`），各主机 `~/.ssh/authorized_keys` 里它的公钥 | **先**在各主机上删掉 `authorized_keys` 里的这一行（本机密钥删了就登不上去了），再删本机的两个文件 |
| 云上资源 | 腾讯云控制台 | 防火墙放行规则（轻量应用服务器的防火墙、CVM 的安全组）、COS 桶里的云函数代码包；没带 `--clean-functions` 时还有命名空间 `moox-<空间>-plan` 里 `moox-` 开头的云函数。配了 `[archive_object_store]` 的，外部对象存储里的归档也要用户自己决定删不删 |

主机上留下的空部署根目录和部署用户的 linger 设置不影响机器，不再用这台机器时由用户自己处理。

## 4. 部署（统一入口 `setup install`）

**所有整套部署（新安装、没装完续装、已装好保留数据更新、清空全部覆盖）统一用 `setup install`，用户确认后后台运行：**

```bash
# 1. 只读预检（把路线、数据格式比对与可选操作给用户看）
./bin/moox-cli setup install --space-id <空间>
./bin/moox-cli setup install                                                      # 已装好系统保留更新可不写 --space-id

# 2. 按状态与用户选择执行
./bin/moox-cli setup install --space-id <空间> --yes                              # 没装过（fresh）：全新安装
./bin/moox-cli setup install --space-id <空间> --keep --yes                       # 没装完（incomplete）：保留数据续装
./bin/moox-cli setup install --keep --yes                                         # 已装好（installed）：保留数据更新（不要求 --space-id）
./bin/moox-cli setup install --space-id <空间> --wipe <wipe.digest> --yes         # 装过：自动备份 → 清空全部主机 → 全新安装 → 自动覆盖导入备份
```

`--space-id` 可以用逗号写多个空间（例如 `--space-id stockcn,stockus`）：逐个核对，启动空间与验收两步逐个空间执行，完成标记与最终输出记下全部空间（`space_ids`）。极速体验时直接用 `config init` 输出的 `spaces`。

### 全新安装 / 没装完续装 / `--wipe` 全部覆盖

带 `--yes` 后按顺序执行，进度逐行输出到标准错误。

**`--space-id` 的预检在动任何主机之前做完**（含 `--wipe` 的备份与清空）：先按本机种子 `config/setup/metadata.yaml` 查这个空间存不存在（拼错的空间名在这里就被拒，错误码 `unknown_space`），
再查它有没有采集的去处——`[scf_plan]` 里配了它就是走云函数，否则部署了 collector-stream 与出口代理就是走推送；两种都没有才拒。
预检输出和执行时的第一行都写明推断出的去处（`space_route`）。**已知差别**：带交易机的拓扑上后一个条件与空间无关，所以本该走云函数的股票空间在漏配 `[scf_plan]` 时也会推断成 `stream` 并放行；
任务实际走哪种由第 12 步 `setup start-space` 按任务记录（`ingest`）逐个核对，对不上就报 `start_prerequisite_missing`：此时安装尚未完成（`incomplete`），按提示补 `[scf_plan]` 后直接重跑 `setup install --space-id <空间> --keep --yes`（重新渲染 Collector 的采集计划配置并自动继续完成 `setup start-space` 与验收；若系统早已装完 `installed`、之后单独追加启动另一空间碰到该错误，则先 `setup install --keep --yes` 再 `setup start-space --space-id <新空间>`）。
它按空间里全部 K 线任务判断，包含停用的和种子里 `start: manual` 的任务（内置种子都走市场默认值，不受影响）。

0. （仅 `--wipe`）控制机是装好的状态时先自动备份全部密钥与告警渠道到 `moox.backup`（覆盖已有备份）；控制机没装好时不重新导出，沿用本机已有备份、不覆盖（没有备份才导出线上已有的）。再清空全部主机的部署根与本机操作员身份；
1. 准备这台电脑的操作身份（`setup operator`）：没有 `~/.config/moox/moox-cli.key` 就生成一把签名私钥，有就复用；它的公钥在下一步部署控制机时登记；
2. 放行防火墙端口；
3. 控制机先装 Admin、主机网关和 HostAgent（其余主机要向 Admin 要身份材料）；
4. **导入本机备份里的密钥**（在控制机 Admin 起来之后、部署其余主机之前）：本机有 `moox.backup` 就先导入密钥（`SecretMgr.ImportSecrets`，保留原密钥 ID），使部署 `archive-worker` 等组件时能从 Admin 读到 `[archive_object_store]` 等外部密钥；新装与 `--wipe` 重装按密钥 ID 覆盖已有的，没装完时的 `--keep` 续装只补缺、不覆盖用户在管理台改过的（上一轮导入后删掉的会被补回来）；导入不改备份文件，中途失败重跑幂等。不想导入就先把 `moox.backup` 移走（预检 `backup_restore.status` 为 `will_import` 时会导入）；
5. 带 EventBus、Storage 的主机（默认是存储机）；
6. `setup init --stage storage`：业务空间、默认云账号密钥、元数据（控制机上的 Collector 启动时要核对元数据）；
7. 控制机其余组件；
8. 其余主机，因子机排最后；
9. 统一等一次全部组件就绪；
10. **导入本机备份里的告警渠道**（在全部组件就绪之后、完整初始化之前）：本机有 `moox.backup` 就按地址导入告警渠道（`MonitorMgr.ImportNotificationChannels`；新装与重装覆盖同地址的，续装只补还没有的地址）；没有备份则提示去管理台录入；
11. `setup init`：写入默认云账号密钥（只建不改）、检查告警渠道（Monitor 一条都没有且秘密文件填了 `[notification]` 时先写入，仍没有渠道时提醒）、采集计划，并输出管理台及密钥/监控入口地址；
12. `setup start-space` 启动空间，先跑安装后自检（`doctor bootstrap --node <主机>`，逐台核对本机/SSH 事实与 Monitor 总览，失败报 `doctor_failed`），再跑逐空间验收（`setup verify`）；自检与验收通过后在控制机部署根下单独写出完成标记 `install-complete.json`。

- 每台主机的部署做的事：把登记同步到 Admin，预检本机组件的数据格式，目标机按产物包清单下载组件包（下载不了时由这台电脑下载再推送），向控制机要身份材料，
  渲染配置、环境文件和单元文件，装好后按启动顺序重启有变化的组件，写 `version.json`，再等这次装的组件就绪。
  每台主机有一把签名私钥（`<部署根>/secrets/host.key`，本机组件共用）：例行部署不换它，只重新签发主机证书；私钥丢了或和控制机登记的对不上时会自动签发新的。
- **中途失败修好后继续**：重新预检后带 `--keep --yes`（保留已有数据续装），或带 `--wipe <新 digest> --yes`（全部覆盖；控制机没装好，所以沿用之前已写好的备份，不会覆盖它）。

### 已装好系统的保留数据更新（`setup install --keep`）

- 预检的 `options.keep.hosts` 按主机列出组件：`update` 是已部署、这次重新部署的；`install` 是 `moox.toml` 里新加的组件或新主机上的组件；`remove` 是 `moox.toml` 里已经去掉、这次会停掉并删除的。
  `options.keep.moves` 是换了主机的组件：旧主机上停掉删除，新主机上从空数据开始，**数据不迁移**。把它们、`data_format` 结果和 `steps`、`note` 一起给用户确认；`remove`、`moves` 不为空时单独说明。
- 只有 `data_format.can_keep` 为 `true` 时才能选 `--keep`；数据格式变化或未知时会拒绝并列出不兼容组件，改走 `--wipe`。
- 执行步骤与安装顺序相同，但**不做初始化、不导入备份、不启动空间、不验收**：手工停用的任务保持停用，不重建云函数，数据目录（`data/`）与控制机完成标记 `install-complete.json` 都不碰；每台主机只重启二进制或配置有变化的组件，组件按 `moox.toml` 的声明启停（`setup stop` 临时停掉的会被重新拉起）。
- 开了云函数采集时，最后一步（全部组件就绪之后）检查云函数代码包：最新可用包不是这次的版本（发布版本加提交号；本地构建的 `dev-` 版本每次都上传）就上传，Collector 会把函数自动换成新包；这一步失败时报错里带单独上传的命令。
- 新版本带来的业务空间、元数据和内置采集任务不会自动加上。更新结束时输出里有 `builtin_gap` 就是线上还缺的，列给用户看，要用再运行 `$CLI setup init` 补上：只建不改，补的采集任务是停用的，补过会重启一次 Collector，以前删掉的内置任务也会补回来。
  `moox.toml` 里新开了云函数采集（`[scf_plan]`）时也要再运行一次 `setup init`。
  `[scf_plan.cloud_account]` 改了的话保留更新自己会重新渲染配置并重启 Collector；但换了云账号或 COS 桶、地域时要手工跑一次 `$CLI collector function upload`（桶与地域不入库，库里已有这次版本的可用代码包会让检查跳过上传，而它的 COS 路径指向旧桶，建函数会一直失败）。
- 更新后对用户启动的空间跑一次 `setup verify --space-id <空间>` 验收。
- 保留更新或 `setup deploy` 之后过 5 分钟，再跑一次 `moox-cli doctor alerts`：主机证书每 5 分钟巡检一次，刚更新完时 `verify` 通过也可能还没查到。有告警就按 [`monitor-attention.md`](monitor-attention.md) 告诉用户怎么处理。

### 随时手动备份（`setup backup`）

```bash
./bin/moox-cli setup backup                    # 导出全部密钥与告警渠道到 moox.backup（覆盖已有备份）
./bin/moox-cli setup backup --verify           # 写完后读回校验渠道解密并以 overwrite=false 验收密钥导入
```

平时随时可以手动跑一次，防止 Admin 故障起不来时无备份可用。只在控制机是装好的状态时执行：控制机没装完、已清空或连不上时直接拒绝（`backup_not_installed`），不会用不全的内容盖掉之前的好备份。之后完整安装时会导入这份备份。

**分步命令用于修复和日常运维：**

| 命令 | 作用 |
| --- | --- |
| `setup deploy --host <主机> [--component a,b]` | 部署一台主机，或只部署其中几个组件 |
| `setup status [--host <主机>]` | 只读：各主机的版本（`version.json`）和每个组件的服务状态 |
| `setup logs --host <主机> [--component <组件>] [--journal] [--grep <文字>]` | 只读：先看文件日志，没有再看 journald；`--journal` 只看标准输出与标准错误 |
| `setup restart / stop / start-component --host <主机> --component <组件> --yes` | 重启；停掉并不再开机自启；恢复。不带 `--yes` 只预览 |

- `setup stop` 只是临时停：之后的部署按 `moox.toml` 的声明把它重新拉起。要长期停用写进 `[deployments_disabled]`，部署结果里是 `disabled`。
- 只部署个别组件时，如果服务目录变了，这台主机的主机网关会一起升级并重启（路由是网关按内嵌的服务目录算的）。
- 手工调过的组件配置写在 `moox.toml` 的 `[overrides."<组件>"."<配置文件名>"]` 里，每行是 `"键路径" = 值`，部署渲染之后逐项覆盖，重新部署不会丢；
  键路径不存在会报错。例如因子引擎的回看根数与内存上限（`moox-factor-engine tune` 给出建议值）：

  ```toml
  [overrides."factor-engine"."engine.yaml"]
  "window.lookback" = 50000
  "compute.max_memory" = "8GiB"
  ```

## 5. 初始化

启用 SCF 采集（`[scf_plan] enabled = true`）时，先按 `references/private-network.md` 为每个采集地域配置同地域的入口主机（`external_entry = true`）与 VPC。

`setup install` 已经包含初始化；单独运行时：`setup init --stage storage` 写入默认云账号密钥（`tencent-default`，只建不改）并把业务空间与元数据导入 Storage（数据集建好即为 active，不需要另外激活）；
不带 `--stage` 的 `setup init` 在全部组件装好后运行，依次完成防火墙核对、默认云账号密钥写入、告警渠道检查（Monitor 一条都没有且配置页填了初始渠道时写入，仍为空时提醒）、采集计划、登录与元数据核对，并输出管理台入口地址（`console.url`、`console.secrets_url`、`console.monitor_url`），已经做过的不会重复写入。`setup init` 会用秘密文件里的管理员账号密码核对登录；管理员以秘密文件为准，部署控制机时已按它覆盖线上，所以重装时配置页填的新密码不用另外改。不重新部署时要改线上密码，用 `setup set-password` 两端同步。
因子任务和默认策略在 `setup start-space` 里按空间导入。

管理台用内部证书。信任要用户批准，不阻塞安装。安装结束时先检查，再按平台处理（已内嵌 macOS / Linux / Windows 信任安装脚本，无需依赖产物包或源码目录）：

- **先检查**：`"$MOOX_CLI" setup trust-browser --check` 用这台电脑的系统信任库和管理台 `:9527` 做一次 HTTPS 握手，不改任何东西、不连 SSH。`status` 为 `trusted` 时 Chrome、Edge、Safari 打开不会提示不安全，不用再装；`untrusted` 时按下面安装；`unreachable` 是连不上管理台，先查管理台和网络。

- **Windows、macOS**：Agent 直接运行 `"$MOOX_CLI" setup trust-browser`。运行前先告诉用户“马上会弹出系统确认框，Windows 点‘是’；macOS 可能连续弹两次密码框，都输这台电脑管理员账号的密码”。确认框由用户自己点，Agent 不代点、不代输密码。Windows 装进当前用户的受信任根证书库，不要管理员权限；macOS 装进系统钥匙串。用户 3 分钟内没处理或点了取消时命令报 `browser_trust_manual`。
- **自动装不上时**：命令报 `browser_trust_manual` 时（Windows 非交互会话里证书库拒绝导入、确认框被取消或 3 分钟内没处理、Linux 没有终端），这是系统的安全机制，不是故障，**不要绕过、不要换别的办法替用户导入**：把错误里的分步说明原样转述给用户（第 1 步怎么打开 PowerShell 或终端、第 2 步要粘贴的命令、第 3 步要点什么或输什么；命令里的证书路径与管理台地址取自用户自己的配置，照抄不改），请用户做完后回来说一声，再运行 `setup trust-browser --check` 确认是 `trusted`。转述示例（Windows）：

  > 这一步我没法替你完成：当前会话不能弹出 Windows 的确认框，证书库拒绝在这种环境下导入受信任根证书，这是 Windows 的安全机制。请你手动做一次：
  > 第 1 步：按 Win + R，输入 powershell，回车（普通窗口，不需要管理员）。
  > 第 2 步：粘贴这条命令并回车：`Import-Certificate -FilePath '<错误里的证书路径>' -CertStoreLocation Cert:\CurrentUser\Root`
  > 第 3 步：弹出「安全警告」时点「是」。
  > 做完告诉我，我用只读检查确认已经信任，再帮你打开管理台。证书只装到当前用户的信任库，不影响其他用户。

- **Linux（含 WSL）**：要 sudo，提醒用户在自己的交互式终端运行同一条命令，或用下方底层命令。WSL 里装的是 Linux 的信任库，Windows 浏览器要在 Windows 侧另装。

不要替用户清理钥匙串里的这张证书。

```bash
# 推荐（macOS / Linux / Windows 全平台通用，内置指纹与单证书校验）：
"$MOOX_CLI" setup trust-browser

# macOS 系统信任库底层命令：
sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain ~/.moox/certs/moox-ca-<管理台地址>.crt
# Linux（Debian / Ubuntu）系统信任库底层命令：
sudo cp ~/.moox/certs/moox-ca-<管理台地址>.crt /usr/local/share/ca-certificates/moox-ca.crt && sudo update-ca-certificates
# Linux（RHEL / Fedora）系统信任库底层命令：
sudo cp ~/.moox/certs/moox-ca-<管理台地址>.crt /etc/pki/ca-trust/source/anchors/moox-ca.crt && sudo update-ca-trust
```

Windows PowerShell 下也可直接导入当前用户根证书库：`Import-Certificate -FilePath "$HOME\.moox\certs\moox-ca-<管理台地址>.crt" -CertStoreLocation Cert:\CurrentUser\Root`。

不做时管理台能打开，但浏览器有安全提示；其他设备从登录页下载根证书。

采集或计划有问题时，不要删任务、不要用 `host exec` 改数据库、不要用维护者脚本。先看 `collector status --space-id <空间>` 和 `setup verify` 给出的原因，走不通就停下来汇报。重启单个组件用 `setup restart`，不用重新部署整台主机。

## 6. 验收与交付

1. `./bin/moox-cli doctor alerts --format text`：看有没有要处理的系统告警。新对象一开始会有“尚未上报 / 尚无成功运行”，等一两个周期再看；长时间不消的按 [`monitor-attention.md`](monitor-attention.md) 排查，处理不了的如实告诉用户。
2. `./bin/moox-cli setup trust-browser --check`：确认这台电脑打开管理台不会提示不安全；不是 `trusted` 就按第 5 节装证书，装完再查一次，交付前要么是 `trusted`，要么已把手工命令交给用户。
3. `./bin/moox-cli collector status --space-id crypto`：各数据集 `level: ok`。
   新数据集第一次接入时 Collector 自动补历史（`collector status` 的“历史补齐”显示进度与预计剩余时间）：补齐期间因子任务显示“历史补齐中”、不计算，策略不下单，监控显示“待生效”，都不是故障，补齐结束自动放行；
   `setup verify` 把补历史中的因子任务算通过，因子检查的 `detail` 写“因子任务 … 补历史中，下游待生效”，交付时如实告诉用户这些任务要等补齐结束才开始计算；
   不想等用 `moox-cli collector history-seed skip --space-id <空间>`。美股、港股几十分钟，A 股、crypto 要几小时。要加快 crypto：在 `moox.toml` 给 crypto 配几个境外 public 地域（见 `moox.toml.example`）。
   **有交易时段的空间（stockcn、stockhk、stockus）自动放行只接上后续的实时期数**：因子任务从放行后的第一根实时 K 线起连续计算，补进来的那段历史要用补算作业才会算。
   `setup install` 的最终输出里带 `recalc`（按空间给出，例如 `{"stockcn": "submitted"}`）：`submitted` 表示补算已经提交（进度看 `moox-cli factor recalc list --space-id <空间> --task-id <任务>`）；
   `waiting` 表示补历史还没结束，`start_notes` 里逐条写了待办——**补齐结束后重跑一次 `moox-cli setup start-space --space-id <空间>`** 即可（不用填参数），这一步要交付给用户。
   crypto 是 7×24 的市场，不需要补算。
4. 把 `setup install` / `setup init` 输出的管理台入口地址交给用户：
   - 管理台首页：`https://<管理台地址>:9527`（告知管理员用户名，密码在用户自己填的配置里）；
   - 交易所密钥录入：`https://<管理台地址>:9527/#/settings/secrets`。**只看模拟盘可以先不填**，要实盘交易时再在「系统设置 › 密钥管理」新增；币安只读 Key 可选，只用于现货下架检测，不配只有一条 warning。装完实盘/测试网密钥后可用「测试连接」或 `moox-cli trade inspect-credential` 检测；
   - 告警通知渠道：`https://<管理台地址>:9527/#/ops/monitor`（配置页填过的已在 `setup init` 写入，输出里 `notification.seeded` 为 true；没填的在「资源与运维 › 监控告警」的“消息通知设置”添加，如果输出里带了未配置告警渠道的提醒，明确告知用户在补上之前故障不会推到群里）；
   - 同时说明默认已经在跑的内容：用户选的空间（crypto 是币安现货与合约 1m K 线采集；有因子机时还有因子任务和默认示例策略，合约 1m 双均线，观察实例，不投递；部署了 Trade 时还有挂“默认合约模拟组合”的 5m 双均线实例，这个组合下面有 OKX、币安两个合约模拟子账户，各 5 万 USDT、2 倍杠杆；OKX 有的币先进 OKX，OKX 没有的进币安。A 股、港股、美股部署了 Trade 时示例挂各自的默认模拟组合。挂模拟组合的示例新建后直接在模拟账户里按目标下单，补历史放行后开始，不碰实盘）。以 `setup verify` 的结果为准，没验收通过不要说已经在跑。
5. 列出还没做、需要用户决定的事：长历史导入（[`initial-import.md`](initial-import.md)）、自定义因子（[`factor-dsl.md`](factor-dsl.md)）、自定义策略。

## 保留数据与换电脑

要保留线上数据时不卸载，用 `setup install --keep`（先不带 `--yes` 看预检与数据格式比对结果）。

换了电脑时，从原电脑拷过来三样东西：`moox.toml`、`moox.secrets.toml`（默认均在原电脑 `~/.config/moox/`，放到新电脑 `~/.config/moox/` 即可），以及解密秘密文件的密钥（在原电脑的系统钥匙串里，没有钥匙串的机器在 `~/.config/moox/config.key`）。
系统不再把配置备份到管理台；原电脑已经找不回这两份文件时，只能用 `config init` 重新生成，再按“装过时：先跑预检，再问用户保留还是覆盖”处理。如实告诉用户：

- `setup validate`、`setup status`、`setup logs`、`setup firewall` 这类只靠 SSH、云密钥的命令，拷过来就能用（SSH 密钥路径要重新核对）。
- 经网关调用的命令（`doctor`、`collector`、`factor`、`trade` 等）和其余主机的 `setup deploy` 要这台电脑有操作员身份。新电脑上只需执行一步（先问用户）：
  1. `"$MOOX_CLI" setup operator --register`：在这台电脑生成 `moox-cli` 的签名私钥，经 SSH 把公钥登记到控制机，并同步取回与校验控制机根证书（写入 `~/.config/moox/gateway-bootstrap.json` 与 `moox-ca.crt`，无需手工下载 `moox-bundle` 即可直接访问直达主机与经控制机中转的只出站因子机/归档机）。它**替换**原来登记的公钥，原来那台电脑随即不能再用，两台电脑不能同时用。约 10 秒后各主机网关生效。
  2. 新电脑后续需要组件重新部署或升级时，直接运行 `"$MOOX_CLI" setup deploy` / `setup install --keep`，正式版 CLI 会自动按需拉取并缓存同版本 `moox-bundle`。
- 这一步和 `setup status` 都要先解开 `moox.secrets.toml`：没带解密密钥会报“这台电脑上没有解密秘密文件的密钥”，把原电脑的密钥带过来即可，不要重新生成密钥覆盖。
- 身份目录（默认 `~/.config/moox`）的路径里不能有符号链接：报 `private material directory must be physical` 时按提示设置环境变量 `export MOOX_OPERATOR_DIR=<实际物理路径>`（或传 `--operator-dir <实际物理路径>`，所有网关命令与 `setup` 子命令均识别该环境变量与标志）。
- 不要手动拷贝、读取或删除 `~/.config/moox` 下的身份文件；遇到 `operator_trust_failed` 需要清理旧根证书记录时，由用户自行在终端执行报错给出的命令。

## 升级到新版本

### 推荐方式（已装 `moox-skill` + 全局 `~/.config/moox/` 配置）

1. 按 [`cli-bootstrap.md`](cli-bootstrap.md) 更新 `moox-skill` 到新版本（或临时设置 `MOOX_CLI_VERSION=v<新版本>` 后 `source "<SKILL_DIR>/find_bin.sh"`），自举脚本自动下载新版本 `moox-cli`；
2. 配置文件始终保存在 `~/.config/moox/`，**无需搬移或拷贝任何配置文件**；直接运行预检与更新（新版本 `moox-cli` 自动按需拉取并校验同版本 `moox-bundle` 到系统缓存）：

```bash
"$MOOX_CLI" setup validate                        # 看各主机现在的版本、组件与数据格式
"$MOOX_CLI" setup install                         # 预检：自动缓存新版 moox-bundle，把数据格式比对、--keep 与 --wipe 给用户确认
"$MOOX_CLI" setup install --keep --yes            # 格式兼容、用户选择保留数据时执行（不要求 --space-id）
"$MOOX_CLI" setup verify --space-id <空间>
```

### 离线/手工目录方式

若使用独立工作目录管理旧配置，可下载新版本的 `moox-bundle` 与同版本 `moox-cli`，在任意目录传 `--file <旧 moox.toml 路径> --source-dir <新 moox-<VER> 目录>`（或将 `moox.toml` 与 `moox.secrets.toml` 拷入新目录），再按上面步骤预检并执行。

- 数据格式变化或未知时，`--keep` 会被拒绝并列出具体组件；让用户确认后改用 `./bin/moox-cli setup install --space-id <空间> --wipe <预检里的 wipe.digest> --yes`（清空前自动备份密钥与告警渠道，装完自动覆盖导入）。
- 只想更新一台主机时用 `setup deploy --host <主机>`（控制机先；始终按保留数据预检，格式变化会拒绝并提示走全部覆盖）。
- 每台主机只重启二进制或配置有变化的组件；整台部署总是带着主机网关，服务目录变化不需要另外处理。
- 保留更新只动程序和配置，数据目录（`data/`）不碰。配置每次部署都从这个版本的模板重新渲染，手工调过的值要写在 `[overrides]` 里才会保留。
- 回滚：用旧版本的产物包目录和 CLI 再部署一遍。数据格式未变的版本可以这样回退；格式变化的版本不行。
- 维护者从源码目录部署见 [`source-deploy.md`](source-deploy.md)。

## 常见问题

| 现象 | 含义 | 处理 |
| --- | --- | --- |
| `linger_required`、`manual_steps_required` | 目标机的部署用户没开 linger | 把报错里的 `sudo loginctl enable-linger <用户>` 交给用户在那台机器上执行，再重跑 |
| `target_prepare_failed` | 目标机上建不了部署目录（上级目录不可写、部署根不属于 SSH 用户或是符号链接） | 把报错里的 `sudo install -d -o <用户> <部署根>` 交给用户执行 |
| `ssh_unreachable`，且是因子机 | 这台电脑和因子机不在同一网络 | 换到同一网络后重新运行 |
| `install_failed` | 目标机上的安装脚本失败，后面是最后一行原因（启动某个服务失败、Storage 元数据库初始化失败等） | 按原因用 `setup logs --host <主机> --component <组件> --journal` 看启动输出；修好后重跑 |
| `not_ready` | 这次装的组件到时限还没就绪，括号里是原因（`readyz 503`、健康端口连不上、服务状态） | 用 `setup logs` 看日志。多半是它依赖的组件还没装（按安装顺序补上）或配置有误；什么都没变就不要反复重试 |
| `control_admin_failed` | 控制机上的 `moox-admin-cli` 执行失败（初始化 Admin、导出身份材料） | 看报错的最后一行；控制机还没装过时先 `setup deploy --host <控制机>` |
| `control_not_ready` | 这台电脑没有记下控制机的根证书指纹 | 全新部署先 `setup deploy --host <控制机>`；换了电脑接管已有集群运行 `setup operator --register`（见“保留数据与换电脑”） |
| `operator_key_missing` | 这台电脑没有 `moox-cli` 的签名私钥 | 全新安装：`setup operator`（`setup install` 会自己做）；已经装好的系统换了电脑：`setup operator --register` |
| `operator_key_mismatch` | 控制机上登记的 `moox-cli` 公钥不是这台电脑的 | 问用户是不是换了电脑；是的话 `setup operator --register`（原电脑随即不能用） |
| `rotate_unsupported` | 对控制机用了 `--rotate-host-key` | 控制机的签名密钥不单独换，按报错的做法 |
| `operator_trust_failed` | 这台电脑上记着另一套部署的控制机根证书（线上清空重装过，CA 变了） | 确认线上确实是重装的之后，按报错删掉 `~/.config/moox` 下列出的两个文件再重跑 |
| `identity_invalid` | 从控制机取回的身份材料校验没通过（主机地址、组件和 Admin 里登记的不一致，或 CA 对不上） | 核对 `moox.toml` 里这台主机的地址和 `[deployments]` 后重跑 `setup deploy --host <主机>`（部署开头会先把 `moox.toml` 的登记写进 Admin） |
| `registry_changed` | `setup deploy` 或 `setup install --keep` 动手前发现 `moox.toml` 与线上的主机、部署登记不一致，没有动任何主机 | 把列出的差异给用户看：是拿错了配置就换回线上在用的那份；确实要改，用户确认后加 `--accept-registry-changes` 重跑。用户本来就要全部覆盖重装时走 `setup install --wipe`，它重建登记、不做这项比对；不要为了绕过这个报错改用 `--wipe`（会清空数据） |
| `registry_unreadable` | 动手前读不到线上登记（Admin 或网关没起来、这台电脑不是登记的操作员），没法比对 | 先按原因恢复访问（换了电脑运行 `setup operator --register`，先问用户）；控制机本身坏了要重新部署、或首次安装时 Admin 没起来要续装时，确认 `moox.toml` 就是线上在用的那份后加 `--accept-registry-changes` |
| `component_not_on_host` | `--component` 写的组件不在这台主机上 | 按报错列出的组件改 |
| `binary_dir_required`、`binary_missing` | 在源码目录里部署，没给或缺编译好的 Linux 二进制 | 用户安装应在产物包目录里运行；维护者见 [`source-deploy.md`](source-deploy.md) |
| `version_invalid` | 目标机的 `version.json` 损坏 | 告诉用户；确认后删掉它重跑（会把全部组件当成有变化重启一遍） |
| `config_invalid: [overrides…]` | `[overrides]` 写错：组件没有这个配置文件，或键路径不存在 | 按报错改 `moox.toml`；键路径以渲染出的配置为准（目标机 `<部署根>/config/<组件>/`） |
| `install_step_failed` | `setup install` 的某一步失败，后面是那一步的原因和单独重跑它的命令 | 按原因处理后重跑对应的 `setup install`（装过时带 `--keep --yes` 或 `--wipe <摘要> --yes`） |
| `doctor_failed` | 安装末尾逐主机自检（`doctor bootstrap --node <主机>`）未通过：本机探查（服务目录、身份、`/healthz`、`/readyz` 等）失败或 Monitor 视角存在未上报、未就绪或严重告警 | 按报错列出的主机和检查项排查，用 `moox-cli doctor bootstrap --node <主机>` 单独复检，修好后重跑 `setup install --space-id <空间> --keep --yes` |
| `install_choice_required`、`install_choice_conflict` | 目标机装过（`incomplete` 或 `installed`）时带 `--yes` 却未明确选 `--keep` / `--wipe`，或两者同时指定 | 先不带 `--yes` 跑 `setup install` 看预检，把结果给用户确认后明确二选一 |
| `data_format_incompatible` | 已有数据组件的格式与新版本不兼容或缺少 `data-format`（格式未知），拒绝保留数据 | 把不兼容组件列表给用户看，确认后走 `setup install --space-id <空间> --wipe <摘要> --yes` |
| `backup_failed` | 清空前自动备份密钥与告警渠道失败，已中止且未清空任何主机 | 先排查 Admin/Monitor 连通性后重试；若旧服务已无法恢复，经用户确认后加 `--no-backup`（本机已有 `moox.backup` 会被沿用，重装时导入） |
| `backup_not_installed` | 手动 `setup backup` 时控制机没装完、已清空或连不上，拒绝写备份 | 装完（或排查好控制机连接）后再备份；本机已有的 `moox.backup` 没有被动过 |
| `backup_invalid`、`backup_key_mismatch` | 本机 `moox.backup` 损坏，或与当前钥匙串解密指纹不符（常见于换电脑后未带原钥匙串密钥），中止清空/恢复 | 切回生成该备份的钥匙串，或在用户确认无需旧备份后移走 `moox.backup` 再重试 |
| `no_backup_requires_wipe` | 单独传了 `--no-backup` 但没有传 `--wipe` | `--no-backup` 只配合 `--wipe` 使用，按实际意图补上 `--wipe` 或去掉 `--no-backup` |
| `unknown_space` | `--space-id` 不在种子 `metadata.yaml` 中，未改动任何主机 | 按报错列出的可选空间（`crypto`、`stockcn`、`stockhk`、`stockus`）改正后重跑 |
| `scf_package_failed` | 初始化上传 SCF 云函数代码包失败 | 按报错提示排查云账号/COS 权限，或单独重跑报错给出的 `collector function upload` 命令 |
| `firewall_incomplete` | 初始化核对腾讯云防火墙规则未全部成功（有跳过或失败项） | 运行 `./bin/moox-cli setup firewall` 预览并排查云账号权限与安全组，确认后加 `--yes` 补齐 |
| `install_complete_marker_failed` | 安装与验收已通过，但往控制机写完成标记 `install-complete.json` 失败 | 检查控制机 SSH 连接与部署根权限后重跑 `setup install --keep --yes` |
| `update_core_missing` | 已装好系统出现控制机或存储机缺少 `version.json`，拒绝只做保留更新 | 排查该主机或改走 `--wipe` 全部覆盖 |
| `keep_not_needed` | 目标机没装过却带了 `--keep` | 去掉 `--keep` 直接运行 `setup install --space-id <空间> --yes` |
| `start_prerequisite_missing` | 安装预检：这个空间既没配 `[scf_plan]` 也没有 collector-stream 与出口代理；启动空间时：走推送的任务缺 collector-stream 或出口代理，走云函数的任务没配 `[scf_plan]` | 告诉用户缺什么，按 `setup validate` 处理 |
| `no_collection_tasks` | 这个空间没有任何 K 线任务，`--space-id` 写错或种子没写入（若空间有任务但全部停用，则会报下面的 `collection_not_started`） | 核对空间，看 `collector task list`；不要手工改数据库 |
| `verify_read_failed` | 到超时还读不到验收数据，组件没起来或连接不通 | 看错误里的组件，用 `setup logs` 查 |
| `browser_trust_manual` | 信任要管理员授权，没有终端或安装失败 | 把错误里的分步说明原样转述给用户（第 5 节有示例），用户做完后 `setup trust-browser --check` 确认；不影响继续安装 |
| `browser_ca_trust_failed` | 从管理台服务器取不回 MooX CA 根证书 | 检查 SSH 和控制机是否已装好（根证书在 `<部署根>/secrets/moox-ca.crt`），用 `setup logs --host <控制机> --component admin` 查 |
| `component_operation_failed` | `setup restart`、`stop`、`start-component` 失败 | 看错误原因；用 `setup logs --journal` 查 |
| `collection_not_started` | 还没运行 `setup start-space`（任务默认停用）；或到超时还没有采集计划、collector-stream 不在线 | 看 `collector status` 给出的原因，不要删任务、不要手工改数据 |
| `monitor_unhealthy` | 到超时 Monitor 还有 critical 问题，报错里列出了主机和组件 | 看 `doctor alerts`，再用 `doctor bootstrap --node <主机>` 经 SSH 看那台主机上组件的本机 `/readyz` 与 Monitor 上报状态（健康端口只听本机，防火墙不放行它）。组件都正常但告警不解除时，检查告警通知渠道：恢复通知发不出去时告警会保持触发 |
| `monitor_unreadable` | 到超时还读不到 Monitor | 用 `setup logs --host <控制机> --component monitor` 查 Monitor |
| `kline_not_arrived` | 到超时还没有 K 线，或缺失超过 5% | 看 `collector status` 和 `setup logs --host <交易机> --component collector-stream` |
| `factor_not_advancing` | 启用的 1m 因子任务没有前进，或最近一期失败（源数据集补历史中的任务不算，它们按通过记、说明里写“补历史中，下游待生效”） | 看 `factor status` 和 `setup logs --host <因子机> --component factor-engine` |
| `strategy_not_running` | 启用的策略实例没有运行会话 | 看 `strategy instance show` 和 `setup logs --host <控制机> --component strategy` |
| `admin_not_ready` | 这台电脑没有 `moox-cli` 的签名私钥 | 同 `operator_key_missing` |
| `logs_failed` | 读不到目标机的日志 | 检查 SSH 连接；读不到就向用户说明，不要上机 |
| `wipe_scope_changed` | 清空范围和预览不一致，没有清空任何主机 | 重新预览并确认 |
| `wipe_incomplete`、`deployment_wipe_failed` | 清空没做完 | 重新运行 `setup wipe` 接着清，清完才能安装 |
| `wipe_not_needed` | 目标机没装过却带了 `--wipe` | 去掉 `--wipe` 再运行 |
| `functions_unread`、`functions_delete_failed` | `--clean-functions` 读不了某个地域，或没有删完 | 检查云账号权限后重跑 |
| `bundle_incomplete` | 产物包清单里没有某个组件的包 | 重新下载产物包 |
| `bundle_version_mismatch` | 产物包和 moox-cli 不是同一版本 | 下载同一版本的 CLI 和产物包 |
| `target_arch_unsupported` | 发布只有 linux/amd64，目标机架构不同 | 换 amd64 主机 |
| `no_download_source`、`download_failed` | 目标机和这台电脑都下载不了组件包 | 检查网络后重跑同一条命令，已下载的不会重下 |
| `REMOTE HOST IDENTIFICATION HAS CHANGED` | 系统 `known_hosts` 有旧记录，或机器确实换了 | 先跑 `setup validate`，通过说明 MooX 记录的指纹没变；不自己删记录，向用户说明 |
| `host_key_unknown` | 某台服务器的主机指纹没确认（例如后来新加的主机） | 请用户经可信渠道（腾讯云控制台登录该机执行 `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub`）核对指纹后，执行 `setup trust-host --host <主机ID> --fingerprint <指纹>` |
| `ssh_auth_failed` | 免密登录没开通或公钥被删 | 让用户在终端执行 `ssh-copy-id -i ~/.ssh/moox_ed25519.pub -p <端口> <用户>@<地址>` |
| 腾讯云接口报权限不足 | 子用户缺策略 | 核对子用户的 5 个预设策略 |
| `setup start-space` 报某个因子任务的源数据集不存在 | 该任务指向还没创建的采集数据集 | 先建采集任务；默认任务在 `config/setup/factor-tasks.yaml`，自己的任务用 `factor task apply --file` |
| 产物包只有 linux/amd64 | ARM 服务器暂不支持 | 换 x86_64 服务器 |
