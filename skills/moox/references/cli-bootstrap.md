# 多平台 CLI 自举与统一调用（`find_bin.sh` / `find_bin.ps1`）

MooX Skill 需要同时运行在 macOS（Apple Silicon / Intel）、Linux（x86_64 / ARM64，含 WSL 与容器）和 Windows（Git Bash / PowerShell）等多种宿主平台上。不要在跨平台或共享目录中硬编码单一平台的 `./bin/moox-cli`，而是通过 Skill 根目录自带的自举脚本按当前系统与架构自动选择对应的二进制。

## 0. 从 CNB 下载与安装独立 Skill 包（无需下载整套部署包）

CNB Releases（`https://cnb.cool/mooyang-code/moox/-/releases`，GitHub Releases 同步托管）同时存放两类互补产物：

- **轻量独立 Skill 包** `moox-skill_<VER>.tar.gz` / `moox-skill_<VER>.zip`：跨平台纯文档与自举脚本包（顶层目录为 `moox/`，**不含任何编译二进制或私密配置**），解压到所用 Agent 的 Skills 目录即可（各 Agent 路径不同，见下文）；
- **多平台命令行二进制包** `moox-cli_<VER>_<os>_<arch>.tar.gz`（Windows 为 `.zip`）：首次加载 `moox/find_bin.sh`（或 `moox\find_bin.ps1`）时，自举脚本会**默认优先从 CNB** 自动下载当前宿主平台匹配的 `moox-cli` 并强制校验 `SHA256SUMS`（CNB 不可达时自动回退 GitHub）。

> **一套独立 Skill 包覆盖全生命周期**：安装轻量 `moox-skill_<VER>` 包后，不仅能直接做日常集群管理、行情/因子/日志查询、因子与策略离线编写试算（`factor local`）和新电脑接管，**首次安装部署与版本升级也无需手动下载解压 `moox-bundle`**：`config init` 默认把配置保存在本机全局 `~/.config/moox/`，所有 CLI 命令在任意目录下自动查找配置；执行 `setup install` / `setup deploy` / `setup init` / `setup start-space` 时，正式版 `moox-cli` 会按版本号自动从 CNB/GitHub 拉取并校验同版本 `moox-bundle_<VER>_linux_amd64.tar.gz` 缓存至系统缓存目录（仅在完全离线环境或维护者从源码部署时才需要显式传 `--source-dir`，见 [`install.md`](install.md)）。

### 先确定 Skills 目录

下面两段安装脚本都要先填 Skills 目录（绝对路径），Skill 会装到它下面的 `moox/`。各 Agent 的目录不一样，**没有默认值**：由 Agent 执行时填它自己加载 Skill 的目录，不确定就问用户。例如 Claude Code 是 `~/.claude/skills`，Codex 是 `~/.codex/skills`。手工安装且不给 Agent 使用时（比如只在 WSL 里跑命令），填任意目录即可。

### macOS / Linux / WSL 一键从 CNB 安装独立 Skill 并完成 CLI 自举

```bash
VER=v0.0.12
SKILLS_DIR=""   # 必填：当前 Agent 的 Skills 目录（绝对路径，可用 "$HOME/..."）
(
  set -euo pipefail
  case "${SKILLS_DIR}" in /*) ;; *) echo "请先把 SKILLS_DIR 设为当前 Agent 的 Skills 目录（绝对路径）" >&2; exit 1 ;; esac
  CNB="https://cnb.cool/mooyang-code/moox/-/releases/download/${VER}"
  GITHUB="https://github.com/mooyang-code/moox/releases/download/${VER}"
  ARCHIVE="moox-skill_${VER}.tar.gz"
  TMP_SKILL="$(mktemp -d "${TMPDIR:-/tmp}/moox-skill.XXXXXX")"
  trap 'rm -rf "${TMP_SKILL}"' EXIT
  (curl -fsSL --connect-timeout 10 --retry 2 -o "${TMP_SKILL}/${ARCHIVE}" "${CNB}/${ARCHIVE}" \
    && curl -fsSL --connect-timeout 10 --retry 2 -o "${TMP_SKILL}/SHA256SUMS" "${CNB}/SHA256SUMS") \
    || (curl -fsSL --connect-timeout 10 --retry 2 -o "${TMP_SKILL}/${ARCHIVE}" "${GITHUB}/${ARCHIVE}" \
    && curl -fsSL --connect-timeout 10 --retry 2 -o "${TMP_SKILL}/SHA256SUMS" "${GITHUB}/SHA256SUMS")
  EXPECTED="$(LC_ALL=C awk -v f="${ARCHIVE}" '{sub(/\r$/, ""); if ($1 ~ /^[0-9a-fA-F]{64}$/ && ($2 == f || $2 == ("*" f))) {print tolower($1); exit}}' "${TMP_SKILL}/SHA256SUMS")"
  [ -n "${EXPECTED}" ] || { echo "SHA256SUMS 中未找到 ${ARCHIVE}" >&2; exit 1; }
  if command -v shasum >/dev/null 2>&1; then
    ACTUAL="$(LC_ALL=C shasum -a 256 "${TMP_SKILL}/${ARCHIVE}" | LC_ALL=C awk '{print tolower($1)}')"
  else
    ACTUAL="$(LC_ALL=C sha256sum "${TMP_SKILL}/${ARCHIVE}" | LC_ALL=C awk '{print tolower($1)}')"
  fi
  [ "${ACTUAL}" = "${EXPECTED}" ] || { echo "${ARCHIVE} SHA-256 校验失败" >&2; exit 1; }
  mkdir -p "${TMP_SKILL}/unpack" "${SKILLS_DIR}"
  tar -xzf "${TMP_SKILL}/${ARCHIVE}" -C "${TMP_SKILL}/unpack"
  [ -f "${TMP_SKILL}/unpack/moox/find_bin.sh" ] || { echo "安装包结构异常" >&2; exit 1; }
  STAGE_DEST="${SKILLS_DIR}/.moox-stage.$$"
  rm -rf "${STAGE_DEST}"
  cp -R "${TMP_SKILL}/unpack/moox" "${STAGE_DEST}"
  rm -rf "${SKILLS_DIR}/moox"
  mv "${STAGE_DEST}" "${SKILLS_DIR}/moox"
) && source "${SKILLS_DIR}/moox/find_bin.sh" && "$MOOX_CLI" --version
```

### Windows PowerShell 从 CNB 安装独立 Skill

```powershell
$Ver = "v0.0.12"
$SkillsDir = ""   # 必填：当前 Agent 的 Skills 目录（绝对路径）
& {
  param([string]$TargetVer, [string]$SkillsRoot)
  $ErrorActionPreference = "Stop"
  if (-not $SkillsRoot -or -not [System.IO.Path]::IsPathRooted($SkillsRoot)) {
    throw "请先把 `$SkillsDir 设为当前 Agent 的 Skills 目录（绝对路径）"
  }
  $ProgressPreference = "SilentlyContinue"
  try { [System.Net.ServicePointManager]::SecurityProtocol = [System.Net.ServicePointManager]::SecurityProtocol -bor [System.Net.SecurityProtocolType]::Tls12 } catch {}
  $Archive = "moox-skill_$TargetVer.zip"
  $Bases = @(
    "https://cnb.cool/mooyang-code/moox/-/releases/download/$TargetVer",
    "https://github.com/mooyang-code/moox/releases/download/$TargetVer"
  )
  $Tmp = Join-Path ([System.IO.Path]::GetTempPath()) ("moox-skill-" + [guid]::NewGuid().ToString("N"))
  New-Item -ItemType Directory -Force -Path $Tmp | Out-Null
  try {
    $ZipPath = Join-Path $Tmp $Archive
    $SumsPath = Join-Path $Tmp "SHA256SUMS"
    $Downloaded = $false
    foreach ($Base in $Bases) {
      try {
        Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri "$Base/$Archive" -OutFile $ZipPath
        Invoke-WebRequest -UseBasicParsing -TimeoutSec 30 -Uri "$Base/SHA256SUMS" -OutFile $SumsPath
        $Downloaded = $true
        break
      } catch {}
    }
    if (-not $Downloaded) { throw "从 CNB 与 GitHub 下载 $Archive 均失败" }
    $Expected = ""
    foreach ($Line in Get-Content -LiteralPath $SumsPath -Encoding UTF8) {
      if ($Line -match '^\s*([0-9a-fA-F]{64})\s+\*?(.+?)\s*$' -and $Matches[2] -eq $Archive) {
        $Expected = $Matches[1].ToLowerInvariant()
        break
      }
    }
    if (-not $Expected) { throw "SHA256SUMS 中未找到 $Archive" }
    $Actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $ZipPath).Hash.ToLowerInvariant()
    if ($Actual -ne $Expected) { throw "$Archive SHA-256 校验失败" }
    $UnpackDir = Join-Path $Tmp "unpack"
    Expand-Archive -LiteralPath $ZipPath -DestinationPath $UnpackDir -Force
    $StagedSkill = Join-Path $UnpackDir "moox"
    if (-not (Test-Path -LiteralPath (Join-Path $StagedSkill "find_bin.ps1") -PathType Leaf)) { throw "安装包结构异常" }
    New-Item -ItemType Directory -Force -Path $SkillsRoot | Out-Null
    $DestSkill = Join-Path $SkillsRoot "moox"
    # 先在目标同盘符目录内暂存拷贝（免疫 %TEMP% 与 $HOME 跨盘符），再安全摘除旧软链/Junction 或旧目录后原子切换
    $StageDest = Join-Path $SkillsRoot (".moox-stage-" + [guid]::NewGuid().ToString("N"))
    try {
      Copy-Item -LiteralPath $StagedSkill -Destination $StageDest -Recurse -Force
      $Existing = Get-Item -LiteralPath $DestSkill -Force -ErrorAction SilentlyContinue
      if ($null -ne $Existing) {
        if ($Existing.Attributes -band [System.IO.FileAttributes]::ReparsePoint) {
          $Existing.Delete()
        } else {
          Remove-Item -Recurse -Force -LiteralPath $DestSkill
        }
      }
      Move-Item -LiteralPath $StageDest -Destination $DestSkill -Force
    } finally {
      if (Test-Path -LiteralPath $StageDest) {
        try { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath $StageDest } catch {}
      }
    }
    . (Join-Path $DestSkill "find_bin.ps1")
    & $env:MOOX_CLI --version
  } finally {
    try { Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath $Tmp } catch {}
  }
} $Ver $SkillsDir
```

## 1. 支持的平台矩阵

与发布产物 `scripts/release/build-release.sh` 保持一致，覆盖全部 5 个平台：

| 平台标识（`$MOOX_PLATFORM`） | 典型宿主 | 带后缀二进制文件名 | 发布压缩包 | 支持范围 |
| --- | --- | --- | --- | --- |
| `darwin-arm64` | macOS Apple Silicon（M1/M2/M3/M4） | `moox-cli-darwin-arm64` | `moox-cli_<VER>_darwin_arm64.tar.gz` | 全功能（安装/部署/运维/查询） |
| `darwin-amd64` | macOS Intel（x86_64） | `moox-cli-darwin-amd64` | `moox-cli_<VER>_darwin_amd64.tar.gz` | 全功能 |
| `linux-amd64` | Linux x86_64 / Windows WSL2 | `moox-cli-linux-amd64` | `moox-cli_<VER>_linux_amd64.tar.gz` | 全功能 |
| `linux-arm64` | Linux ARM64（aarch64 / 64 位 armv8） | `moox-cli-linux-arm64` | `moox-cli_<VER>_linux_arm64.tar.gz` | 全功能 |
| `windows-amd64` | Windows x86_64（Git Bash / PowerShell） | `moox-cli-windows-amd64.exe` | `moox-cli_<VER>_windows_amd64.zip` | 全功能（原生安装部署尚未经真机验收） |

## 2. 标准调用方式

### macOS / Linux / WSL / Git Bash（`bash` 与 `zsh` 均兼容）

在每个新 Shell 会话开头通过绝对路径 `source` 一次 `<SKILL_DIR>/find_bin.sh`（`<SKILL_DIR>` 是本 `SKILL.md` 所在的目录）：

```bash
source "/abs/path/to/skills/moox/find_bin.sh"
"$MOOX_CLI" setup status          # $BIN 与 $MOOX_CLI 等价
```

也可封装为统一的调用函数，方便在长流程中复用：

```bash
MOOX_SKILL_INSTALL="/abs/path/to/skills/moox"

run_moox() {
  if [ -z "${MOOX_CLI:-}" ] || [ ! -x "${MOOX_CLI:-}" ]; then
    source "${MOOX_SKILL_INSTALL}/find_bin.sh" || return 1
  fi
  "$MOOX_CLI" "$@"
}

run_moox setup validate --file ./moox.toml
run_moox doctor alerts --format text
```

- 禁止直接运行 `bash find_bin.sh`（子进程不会把环境变量导回当前 shell）；若只需在子脚本里拿二进制绝对路径，使用 `--print` 模式：
  ```bash
  CLI="$(bash "/abs/path/to/skills/moox/find_bin.sh" --print)"
  ```
- 加载后会导出以下变量，且自动清理所有内部临时函数与变量，不污染调用方 shell：
  - `MOOX_CLI` / `BIN`：当前平台可用 `moox-cli` 的绝对路径；
  - `MOOX_SKILL_DIR` / `SKILL_DIR`：Skill 根目录绝对路径；
  - `MOOX_PLATFORM` / `MOOX_OS` / `MOOX_ARCH`：规范化后的平台标识（如 `darwin-arm64`）。

### Windows 原生 PowerShell

```powershell
. "C:\path\to\skills\moox\find_bin.ps1"
& $env:MOOX_CLI doctor alerts --format text
```

> **Windows 运维提示**：`setup install`、`setup deploy`、`setup wipe`、`host exec` 等命令直接在 PowerShell 里运行，不需要 WSL，步骤见 [`install.md`](install.md) 的“Windows 用户”一节。

## 3. 二进制查找优先级与跨平台防错

`find_bin.sh` 按以下顺序选择二进制：

1. **显式覆盖**：环境变量 `MOOX_CLI_BIN` 指定的文件路径。
2. **精确平台后缀优先**（跨平台共享/挂载目录时不会互踩）：
   - `./bin/moox-cli-<os>-<arch>[.exe]`
   - `<SKILL_DIR>/bin/moox-cli-<os>-<arch>[.exe]`
   - `<SKILL_DIR>/moox-cli-<os>-<arch>[.exe]`
   - `${XDG_CACHE_HOME:-$HOME/.cache}/moox/cli/<VER>/moox-cli-<os>-<arch>[.exe]`
3. **通用名兜底（带二进制魔数头校验）**：
   - `./bin/moox-cli[.exe]` → `<SKILL_DIR>/bin/moox-cli[.exe]` → `<SKILL_DIR>/moox-cli[.exe]` → `PATH` 中的 `moox-cli`。
   - 对所有候选文件均会校验文件非空与二进制原生头（Linux ELF `e_machine`、macOS Mach-O `cputype` / Universal Fat 内部架构 slice、Windows PE `MZ`+`AMD64` 或 `#!` 包装脚本），并核对版本标记（`<bin>.version` 或 `moox-cli --version` 与目标版本一致，防止升级后触发 `bundle_version_mismatch`）。若工作目录是从其他系统拷贝/挂载过来的（例如把 macOS 解压的 `./bin/moox-cli` 挂进 Linux 容器或 WSL），`find_bin.sh` 会自动跳过不兼容文件并在 stderr 提示，避免执行时报 `Exec format error`。
4. **按需自动下载（默认优先 CNB + SHA-256 强制校验）**：
   - 本地未找到可用二进制时，依次从 `MOOX_CLI_VERSION` → `./moox-bundle.json` 的 `release` 字段 → `<SKILL_DIR>/VERSION` 确定版本号；
   - **默认优先从 CNB（`cnb.cool`）下载**当前平台的 `moox-cli_<VER>_<os>_<arch>.tar.gz`（Windows 为 `.zip`）与 `SHA256SUMS`，CNB 不可达或失败时自动回退到 GitHub Releases（海外网络可设 `MOOX_CLI_DOWNLOAD_SOURCE=github` 先走 GitHub），**校验 SHA-256 一致后**原子落盘为带平台后缀的文件名（优先写 `<SKILL_DIR>/bin/`，Skill 目录只读时自动降级缓存到 `~/.cache/moox/cli/<VER>/`）。
5. **独立安装的 Skill 自动更新**：
   - 加载 `find_bin.sh` / `find_bin.ps1` 时先查 CNB 最新正式版的 `SHA256SUMS`（超时约 5 秒），远端版本号缓存在 `bin/.latest-version`，3 小时内不再查询（删掉它可立即重查）；版本比本地高就下载 `moox-skill_<版本>` 包、校验 SHA-256 后覆盖更新（`bin/` 保留），再按新版本下载 `moox-cli`。检查或更新失败时沿用现有版本。
   - 只对发布包解压出来的安装生效（包内带 `RELEASE_PACKAGE` 标记）：源码仓库和部署产物包里的 Skill 不更新。设了 `MOOX_CLI_VERSION`、`MOOX_CLI_BIN`、`MOOX_CLI_NO_DOWNLOAD=1`，或当前目录有 `moox-bundle.json` 时也不更新。
   - 更新只换本机的 Skill 和命令行，服务器上部署的版本不变；新版命令行操作旧版服务端可能不兼容，要升级服务端时按 [`install.md`](install.md) 运行 `setup install --keep`（先不带 `--yes` 看预检，用户确认后再执行），或用 `MOOX_SKILL_AUTO_UPDATE=0` 关闭自动更新。
6. **自动修复权限与 macOS Gatekeeper**：
   - 非 Windows 平台自动执行 `chmod +x`（同目录其他平台二进制顺带补 `+x`）；
   - macOS 下自动清除浏览器下载可能附带的 `com.apple.quarantine` 扩展属性。

## 4. 常用环境变量

| 环境变量 | 用途 |
| --- | --- |
| `MOOX_CLI_BIN` | 显式指定要使用的 `moox-cli` 路径（跳过自动探测与下载） |
| `MOOX_CLI_VERSION` | 覆盖自动下载版本号（格式 `vX.Y.Z`） |
| `MOOX_CLI_NO_DOWNLOAD=1` | 禁止自动联网下载（离线环境或仅本地探测时使用） |
| `MOOX_CLI_DOWNLOAD_SOURCE` | 下载源策略：`cnb`（默认，CNB 下载失败才用 GitHub）或 `github`（先 GitHub 后 CNB） |
| `MOOX_CLI_DOWNLOAD_BASE_URL` | 指定自定义镜像基准 URL（例如内网静态文件服务，目录内含归档包与 `SHA256SUMS`；`setup` 自动拉取 `moox-bundle` 时同样遵循） |
| `MOOX_SKILL_AUTO_UPDATE=0` | 关闭独立 Skill 的自动更新 |
| `MOOX_SKILL_UPDATE_BASE_URL` | 自动更新使用的 Releases 基准 URL（默认 CNB；设了 `MOOX_CLI_DOWNLOAD_BASE_URL` 而没设它时不自动更新） |
| `MOOX_CONFIG` | 全局指定 `moox.toml` 路径（优先级高于 `./moox.toml` 与 `~/.config/moox/moox.toml`，低于显式 `--file`） |
| `MOOX_BUNDLE_CACHE_DIR` | 覆盖 `moox-bundle` 自动缓存目录（默认 macOS `~/Library/Caches/moox/bundles`，Linux `~/.cache/moox/bundles`） |
| `MOOX_BUNDLE_BASE_URL` | 单独覆盖 `moox-bundle` 下载镜像基准 URL（优先级高于 `MOOX_CLI_DOWNLOAD_BASE_URL`） |
| `MOOX_BUNDLE_NO_DOWNLOAD=1` | 禁止 `setup` 自动联网拉取 `moox-bundle`（`MOOX_CLI_NO_DOWNLOAD=1` 同样生效） |

## 5. 与 Skill 辅助脚本的协作

`scripts/monitor-db-check.sh`、`scripts/factor-expr.sh` 与 `scripts/import_verify.py` 均已内置读取 `$MOOX_CLI` 并在未设置时调用 `MOOX_CLI_NO_DOWNLOAD=1 bash "<SKILL_DIR>/find_bin.sh" --print` 自动定位当前平台的 `moox-cli`（`import_verify.py` 也可显式传入 `--moox-cli "$MOOX_CLI"`）。
