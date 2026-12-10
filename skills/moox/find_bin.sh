#!/usr/bin/env bash
# find_bin.sh — 多平台定位（并在需要时按需下载）当前平台对应的 moox-cli，导出 $MOOX_CLI 与 $BIN
#
# 推荐用法（bash / zsh 均兼容）：
#   source "<SKILL_DIR>/find_bin.sh"
#   "$MOOX_CLI" setup status          # $BIN 与 $MOOX_CLI 等价
#
# 子脚本取路径模式（stdout 仅输出二进制绝对路径，诊断信息走 stderr）：
#   CLI="$(bash "<SKILL_DIR>/find_bin.sh" --print)"
#
# 支持平台（与 scripts/release/build-release.sh 发布矩阵一致）：
#   darwin-arm64    macOS Apple Silicon
#   darwin-amd64    macOS Intel
#   linux-amd64     Linux x86_64（含 WSL）
#   linux-arm64     Linux ARM 64 位（aarch64 / arm64 / 64 位 armv8*）
#   windows-amd64   Windows x86_64（Git Bash / MSYS2 / Cygwin；安装部署建议改用 PowerShell）
#
# 可选环境变量：
#   MOOX_CLI_BIN                 显式指定 moox-cli 路径（跳过自动探测）
#   MOOX_CLI_VERSION             覆盖目标版本号 vX.Y.Z（默认依次读 ./moox-bundle.json、$SKILL_DIR/VERSION）
#   MOOX_CLI_NO_DOWNLOAD=1       禁止自动联网下载（离线/脚本模式）
#   MOOX_CLI_DOWNLOAD_SOURCE     下载源策略：cnb（默认，CNB 下载失败才用 GitHub）或 github（先 GitHub 后 CNB）
#   MOOX_CLI_DOWNLOAD_BASE_URL   自定义下载基准 URL（镜像或测试用，末尾无斜杠）
#   MOOX_SKILL_AUTO_UPDATE=0     关闭独立 Skill 的自动更新
#   MOOX_SKILL_UPDATE_BASE_URL   自动更新使用的 Releases 基准 URL（默认 CNB，镜像或测试用）

# 判断运行模式：必须被 source，除非显式传入 --print。
_moox_print_only=0
_moox_is_sourced=0
if [ -n "${BASH_SOURCE[0]:-}" ]; then
  if [ "${BASH_SOURCE[0]}" != "$0" ]; then
    _moox_is_sourced=1
  fi
elif [ -n "${ZSH_VERSION:-}" ]; then
  if eval 'case "${ZSH_EVAL_CONTEXT:-}" in *:file*) true ;; *) false ;; esac' 2>/dev/null; then
    _moox_is_sourced=1
  fi
fi

if [ "$_moox_is_sourced" -eq 0 ]; then
  if [ "${1:-}" = "--print" ]; then
    _moox_print_only=1
  else
    echo "❌ 请通过 source 加载 find_bin.sh（或在脚本里使用 --print）：" >&2
    echo "   source \"/abs/path/to/skills/moox/find_bin.sh\"" >&2
    echo "   \"\$MOOX_CLI\" --help" >&2
    echo "   或仅获取路径：CLI=\"\$(bash \"/abs/path/to/skills/moox/find_bin.sh\" --print)\"" >&2
    unset _moox_print_only _moox_is_sourced 2>/dev/null || true
    return 1 2>/dev/null || exit 1
  fi
fi

# 彻底清理上一次 source 残留的导出变量，避免跨目录/跨会话污染
unset SKILL_DIR MOOX_SKILL_DIR BIN MOOX_CLI MOOX_PLATFORM MOOX_OS MOOX_ARCH 2>/dev/null || true

_moox_cleanup() {
  unset \
    _moox_print_only _moox_is_sourced _moox_self _moox_uname_s_raw _moox_uname_m_raw \
    _moox_uname_s _moox_uname_m _moox_lb _moox_os _moox_arch _moox_platform _moox_ext \
    _moox_archive_ext _moox_bin_name _moox_generic_name _moox_version _moox_ver_err \
    _moox_cache_root _moox_cache_bin _moox_found _moox_cand _moox_path_bin \
    _moox_dest _moox_dest_dir _moox_probe _moox_tmp_dir _moox_archive_name \
    _moox_url_github _moox_url_cnb \
    _moox_base1 _moox_base2 _moox_base _moox_downloaded _moox_expected_sha _moox_actual_sha \
    _moox_extracted _moox_extract_ok _moox_dir \
    _mb_file _mb_os _mb_arch _mb_hex _mb_mach _mb_nfat _mb_idx _mb_off _mb_end _mb_cpu _mb_want \
    _mv _mver_file _mver_target _mver_rec _mver_out _mver_bin \
    _mf_url _mf_out _mf_local _mu_name _mu_want _mu_tmp _mu_base _mu_rel _mu_old _mu_new \
    _mu_stamp _mu_now _mu_last 2>/dev/null || true
  unset -f \
    _moox_cleanup _moox_abort _moox_first_line_trimmed _moox_linux_long_bit _moox_linux_cpuinfo_aarch64 \
    _moox_bin_matches_platform _moox_is_valid_semver _moox_read_version \
    _moox_bin_matches_version _moox_dir_writable _moox_sha256_file \
    _moox_fetch_url _moox_download_cli _moox_version_newer _moox_update_fetch \
    _moox_apply_update _moox_skill_update 2>/dev/null || true
}

_moox_abort() {
  unset SKILL_DIR MOOX_SKILL_DIR BIN MOOX_CLI MOOX_PLATFORM MOOX_OS MOOX_ARCH 2>/dev/null || true
  _moox_cleanup
}

# 读取文件首行并剥离可选的 UTF-8 BOM（\xEF\xBB\xBF）与全部空白符，兼容 Windows 编辑器保存的 VERSION / .version
_moox_first_line_trimmed() {
  LC_ALL=C awk 'NR==1 { sub(/^\357\273\277/, ""); gsub(/[[:space:]]/, ""); print; exit }' "$1" 2>/dev/null || true
}

# ----------------------------------------------------------------------------
# 1. 解析脚本自身绝对路径（兼容 bash / zsh，防御 CDPATH，不允许回落到 cwd）
# ----------------------------------------------------------------------------
_moox_self=""
if [ -n "${BASH_SOURCE[0]:-}" ]; then
  _moox_self="${BASH_SOURCE[0]}"
elif [ -n "${ZSH_VERSION:-}" ]; then
  _moox_self="$(eval 'printf %s "${(%):-%x}"' 2>/dev/null || true)"
fi
[ -z "$_moox_self" ] && _moox_self="$0"

case "$_moox_self" in
  */find_bin.sh|find_bin.sh) ;;
  *)
    echo "❌ 无法解析 find_bin.sh 自身路径（_moox_self='$_moox_self'）" >&2
    _moox_abort; return 1 2>/dev/null || exit 1
    ;;
esac

SKILL_DIR="$(CDPATH="" cd -P -- "$(dirname -- "$_moox_self")" 2>/dev/null && pwd -P)"
if [ -z "$SKILL_DIR" ] || [ ! -d "$SKILL_DIR" ] || [ ! -f "$SKILL_DIR/find_bin.sh" ]; then
  echo "❌ 解析 SKILL_DIR 失败（推断路径：'$SKILL_DIR'）" >&2
  echo "   请使用绝对路径加载：source \"/abs/path/to/skills/moox/find_bin.sh\"" >&2
  _moox_abort; return 1 2>/dev/null || exit 1
fi

# ----------------------------------------------------------------------------
# 2. 识别当前操作系统与 CPU 架构（覆盖 5 大官方发布平台）
# ----------------------------------------------------------------------------
_moox_uname_s_raw="${MOOX_UNAME_S:-$(uname -s 2>/dev/null || true)}"
_moox_uname_m_raw="${MOOX_UNAME_M:-$(uname -m 2>/dev/null || true)}"
_moox_uname_s="$(printf '%s' "$_moox_uname_s_raw" | tr '[:upper:]' '[:lower:]')"
_moox_uname_m="$(printf '%s' "$_moox_uname_m_raw" | tr '[:upper:]' '[:lower:]')"

_moox_linux_long_bit() {
  if [ -n "${MOOX_LINUX_LONG_BIT:-}" ]; then
    printf '%s' "$MOOX_LINUX_LONG_BIT"
    return 0
  fi
  getconf LONG_BIT 2>/dev/null || printf '%s' "32"
}

_moox_linux_cpuinfo_aarch64() {
  [ -r /proc/cpuinfo ] || return 1
  if grep -Eiq '^cpu[[:space:]]+architecture[[:space:]]*:[[:space:]]*(8|aarch64|armv8)' /proc/cpuinfo 2>/dev/null; then
    return 0
  fi
  if grep -Eiq '^(features|flags)[[:space:]]*:.*[[:space:]](asimd|asimdhp)([[:space:]]|,|$)' /proc/cpuinfo 2>/dev/null; then
    return 0
  fi
  return 1
}

_moox_os=""
_moox_arch=""
case "$_moox_uname_s" in
  darwin)
    _moox_os="darwin"
    case "$_moox_uname_m" in
      arm64) _moox_arch="arm64" ;;
      x86_64|amd64) _moox_arch="amd64" ;;
    esac
    ;;
  linux)
    _moox_os="linux"
    _moox_lb="$(_moox_linux_long_bit)"
    case "$_moox_uname_m" in
      x86_64|amd64) _moox_arch="amd64" ;;
      aarch64|arm64) _moox_arch="arm64" ;;
      armv8l|armv8.1l|armv8-a)
        [ "$_moox_lb" = "64" ] && _moox_arch="arm64"
        ;;
      armv8*)
        [ "$_moox_lb" = "64" ] && _moox_linux_cpuinfo_aarch64 && _moox_arch="arm64"
        ;;
    esac
    if [ -z "$_moox_arch" ] && [ "$_moox_lb" = "64" ] && _moox_linux_cpuinfo_aarch64; then
      case "$_moox_uname_m" in
        arm*) _moox_arch="arm64" ;;
      esac
    fi
    ;;
  mingw*|msys*|cygwin*)
    _moox_os="windows"
    case "$_moox_uname_m" in
      x86_64|amd64) _moox_arch="amd64" ;;
      i686|i386)
        case "$(printf '%s' "${PROCESSOR_ARCHITEW6432:-}" | tr '[:upper:]' '[:lower:]')" in
          amd64|x86_64) _moox_arch="amd64" ;;
        esac
        ;;
    esac
    ;;
esac

if [ -z "$_moox_os" ] || [ -z "$_moox_arch" ]; then
  echo "❌ 不支持的运行平台：${_moox_uname_s_raw}-${_moox_uname_m_raw}" >&2
  echo "   支持平台：darwin-arm64 / darwin-amd64 / linux-amd64 / linux-arm64 / windows-amd64" >&2
  _moox_abort; return 1 2>/dev/null || exit 1
fi

_moox_platform="${_moox_os}-${_moox_arch}"
_moox_ext=""
_moox_archive_ext="tar.gz"
if [ "$_moox_os" = "windows" ]; then
  _moox_ext=".exe"
  _moox_archive_ext="zip"
  echo "ℹ️  检测到 Windows 原生 shell（${_moox_platform}）：安装/部署/SSH 运维建议改用 PowerShell（find_bin.ps1），Git Bash 会改写以 / 开头的参数。" >&2
fi

_moox_bin_name="moox-cli-${_moox_platform}${_moox_ext}"
_moox_generic_name="moox-cli${_moox_ext}"

# ----------------------------------------------------------------------------
# 3. 二进制头魔数校验：防止 0 字节残损文件、跨平台二进制或不含当前架构的 Fat 包混入
# ----------------------------------------------------------------------------
_moox_bin_matches_platform() {
  _mb_file="$1"
  _mb_os="$2"
  _mb_arch="$3"
  [ -f "$_mb_file" ] && [ -s "$_mb_file" ] || return 1
  if ! command -v od >/dev/null 2>&1; then
    return 0
  fi
  # 读取前 168 字节：覆盖 ELF 头、单架构 Mach-O 头、最多 8 个 fat_arch 条目的 Universal Fat 头（8 + 8*20 = 168）
  _mb_hex="$(od -An -tx1 -N 168 "$_mb_file" 2>/dev/null | tr -d ' \n\r\t' | tr '[:upper:]' '[:lower:]')"
  [ -n "$_mb_hex" ] || return 1
  # 允许 #! 包装脚本（如测试桩或自定义入口脚本）
  case "$_mb_hex" in
    2321*) return 0 ;;
  esac
  case "$_mb_os" in
    linux)
      case "$_mb_hex" in
        7f454c46*) ;;
        *) return 1 ;;
      esac
      _mb_mach="$(printf '%s' "$_mb_hex" | cut -c 37-40)"
      case "$_mb_arch" in
        amd64) [ "$_mb_mach" = "3e00" ] && return 0 ;;
        arm64) [ "$_mb_mach" = "b700" ] && return 0 ;;
      esac
      return 1
      ;;
    darwin)
      _mb_want=""
      case "$_mb_arch" in
        amd64)
          _mb_want="01000007"
          case "$_mb_hex" in
            cffaedfe07000001*) return 0 ;;
          esac
          ;;
        arm64)
          _mb_want="0100000c"
          case "$_mb_hex" in
            cffaedfe0c000001*) return 0 ;;
          esac
          ;;
      esac
      # Mach-O Universal Fat (big-endian 0xcafebabe): bytes 4..7 为 nfat_arch (1..8，顺带排除 Java .class major>=45)
      case "$_mb_hex" in
        cafebabe0000000[1-8]*)
          _mb_nfat="$(printf '%s' "$_mb_hex" | cut -c 16-16)"
          _mb_idx=0
          while [ "$_mb_idx" -lt "$_mb_nfat" ]; do
            _mb_off=$((17 + _mb_idx * 40))
            _mb_end=$((_mb_off + 7))
            _mb_cpu="$(printf '%s' "$_mb_hex" | cut -c "${_mb_off}-${_mb_end}")"
            [ "$_mb_cpu" = "$_mb_want" ] && return 0
            _mb_idx=$((_mb_idx + 1))
          done
          return 1
          ;;
      esac
      return 1
      ;;
    windows)
      case "$_mb_hex" in
        4d5a*) return 0 ;;
      esac
      return 1
      ;;
  esac
  return 1
}

_moox_dir_writable() {
  mkdir -p "$1" 2>/dev/null || return 1
  _moox_probe="$(mktemp "$1/.moox-write-test.XXXXXX" 2>/dev/null || true)"
  [ -n "$_moox_probe" ] && [ -f "$_moox_probe" ] || return 1
  rm -f "$_moox_probe" 2>/dev/null || true
  return 0
}

_moox_sha256_file() {
  if command -v shasum >/dev/null 2>&1; then
    LC_ALL=C shasum -a 256 "$1" | LC_ALL=C awk '{print tolower($1)}'
  elif command -v sha256sum >/dev/null 2>&1; then
    LC_ALL=C sha256sum "$1" | LC_ALL=C awk '{print tolower($1)}'
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest().lower())' "$1"
  else
    return 1
  fi
}

# ----------------------------------------------------------------------------
# 4. 独立安装的 Skill 自动更新（只对带 RELEASE_PACKAGE 标记的发布包生效）
# ----------------------------------------------------------------------------
_moox_version_newer() {
  LC_ALL=C awk -v a="${1#v}" -v b="${2#v}" 'BEGIN {
    split(a, x, "."); split(b, y, ".")
    for (i = 1; i <= 3; i++) {
      if (x[i] + 0 > y[i] + 0) exit 0
      if (x[i] + 0 < y[i] + 0) exit 1
    }
    exit 1
  }'
}

_moox_update_fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --connect-timeout 3 --max-time "$3" -o "$2" "$1" 2>/dev/null
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T "$3" -O "$2" "$1" 2>/dev/null
  else
    return 1
  fi
}

# 下载、校验并覆盖更新到 $1 版本；VERSION 最后写，中途失败时下次会重试。
_moox_apply_update() {
  _mu_name="moox-skill_$1.tar.gz"
  _mu_want="$(LC_ALL=C awk -v f="$_mu_name" '{sub(/\r$/, ""); if ($1 ~ /^[0-9a-fA-F]+$/ && length($1) == 64 && ($2 == f || $2 == ("*" f))) {print tolower($1); exit}}' "${_mu_tmp}/SHA256SUMS")"
  [ -n "$_mu_want" ] || return 1
  _moox_update_fetch "${_mu_base}/download/$1/${_mu_name}" "${_mu_tmp}/${_mu_name}" 60 || return 1
  [ "$(_moox_sha256_file "${_mu_tmp}/${_mu_name}" || true)" = "$_mu_want" ] || return 1
  tar -xzf "${_mu_tmp}/${_mu_name}" -C "$_mu_tmp" || return 1
  [ -f "${_mu_tmp}/moox/SKILL.md" ] && [ "$(_moox_first_line_trimmed "${_mu_tmp}/moox/VERSION")" = "$1" ] || return 1
  (cd "${_mu_tmp}/moox" && find . -type f) > "${_mu_tmp}/files" || return 1
  while IFS= read -r _mu_rel; do
    _mu_rel="${_mu_rel#./}"
    [ "$_mu_rel" != "VERSION" ] || continue
    mkdir -p "$(dirname -- "${SKILL_DIR}/${_mu_rel}")" || return 1
    # 用改名覆盖：正在执行的脚本仍读旧文件，不会读到半截内容
    mv -f "${_mu_tmp}/moox/${_mu_rel}" "${SKILL_DIR}/${_mu_rel}" || return 1
  done < "${_mu_tmp}/files"
  mv -f "${_mu_tmp}/moox/VERSION" "${SKILL_DIR}/VERSION"
}

# 远端最新版本号缓存在 bin/.latest-version（首行查询时间，次行版本号），3 小时内不再查询远端。
# 检查或更新失败都不影响本次加载。
_moox_skill_update() {
  [ -f "${SKILL_DIR}/RELEASE_PACKAGE" ] || return 0
  [ "${MOOX_SKILL_AUTO_UPDATE:-1}" != "0" ] || return 0
  [ "${MOOX_CLI_NO_DOWNLOAD:-0}" != "1" ] || return 0
  [ -z "${MOOX_CLI_VERSION:-}${MOOX_CLI_BIN:-}" ] || return 0
  [ ! -f "./moox-bundle.json" ] || return 0
  [ -z "${MOOX_CLI_DOWNLOAD_BASE_URL:-}" ] || [ -n "${MOOX_SKILL_UPDATE_BASE_URL:-}" ] || return 0
  _mu_old="$(_moox_first_line_trimmed "${SKILL_DIR}/VERSION")"
  _moox_is_valid_semver "$_mu_old" || return 0
  _moox_dir_writable "${SKILL_DIR}/bin" || return 0
  _mu_stamp="${SKILL_DIR}/bin/.latest-version"
  _mu_now="$(date +%s)"
  _mu_last="$(_moox_first_line_trimmed "$_mu_stamp")"
  case "$_mu_last" in ''|*[!0-9]*) _mu_last=0 ;; esac
  [ $((_mu_now - _mu_last)) -ge 10800 ] || return 0
  printf '%s\n' "$_mu_now" > "$_mu_stamp" 2>/dev/null || return 0

  _mu_base="${MOOX_SKILL_UPDATE_BASE_URL:-https://cnb.cool/mooyang-code/moox/-/releases}"
  _mu_base="${_mu_base%/}"
  _mu_tmp="$(mktemp -d "${SKILL_DIR}/bin/.update.XXXXXX" 2>/dev/null || true)"
  [ -n "$_mu_tmp" ] && [ -d "$_mu_tmp" ] || return 0
  _mu_new=""
  if _moox_update_fetch "${_mu_base}/latest/download/SHA256SUMS" "${_mu_tmp}/SHA256SUMS" 5; then
    _mu_new="$(LC_ALL=C awk '{sub(/\r$/, ""); n = $2; sub(/^\*/, "", n); if (n ~ /^moox-skill_v[0-9]+\.[0-9]+\.[0-9]+\.tar\.gz$/) {sub(/^moox-skill_/, "", n); sub(/\.tar\.gz$/, "", n); print n; exit}}' "${_mu_tmp}/SHA256SUMS")"
  fi
  [ -z "$_mu_new" ] || printf '%s\n%s\n' "$_mu_now" "$_mu_new" > "$_mu_stamp" 2>/dev/null || true
  if [ -n "$_mu_new" ] && _moox_version_newer "$_mu_new" "$_mu_old"; then
    if _moox_apply_update "$_mu_new"; then
      echo "✓ moox skill 已从 ${_mu_old} 自动更新到 ${_mu_new}。SKILL.md 和 references 可能有变化，请重新读取后再继续。" >&2
      echo "  服务器上部署的版本不会跟着升级，要升级时运行 setup install --keep（先不带 --yes 看预检）。" >&2
    else
      echo "⚠️  moox skill 自动更新到 ${_mu_new} 失败，继续使用现有版本" >&2
    fi
  fi
  rm -rf "$_mu_tmp" 2>/dev/null || true
}

# ----------------------------------------------------------------------------
# 5. 读取并校验目标版本号（用于缓存定位、升级防错配与按需下载）
# ----------------------------------------------------------------------------
_moox_is_valid_semver() {
  printf '%s' "$1" | LC_ALL=C grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'
}

_moox_ver_err=""
_moox_read_version() {
  if [ -n "${MOOX_CLI_VERSION:-}" ]; then
    _mv="$(printf '%s' "$MOOX_CLI_VERSION" | tr -d '[:space:]')"
    if ! _moox_is_valid_semver "$_mv"; then
      _moox_ver_err="MOOX_CLI_VERSION 格式无效（要求 vX.Y.Z）：${MOOX_CLI_VERSION}"
      return 1
    fi
    printf '%s' "$_mv"
    return 0
  fi
  if [ -f "./moox-bundle.json" ]; then
    _mv="$(LC_ALL=C grep -Eo '"release"[[:space:]]*:[[:space:]]*"v[0-9]+\.[0-9]+\.[0-9]+"' "./moox-bundle.json" 2>/dev/null | head -n 1 | sed 's/.*"\(v[0-9][^"]*\)".*/\1/')"
    if [ -n "$_mv" ] && _moox_is_valid_semver "$_mv"; then
      printf '%s' "$_mv"
      return 0
    fi
  fi
  if [ -f "${SKILL_DIR}/VERSION" ]; then
    _mv="$(_moox_first_line_trimmed "${SKILL_DIR}/VERSION")"
    if [ -n "$_mv" ]; then
      if ! _moox_is_valid_semver "$_mv"; then
        _moox_ver_err="${SKILL_DIR}/VERSION 格式无效（要求 vX.Y.Z）：${_mv}"
        return 1
      fi
      printf '%s' "$_mv"
      return 0
    fi
  fi
  return 1
}

_moox_skill_update
_moox_version="$(_moox_read_version || true)"
if [ -n "${MOOX_CLI_VERSION:-}" ] && [ -z "$_moox_version" ]; then
  echo "❌ MOOX_CLI_VERSION 格式无效（要求 vX.Y.Z）：${MOOX_CLI_VERSION}" >&2
  _moox_abort; return 1 2>/dev/null || exit 1
fi
if [ -z "$_moox_version" ] && [ -f "${SKILL_DIR}/VERSION" ]; then
  _mv="$(_moox_first_line_trimmed "${SKILL_DIR}/VERSION")"
  if [ -n "$_mv" ] && ! _moox_is_valid_semver "$_mv"; then
    echo "❌ ${SKILL_DIR}/VERSION 格式无效（要求 vX.Y.Z）：${_mv}" >&2
    _moox_abort; return 1 2>/dev/null || exit 1
  fi
fi

_moox_cache_root="${XDG_CACHE_HOME:-${HOME:-${TMPDIR:-/tmp}}/.cache}/moox/cli"
_moox_cache_bin=""
if [ -n "$_moox_version" ]; then
  _moox_cache_bin="${_moox_cache_root}/${_moox_version}/${_moox_bin_name}"
fi

# 校验候选二进制版本是否与目标版本一致（防止升级 Skill 或切换产物包后沿用旧版 CLI 触发 bundle_version_mismatch）
_moox_bin_matches_version() {
  _mver_file="$1"
  _mver_target="$2"
  [ -n "$_mver_target" ] || return 0
  # 1) 优先检查按需下载落盘时写入的 .version 标记文件（跨平台模拟测试下同样生效）
  if [ -f "${_mver_file}.version" ]; then
    _mver_rec="$(_moox_first_line_trimmed "${_mver_file}.version")"
    if [ -n "$_mver_rec" ] && [ "$_mver_rec" != "$_mver_target" ]; then
      echo "ℹ️  跳过旧版本二进制 ${_mver_file}（当前 ${_mver_rec}，目标 ${_mver_target}）" >&2
      return 1
    fi
    [ "$_mver_rec" = "$_mver_target" ] && return 0
  fi
  # 2) 未开启跨系统模拟且文件可执行时，探测 `moox-cli --version`
  if [ -z "${MOOX_UNAME_S:-}" ] && [ -x "$_mver_file" ]; then
    _mver_out="$("$_mver_file" --version 2>/dev/null | head -n 1 || true)"
    _mver_bin="$(printf '%s' "$_mver_out" | LC_ALL=C grep -Eo 'v[0-9]+\.[0-9]+\.[0-9]+' | head -n 1 || true)"
    if [ -n "$_mver_bin" ] && [ "$_mver_bin" != "$_mver_target" ]; then
      echo "ℹ️  跳过版本不匹配的二进制 ${_mver_file}（当前 ${_mver_bin}，目标 ${_mver_target}）" >&2
      return 1
    fi
    # 在正式发布包目录（存在 ./moox-bundle.json）中且允许下载时，跳过本地源码编译的 dev 版以免触发 bundle_version_mismatch
    if [ -f "./moox-bundle.json" ] && [ "${MOOX_CLI_NO_DOWNLOAD:-0}" != "1" ]; then
      case "$_mver_out" in
        *"moox CLI dev"*)
          echo "ℹ️  产物包目录检测到本地 dev 版 ${_mver_file}，跳过以匹配发布版 ${_mver_target}" >&2
          return 1
          ;;
      esac
    fi
  fi
  return 0
}

# ----------------------------------------------------------------------------
# 6. 按优先级查找当前平台可用的 moox-cli
# ----------------------------------------------------------------------------
_moox_found=""

# 6.1 显式指定 MOOX_CLI_BIN
if [ -n "${MOOX_CLI_BIN:-}" ]; then
  if [ ! -f "$MOOX_CLI_BIN" ] || [ ! -s "$MOOX_CLI_BIN" ]; then
    echo "❌ MOOX_CLI_BIN 指定的文件不存在或为空：$MOOX_CLI_BIN" >&2
    _moox_abort; return 1 2>/dev/null || exit 1
  fi
  _moox_found="$MOOX_CLI_BIN"
fi

# 6.2 带精确平台后缀的二进制（当前目录 bin/ → Skill 目录 bin/ → Skill 根目录 → 用户缓存）
if [ -z "$_moox_found" ]; then
  for _moox_cand in \
    "./bin/${_moox_bin_name}" \
    "${SKILL_DIR}/bin/${_moox_bin_name}" \
    "${SKILL_DIR}/${_moox_bin_name}" \
    "${_moox_cache_bin}"; do
    [ -n "$_moox_cand" ] || continue
    if [ -f "$_moox_cand" ]; then
      if ! _moox_bin_matches_platform "$_moox_cand" "$_moox_os" "$_moox_arch"; then
        echo "⚠️  跳过损坏或平台不匹配的二进制：${_moox_cand}" >&2
        continue
      fi
      if ! _moox_bin_matches_version "$_moox_cand" "$_moox_version"; then
        continue
      fi
      _moox_found="$_moox_cand"
      break
    fi
  done
fi

# 6.3 通用名二进制（./bin/moox-cli、Skill 目录、PATH），必须通过当前平台魔数与版本校验
if [ -z "$_moox_found" ]; then
  for _moox_cand in \
    "./bin/${_moox_generic_name}" \
    "${SKILL_DIR}/bin/${_moox_generic_name}" \
    "${SKILL_DIR}/${_moox_generic_name}"; do
    if [ -f "$_moox_cand" ]; then
      if ! _moox_bin_matches_platform "$_moox_cand" "$_moox_os" "$_moox_arch"; then
        echo "⚠️  跳过与当前平台（${_moox_platform}）不兼容的二进制：${_moox_cand}" >&2
        continue
      fi
      if ! _moox_bin_matches_version "$_moox_cand" "$_moox_version"; then
        continue
      fi
      _moox_found="$_moox_cand"
      break
    fi
  done
fi

if [ -z "$_moox_found" ]; then
  _moox_path_bin=""
  if [ -n "${BASH_VERSION:-}" ]; then
    _moox_path_bin="$(type -P "$_moox_generic_name" 2>/dev/null || true)"
  elif [ -n "${ZSH_VERSION:-}" ]; then
    _moox_path_bin="$(whence -p "$_moox_generic_name" 2>/dev/null || true)"
  else
    _moox_path_bin="$(command -v "$_moox_generic_name" 2>/dev/null || true)"
    case "$_moox_path_bin" in
      /*) ;;
      *) _moox_path_bin="" ;;
    esac
  fi
  if [ -n "$_moox_path_bin" ] && [ -f "$_moox_path_bin" ]; then
    if ! _moox_bin_matches_platform "$_moox_path_bin" "$_moox_os" "$_moox_arch"; then
      echo "⚠️  跳过 PATH 中与当前平台（${_moox_platform}）不兼容的二进制：${_moox_path_bin}" >&2
    elif _moox_bin_matches_version "$_moox_path_bin" "$_moox_version"; then
      _moox_found="$_moox_path_bin"
    fi
  fi
fi

# ----------------------------------------------------------------------------
# 7. 未找到时按需自动下载（默认优先 CNB 源失败回退 GitHub + SHA256SUMS 强制校验）
# ----------------------------------------------------------------------------
_moox_fetch_url() {
  _mf_url="$1"
  _mf_out="$2"
  case "$_mf_url" in
    file://*)
      _mf_local="${_mf_url#file://}"
      if [ -f "$_mf_local" ]; then
        cp -f "$_mf_local" "$_mf_out"
        return $?
      fi
      ;;
  esac
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --connect-timeout 10 --retry 2 --retry-delay 2 -o "$_mf_out" "$_mf_url"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -T 15 -O "$_mf_out" "$_mf_url"
  else
    echo "❌ 自动下载需要 curl 或 wget" >&2
    return 1
  fi
}

_moox_download_cli() {
  if [ "${MOOX_CLI_NO_DOWNLOAD:-0}" = "1" ]; then
    echo "❌ 未找到适用于 ${_moox_platform} 的 moox-cli（已设置 MOOX_CLI_NO_DOWNLOAD=1 禁止自动下载）" >&2
    echo "   请将 ${_moox_bin_name} 放入 ${SKILL_DIR}/bin/ 或 ./bin/，或设置 MOOX_CLI_BIN" >&2
    return 1
  fi
  if [ -z "$_moox_version" ]; then
    echo "❌ 无法自动下载 moox-cli：未找到有效版本号（缺少 ./moox-bundle.json、${SKILL_DIR}/VERSION 或 MOOX_CLI_VERSION）" >&2
    return 1
  fi

  _moox_archive_name="moox-cli_${_moox_version}_${_moox_os}_${_moox_arch}.${_moox_archive_ext}"
  _moox_url_github="https://github.com/mooyang-code/moox/releases/download/${_moox_version}"
  _moox_url_cnb="https://cnb.cool/mooyang-code/moox/-/releases/download/${_moox_version}"

  # 选择可写的落盘位置：优先 $SKILL_DIR/bin/，不可写时降级到用户缓存目录
  _moox_dest_dir="${SKILL_DIR}/bin"
  if _moox_dir_writable "$_moox_dest_dir"; then
    _moox_dest="${_moox_dest_dir}/${_moox_bin_name}"
  else
    _moox_dest_dir="${_moox_cache_root}/${_moox_version}"
    if ! _moox_dir_writable "$_moox_dest_dir"; then
      echo "❌ 无法创建可写缓存目录：${_moox_dest_dir}" >&2
      return 1
    fi
    _moox_dest="${_moox_dest_dir}/${_moox_bin_name}"
  fi

  _moox_tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/moox-cli-dl.XXXXXX")"
  if [ -z "$_moox_tmp_dir" ] || [ ! -d "$_moox_tmp_dir" ]; then
    echo "❌ 无法创建临时下载目录" >&2
    return 1
  fi

  # 确定下载源顺序（默认优先 CNB 源、失败回退 GitHub；使用显式双变量，彻底免疫 zsh NO_SH_WORD_SPLIT、自定义 IFS 与含空格 URL）
  _moox_base1=""
  _moox_base2=""
  if [ -n "${MOOX_CLI_DOWNLOAD_BASE_URL:-}" ]; then
    _moox_base1="${MOOX_CLI_DOWNLOAD_BASE_URL%/}"
  elif [ -z "${MOOX_CLI_DOWNLOAD_SOURCE:-}" ] || [ "${MOOX_CLI_DOWNLOAD_SOURCE:-}" = "cnb" ]; then
    _moox_base1="$_moox_url_cnb"
    _moox_base2="$_moox_url_github"
  elif [ "${MOOX_CLI_DOWNLOAD_SOURCE:-}" = "github" ]; then
    _moox_base1="$_moox_url_github"
    _moox_base2="$_moox_url_cnb"
  else
    rm -rf "$_moox_tmp_dir"
    echo "❌ MOOX_CLI_DOWNLOAD_SOURCE 取值无效（仅支持 cnb / github）：${MOOX_CLI_DOWNLOAD_SOURCE}" >&2
    return 1
  fi

  echo "ℹ️  未找到适用于 ${_moox_platform}（${_moox_version}）的 moox-cli，正在自动下载 ${_moox_archive_name}..." >&2
  _moox_downloaded=0
  for _moox_base in "$_moox_base1" "$_moox_base2"; do
    [ -n "$_moox_base" ] || continue
    rm -f "${_moox_tmp_dir}/${_moox_archive_name}" "${_moox_tmp_dir}/SHA256SUMS"
    if _moox_fetch_url "${_moox_base}/${_moox_archive_name}" "${_moox_tmp_dir}/${_moox_archive_name}" \
      && _moox_fetch_url "${_moox_base}/SHA256SUMS" "${_moox_tmp_dir}/SHA256SUMS"; then
      _moox_downloaded=1
      break
    fi
    echo "⚠️  从 ${_moox_base} 下载失败，尝试备用源..." >&2
  done

  if [ "$_moox_downloaded" -ne 1 ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ 下载 ${_moox_archive_name} 或 SHA256SUMS 失败，请检查网络连接或手动下载后放入 ${_moox_dest_dir}/" >&2
    return 1
  fi

  # 强制校验 SHA-256（兼容 CRLF 与 * 二进制前缀，并验证 64 位十六进制摘要格式）
  _moox_expected_sha="$(LC_ALL=C awk -v f="${_moox_archive_name}" '{sub(/\r$/, ""); if ($1 ~ /^[0-9a-fA-F]{64}$/ && ($2 == f || $2 == ("*" f))) {print tolower($1); exit}}' "${_moox_tmp_dir}/SHA256SUMS")"
  if [ -z "$_moox_expected_sha" ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ SHA256SUMS 中未找到 ${_moox_archive_name} 的有效校验记录，已中止安装" >&2
    return 1
  fi
  _moox_actual_sha="$(_moox_sha256_file "${_moox_tmp_dir}/${_moox_archive_name}" || true)"
  if [ -z "$_moox_actual_sha" ] || [ "$_moox_actual_sha" != "$_moox_expected_sha" ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ ${_moox_archive_name} SHA-256 校验失败（期望 ${_moox_expected_sha}，实际 ${_moox_actual_sha:-空}）" >&2
    return 1
  fi

  # 解压并显式校验每一步退出码，杜绝满盘半截文件混入
  mkdir -p "${_moox_tmp_dir}/extract" || { rm -rf "$_moox_tmp_dir"; return 1; }
  _moox_extract_ok=0
  if [ "$_moox_archive_ext" = "zip" ]; then
    if command -v unzip >/dev/null 2>&1; then
      unzip -oq "${_moox_tmp_dir}/${_moox_archive_name}" -d "${_moox_tmp_dir}/extract" && _moox_extract_ok=1
    elif command -v python3 >/dev/null 2>&1; then
      python3 -m zipfile -e "${_moox_tmp_dir}/${_moox_archive_name}" "${_moox_tmp_dir}/extract" && _moox_extract_ok=1
    else
      rm -rf "$_moox_tmp_dir"
      echo "❌ 解压 ${_moox_archive_name} 需要 unzip 或 python3" >&2
      return 1
    fi
  else
    tar -xzf "${_moox_tmp_dir}/${_moox_archive_name}" -C "${_moox_tmp_dir}/extract" && _moox_extract_ok=1
  fi
  if [ "$_moox_extract_ok" -ne 1 ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ 解压 ${_moox_archive_name} 失败（请检查磁盘空间与压缩包完整性）" >&2
    return 1
  fi

  _moox_extracted="${_moox_tmp_dir}/extract/${_moox_generic_name}"
  if [ ! -f "$_moox_extracted" ] || [ ! -s "$_moox_extracted" ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ 压缩包 ${_moox_archive_name} 内未找到有效的 ${_moox_generic_name}" >&2
    return 1
  fi

  if ! _moox_bin_matches_platform "$_moox_extracted" "$_moox_os" "$_moox_arch"; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ 下载的二进制与当前平台（${_moox_platform}）不匹配" >&2
    return 1
  fi

  if ! mv -f "$_moox_extracted" "${_moox_dest}.tmp.$$" || ! mv -f "${_moox_dest}.tmp.$$" "$_moox_dest"; then
    rm -f "${_moox_dest}.tmp.$$" 2>/dev/null || true
    rm -rf "$_moox_tmp_dir"
    echo "❌ 写入 ${_moox_dest} 失败（请检查目录写权限与磁盘空间）" >&2
    return 1
  fi
  printf '%s\n' "$_moox_version" > "${_moox_dest}.version" 2>/dev/null || true

  # 若当前位于 moox-bundle 解压根目录（含 ./moox-bundle.json 且 ./bin 可写），同步放一份带平台后缀的副本到 ./bin/
  if [ -f "./moox-bundle.json" ] && [ -d "./bin" ] && _moox_dir_writable "./bin"; then
    if [ "$_moox_dest" != "./bin/${_moox_bin_name}" ]; then
      cp -f "$_moox_dest" "./bin/${_moox_bin_name}.tmp.$$" 2>/dev/null \
        && chmod +x "./bin/${_moox_bin_name}.tmp.$$" 2>/dev/null \
        && mv -f "./bin/${_moox_bin_name}.tmp.$$" "./bin/${_moox_bin_name}" 2>/dev/null \
        && printf '%s\n' "$_moox_version" > "./bin/${_moox_bin_name}.version" 2>/dev/null \
        || rm -f "./bin/${_moox_bin_name}.tmp.$$" 2>/dev/null || true
    fi
  fi

  rm -rf "$_moox_tmp_dir"
  echo "✓ 已下载并校验完成：${_moox_dest}" >&2
  _moox_found="$_moox_dest"
  return 0
}

if [ -z "$_moox_found" ]; then
  if ! _moox_download_cli; then
    _moox_abort; return 1 2>/dev/null || exit 1
  fi
fi

# 转为规范绝对路径，避免后续 cd 切换工作目录后相对路径失效，同时消除根目录双斜杠 UNC 边界
_moox_dir="$(CDPATH="" cd -P -- "$(dirname -- "$_moox_found")" 2>/dev/null && pwd -P)"
if [ -z "$_moox_dir" ]; then
  echo "❌ 无法解析二进制所在目录：${_moox_found}" >&2
  _moox_abort; return 1 2>/dev/null || exit 1
fi
BIN="${_moox_dir%/}/$(basename -- "$_moox_found")"

# ----------------------------------------------------------------------------
# 8. 补齐执行权限并清理 macOS Gatekeeper quarantine 属性
# ----------------------------------------------------------------------------
if [ "$_moox_os" != "windows" ]; then
  if [ ! -x "$BIN" ]; then
    if ! chmod +x "$BIN" 2>/dev/null; then
      echo "❌ 无法给 ${BIN} 添加执行权限" >&2
      ls -l "$BIN" 2>&1 | sed 's/^/   /' >&2
      echo "   可能原因：当前用户无写权限，或所在文件系统为只读/noexec 挂载。" >&2
      _moox_abort; return 1 2>/dev/null || exit 1
    fi
  fi

  if [ "$_moox_os" = "darwin" ] && command -v xattr >/dev/null 2>&1; then
    if xattr -p com.apple.quarantine "$BIN" >/dev/null 2>&1; then
      xattr -d com.apple.quarantine "$BIN" 2>/dev/null || true
    fi
  fi

  if [ ! -x "$BIN" ]; then
    echo "❌ ${BIN} 仍不可执行" >&2
    ls -l "$BIN" 2>&1 | sed 's/^/   /' >&2
    _moox_abort; return 1 2>/dev/null || exit 1
  fi

  # 在独立子进程中顺带给同目录下其他平台二进制补 +x，绝对不修改调用方 shell 的 nomatch / nullglob / failglob 选项
  (
    if [ -n "${ZSH_VERSION:-}" ]; then
      setopt no_nomatch 2>/dev/null || true
    elif [ -n "${BASH_VERSION:-}" ]; then
      shopt -u failglob 2>/dev/null || true
      shopt -s nullglob 2>/dev/null || true
    fi
    for _moox_other in "${SKILL_DIR}/bin"/moox-cli-* "${SKILL_DIR}"/moox-cli-*; do
      case "$_moox_other" in
        *.exe|*.version) continue ;;
      esac
      [ -f "$_moox_other" ] && [ ! -x "$_moox_other" ] && chmod +x "$_moox_other" 2>/dev/null || true
    done
  ) 2>/dev/null || true
fi

MOOX_CLI="$BIN"
MOOX_SKILL_DIR="$SKILL_DIR"
MOOX_PLATFORM="$_moox_platform"
MOOX_OS="$_moox_os"
MOOX_ARCH="$_moox_arch"

if [ "$_moox_print_only" -eq 1 ]; then
  printf '%s\n' "$MOOX_CLI"
  _moox_cleanup
  exit 0
fi

_moox_cleanup
export MOOX_CLI BIN MOOX_SKILL_DIR SKILL_DIR MOOX_PLATFORM MOOX_OS MOOX_ARCH
