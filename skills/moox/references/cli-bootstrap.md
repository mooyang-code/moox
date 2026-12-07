# 多平台 CLI 自举与统一调用（`find_bin.sh` / `find_bin.ps1`）

MooX Skill 需要同时运行在 macOS（Apple Silicon / Intel）、Linux（x86_64 / ARM64，含 WSL 与容器）和 Windows（Git Bash / PowerShell）等多种宿主平台上。不要在跨平台或共享目录中硬编码单一平台的 `./bin/moox-cli`，而是通过 Skill 根目录自带的自举脚本按当前系统与架构自动选择对应的二进制。

## 1. 支持的平台矩阵

与发布产物 `scripts/release/build-release.sh` 保持一致，覆盖全部 5 个平台：

| 平台标识（`$MOOX_PLATFORM`） | 典型宿主 | 带后缀二进制文件名 | 发布压缩包 | 支持范围 |
| --- | --- | --- | --- | --- |
| `darwin-arm64` | macOS Apple Silicon（M1/M2/M3/M4） | `moox-cli-darwin-arm64` | `moox-cli_<VER>_darwin_arm64.tar.gz` | 全功能（安装/部署/运维/查询） |
| `darwin-amd64` | macOS Intel（x86_64） | `moox-cli-darwin-amd64` | `moox-cli_<VER>_darwin_amd64.tar.gz` | 全功能 |
| `linux-amd64` | Linux x86_64 / Windows WSL2 | `moox-cli-linux-amd64` | `moox-cli_<VER>_linux_amd64.tar.gz` | 全功能 |
| `linux-arm64` | Linux ARM64（aarch64 / 64 位 armv8） | `moox-cli-linux-arm64` | `moox-cli_<VER>_linux_arm64.tar.gz` | 全功能 |
| `windows-amd64` | Windows x86_64（Git Bash / PowerShell） | `moox-cli-windows-amd64.exe` | `moox-cli_<VER>_windows_amd64.zip` | 仅只读命令；安装/部署/SSH 运维请切到 WSL（`linux-amd64`） |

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

### Windows 原生 PowerShell（仅只读命令）

```powershell
. "C:\path\to\skills\moox\find_bin.ps1"
& $env:MOOX_CLI doctor alerts --format text
```

> **Windows 运维提示**：涉及 `setup install`、`setup deploy`、`setup wipe`、`host exec` 等需要 Unix SSH/systemd 交互的命令时，请在 **WSL（Windows Subsystem for Linux）** 中使用 `find_bin.sh`（自动识别为 `linux-amd64`）。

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
4. **按需自动下载（含 SHA-256 强制校验）**：
   - 本地未找到可用二进制时，依次从 `MOOX_CLI_VERSION` → `./moox-bundle.json` 的 `release` 字段 → `<SKILL_DIR>/VERSION` 确定版本号；
   - 自动对 `github.com` 与 `cnb.cool` 测速选快源（与 [`install.md`](install.md) 规则一致，失败自动切备用源），下载当前平台的 `moox-cli_<VER>_<os>_<arch>.tar.gz`（Windows 为 `.zip`）与 `SHA256SUMS`，**校验 SHA-256 一致后**原子落盘为带平台后缀的文件名（优先写 `<SKILL_DIR>/bin/`，Skill 目录只读时自动降级缓存到 `~/.cache/moox/cli/<VER>/`）。
5. **自动修复权限与 macOS Gatekeeper**：
   - 非 Windows 平台自动执行 `chmod +x`（同目录其他平台二进制顺带补 `+x`）；
   - macOS 下自动清除浏览器下载可能附带的 `com.apple.quarantine` 扩展属性。

## 4. 常用环境变量

| 环境变量 | 用途 |
| --- | --- |
| `MOOX_CLI_BIN` | 显式指定要使用的 `moox-cli` 路径（跳过自动探测与下载） |
| `MOOX_CLI_VERSION` | 覆盖自动下载版本号（格式 `vX.Y.Z`） |
| `MOOX_CLI_NO_DOWNLOAD=1` | 禁止自动联网下载（离线环境或仅本地探测时使用） |
| `MOOX_CLI_DOWNLOAD_SOURCE` | 强制优先源：`github` 或 `cnb`（主源失败时仍自动回退另一源） |
| `MOOX_CLI_DOWNLOAD_BASE_URL` | 指定自定义镜像基准 URL（例如内网静态文件服务，目录内含归档包与 `SHA256SUMS`） |

## 5. 与 Skill 辅助脚本的协作

`scripts/monitor-db-check.sh` 与 `scripts/factor-expr.sh` 已内置调用 `MOOX_CLI_NO_DOWNLOAD=1 bash "<SKILL_DIR>/find_bin.sh" --print` 自动定位当前平台的 `moox-cli`；在 `source "<SKILL_DIR>/find_bin.sh"` 之后，它们也会直接复用已导出的 `$MOOX_CLI`。使用 `scripts/import_verify.py` 时直接传入 `--moox-cli "$MOOX_CLI"` 即可。
