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
#   windows-amd64   Windows x86_64（Git Bash / MSYS2 / Cygwin；仅只读命令，部署请在 WSL 运行）
#
# 可选环境变量：
#   MOOX_CLI_BIN                 显式指定 moox-cli 路径（跳过自动探测）
#   MOOX_CLI_VERSION             覆盖按需下载版本号（默认依次读 ./moox-bundle.json、$SKILL_DIR/VERSION）
#   MOOX_CLI_NO_DOWNLOAD=1       禁止自动联网下载（离线/脚本模式）
#   MOOX_CLI_DOWNLOAD_SOURCE     强制下载源：github 或 cnb（默认测速自动选快源，失败互为备源）
#   MOOX_CLI_DOWNLOAD_BASE_URL   自定义下载基准 URL（镜像或测试用，末尾无斜杠）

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
    exit 1
  fi
fi

# 彻底清理上一次 source 残留的导出变量，避免跨目录/跨会话污染
unset SKILL_DIR MOOX_SKILL_DIR BIN MOOX_CLI MOOX_PLATFORM MOOX_OS MOOX_ARCH 2>/dev/null || true

_moox_cleanup() {
  unset \
    _moox_print_only _moox_is_sourced _moox_self _moox_uname_s_raw _moox_uname_m_raw \
    _moox_uname_s _moox_uname_m _moox_lb _moox_os _moox_arch _moox_platform _moox_ext \
    _moox_archive_ext _moox_bin_name _moox_generic_name _moox_version _moox_cache_root \
    _moox_cache_bin _moox_found _moox_cand _moox_path_bin _moox_dest _moox_dest_dir \
    _moox_tmp_dir _moox_archive_name _moox_url_github _moox_url_cnb _moox_src \
    _moox_g_ms _moox_c_ms _moox_base _moox_downloaded _moox_expected_sha _moox_actual_sha \
    _moox_extracted _moox_other _moox_dir _moox_rc 2>/dev/null || true
  unset -f \
    _moox_cleanup _moox_linux_long_bit _moox_linux_cpuinfo_aarch64 \
    _moox_bin_matches_platform _moox_read_version _moox_sha256_file _moox_rtt_ms \
    _moox_fetch_url _moox_download_cli 2>/dev/null || true
}

# ----------------------------------------------------------------------------
# 1. 解析脚本自身绝对路径（兼容 bash / zsh，不允许回落到 cwd）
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
    _moox_cleanup; return 1 2>/dev/null || exit 1
    ;;
esac

SKILL_DIR="$(cd "$(dirname "$_moox_self")" 2>/dev/null && pwd -P)"
if [ -z "$SKILL_DIR" ] || [ ! -d "$SKILL_DIR" ] || [ ! -f "$SKILL_DIR/find_bin.sh" ]; then
  echo "❌ 解析 SKILL_DIR 失败（推断路径：'$SKILL_DIR'）" >&2
  echo "   请使用绝对路径加载：source \"/abs/path/to/skills/moox/find_bin.sh\"" >&2
  _moox_cleanup; return 1 2>/dev/null || exit 1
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
  _moox_cleanup; return 1 2>/dev/null || exit 1
fi

_moox_platform="${_moox_os}-${_moox_arch}"
_moox_ext=""
_moox_archive_ext="tar.gz"
if [ "$_moox_os" = "windows" ]; then
  _moox_ext=".exe"
  _moox_archive_ext="zip"
  echo "ℹ️  检测到 Windows 原生 shell（${_moox_platform}）：仅支持只读命令；安装/部署/SSH 运维请在 WSL（Linux）环境下运行。" >&2
fi

_moox_bin_name="moox-cli-${_moox_platform}${_moox_ext}"
_moox_generic_name="moox-cli${_moox_ext}"

# ----------------------------------------------------------------------------
# 3. 轻量二进制头魔数校验：防止共享/挂载目录里混入其他平台的 ./bin/moox-cli
# ----------------------------------------------------------------------------
_moox_bin_matches_platform() {
  _mb_file="$1"
  _mb_os="$2"
  _mb_arch="$3"
  [ -f "$_mb_file" ] || return 1
  if ! command -v od >/dev/null 2>&1; then
    return 0
  fi
  _mb_hex="$(od -An -tx1 -N 20 "$_mb_file" 2>/dev/null | tr -d ' \n\r\t' | tr '[:upper:]' '[:lower:]')"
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
      case "$_mb_hex" in
        cafebabe*|bebafeca*) return 0 ;;
      esac
      case "$_mb_arch" in
        amd64)
          case "$_mb_hex" in
            cffaedfe07000001*) return 0 ;;
          esac
          ;;
        arm64)
          case "$_mb_hex" in
            cffaedfe0c000001*) return 0 ;;
          esac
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

# ----------------------------------------------------------------------------
# 4. 读取目标版本号（用于缓存定位与按需下载）
# ----------------------------------------------------------------------------
_moox_read_version() {
  if [ -n "${MOOX_CLI_VERSION:-}" ]; then
    printf '%s' "$MOOX_CLI_VERSION"
    return 0
  fi
  if [ -f "./moox-bundle.json" ]; then
    _mv="$(grep -Eo '"release"[[:space:]]*:[[:space:]]*"v[0-9]+\.[0-9]+\.[0-9]+"' "./moox-bundle.json" 2>/dev/null | head -n 1 | sed 's/.*"\(v[0-9][^"]*\)".*/\1/')"
    if [ -n "$_mv" ]; then
      printf '%s' "$_mv"
      return 0
    fi
  fi
  if [ -f "${SKILL_DIR}/VERSION" ]; then
    _mv="$(head -n 1 "${SKILL_DIR}/VERSION" 2>/dev/null | tr -d '[:space:]')"
    if [ -n "$_mv" ]; then
      printf '%s' "$_mv"
      return 0
    fi
  fi
  return 1
}

_moox_version="$(_moox_read_version || true)"
_moox_cache_root="${XDG_CACHE_HOME:-${HOME}/.cache}/moox/cli"
_moox_cache_bin=""
if [ -n "$_moox_version" ]; then
  _moox_cache_bin="${_moox_cache_root}/${_moox_version}/${_moox_bin_name}"
fi

# ----------------------------------------------------------------------------
# 5. 按优先级查找当前平台可用的 moox-cli
# ----------------------------------------------------------------------------
_moox_found=""

# 5.1 显式指定 MOOX_CLI_BIN
if [ -n "${MOOX_CLI_BIN:-}" ]; then
  if [ ! -f "$MOOX_CLI_BIN" ]; then
    echo "❌ MOOX_CLI_BIN 指定的文件不存在：$MOOX_CLI_BIN" >&2
    _moox_cleanup; return 1 2>/dev/null || exit 1
  fi
  _moox_found="$MOOX_CLI_BIN"
fi

# 5.2 带精确平台后缀的二进制（当前目录 bin/ → Skill 目录 bin/ → Skill 根目录 → 用户缓存）
if [ -z "$_moox_found" ]; then
  for _moox_cand in \
    "./bin/${_moox_bin_name}" \
    "${SKILL_DIR}/bin/${_moox_bin_name}" \
    "${SKILL_DIR}/${_moox_bin_name}" \
    "${_moox_cache_bin}"; do
    [ -n "$_moox_cand" ] || continue
    if [ -f "$_moox_cand" ]; then
      _moox_found="$_moox_cand"
      break
    fi
  done
fi

# 5.3 通用名二进制（./bin/moox-cli、Skill 目录、PATH），必须通过当前平台魔数校验
if [ -z "$_moox_found" ]; then
  for _moox_cand in \
    "./bin/${_moox_generic_name}" \
    "${SKILL_DIR}/bin/${_moox_generic_name}" \
    "${SKILL_DIR}/${_moox_generic_name}"; do
    if [ -f "$_moox_cand" ]; then
      if _moox_bin_matches_platform "$_moox_cand" "$_moox_os" "$_moox_arch"; then
        _moox_found="$_moox_cand"
        break
      else
        echo "⚠️  跳过与当前平台（${_moox_platform}）不兼容的二进制：${_moox_cand}" >&2
      fi
    fi
  done
fi

if [ -z "$_moox_found" ]; then
  _moox_path_bin="$(command -v "$_moox_generic_name" 2>/dev/null || true)"
  if [ -n "$_moox_path_bin" ] && [ -f "$_moox_path_bin" ]; then
    if _moox_bin_matches_platform "$_moox_path_bin" "$_moox_os" "$_moox_arch"; then
      _moox_found="$_moox_path_bin"
    else
      echo "⚠️  跳过 PATH 中与当前平台（${_moox_platform}）不兼容的二进制：${_moox_path_bin}" >&2
    fi
  fi
fi

# ----------------------------------------------------------------------------
# 6. 未找到时按需自动下载（GitHub / CNB 测速选快源 + SHA256SUMS 强制校验）
# ----------------------------------------------------------------------------
_moox_sha256_file() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  elif command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v python3 >/dev/null 2>&1; then
    python3 -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"
  else
    return 1
  fi
}

_moox_rtt_ms() {
  _mr_host="$1"
  _mr_ms=""
  if command -v curl >/dev/null 2>&1; then
    _mr_ms="$(curl -s -o /dev/null --max-time 4 -w '%{time_connect}' "https://${_mr_host}" 2>/dev/null | awk '$1 > 0 {printf "%.1f", $1 * 1000}' || true)"
  fi
  printf '%s' "$_mr_ms"
}

_moox_fetch_url() {
  _mf_url="$1"
  _mf_out="$2"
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
    echo "❌ 无法自动下载 moox-cli：未找到版本号（缺少 ./moox-bundle.json、${SKILL_DIR}/VERSION 或 MOOX_CLI_VERSION）" >&2
    return 1
  fi

  _moox_archive_name="moox-cli_${_moox_version}_${_moox_os}_${_moox_arch}.${_moox_archive_ext}"
  _moox_url_github="https://github.com/mooyang-code/moox/releases/download/${_moox_version}"
  _moox_url_cnb="https://cnb.cool/mooyang-code/moox/-/releases/download/${_moox_version}"

  # 选择可写的落盘位置：优先 $SKILL_DIR/bin/，不可写时降级到用户缓存目录
  _moox_dest_dir="${SKILL_DIR}/bin"
  if mkdir -p "$_moox_dest_dir" 2>/dev/null && [ -w "$_moox_dest_dir" ]; then
    _moox_dest="${_moox_dest_dir}/${_moox_bin_name}"
  else
    _moox_dest_dir="${_moox_cache_root}/${_moox_version}"
    if ! mkdir -p "$_moox_dest_dir" 2>/dev/null || [ ! -w "$_moox_dest_dir" ]; then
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

  # 确定下载源顺序
  _moox_bases=""
  if [ -n "${MOOX_CLI_DOWNLOAD_BASE_URL:-}" ]; then
    _moox_bases="${MOOX_CLI_DOWNLOAD_BASE_URL%/}"
  elif [ "${MOOX_CLI_DOWNLOAD_SOURCE:-}" = "cnb" ]; then
    _moox_bases="${_moox_url_cnb} ${_moox_url_github}"
  elif [ "${MOOX_CLI_DOWNLOAD_SOURCE:-}" = "github" ]; then
    _moox_bases="${_moox_url_github} ${_moox_url_cnb}"
  else
    _moox_g_ms="$(_moox_rtt_ms github.com)"
    _moox_c_ms="$(_moox_rtt_ms cnb.cool)"
    _moox_src="github"
    if [ -z "$_moox_g_ms" ] && [ -n "$_moox_c_ms" ]; then
      _moox_src="cnb"
    elif [ -n "$_moox_g_ms" ] && [ -n "$_moox_c_ms" ]; then
      if awk "BEGIN{exit !(${_moox_c_ms} < ${_moox_g_ms} * 0.7)}" 2>/dev/null; then
        _moox_src="cnb"
      fi
    fi
    if [ "$_moox_src" = "cnb" ]; then
      _moox_bases="${_moox_url_cnb} ${_moox_url_github}"
    else
      _moox_bases="${_moox_url_github} ${_moox_url_cnb}"
    fi
  fi

  echo "ℹ️  未找到适用于 ${_moox_platform} 的 moox-cli，正在自动下载 ${_moox_archive_name}（版本 ${_moox_version}）..." >&2
  _moox_downloaded=0
  for _moox_base in $_moox_bases; do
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

  # 强制校验 SHA-256
  _moox_expected_sha="$(awk -v f="${_moox_archive_name}" '$2 == f || $2 == ("*" f) {print $1; exit}' "${_moox_tmp_dir}/SHA256SUMS" | tr '[:upper:]' '[:lower:]')"
  if [ -z "$_moox_expected_sha" ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ SHA256SUMS 中未找到 ${_moox_archive_name} 的校验记录，已中止安装" >&2
    return 1
  fi
  _moox_actual_sha="$(_moox_sha256_file "${_moox_tmp_dir}/${_moox_archive_name}" | tr '[:upper:]' '[:lower:]')"
  if [ -z "$_moox_actual_sha" ] || [ "$_moox_actual_sha" != "$_moox_expected_sha" ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ ${_moox_archive_name} SHA-256 校验失败（期望 ${_moox_expected_sha}，实际 ${_moox_actual_sha:-空}）" >&2
    return 1
  fi

  # 解压并原子落盘
  mkdir -p "${_moox_tmp_dir}/extract"
  if [ "$_moox_archive_ext" = "zip" ]; then
    if command -v unzip >/dev/null 2>&1; then
      unzip -oq "${_moox_tmp_dir}/${_moox_archive_name}" -d "${_moox_tmp_dir}/extract"
    elif command -v python3 >/dev/null 2>&1; then
      python3 -m zipfile -e "${_moox_tmp_dir}/${_moox_archive_name}" "${_moox_tmp_dir}/extract"
    else
      rm -rf "$_moox_tmp_dir"
      echo "❌ 解压 ${_moox_archive_name} 需要 unzip 或 python3" >&2
      return 1
    fi
  else
    tar -xzf "${_moox_tmp_dir}/${_moox_archive_name}" -C "${_moox_tmp_dir}/extract"
  fi

  _moox_extracted="${_moox_tmp_dir}/extract/${_moox_generic_name}"
  if [ ! -f "$_moox_extracted" ]; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ 压缩包 ${_moox_archive_name} 内未找到 ${_moox_generic_name}" >&2
    return 1
  fi

  if ! _moox_bin_matches_platform "$_moox_extracted" "$_moox_os" "$_moox_arch"; then
    rm -rf "$_moox_tmp_dir"
    echo "❌ 下载的二进制与当前平台（${_moox_platform}）不匹配" >&2
    return 1
  fi

  mv -f "$_moox_extracted" "${_moox_dest}.tmp.$$"
  mv -f "${_moox_dest}.tmp.$$" "$_moox_dest"
  rm -rf "$_moox_tmp_dir"
  echo "✓ 已下载并校验完成：${_moox_dest}" >&2
  _moox_found="$_moox_dest"
  return 0
}

if [ -z "$_moox_found" ]; then
  if ! _moox_download_cli; then
    _moox_cleanup; return 1 2>/dev/null || exit 1
  fi
fi

# 转为规范绝对路径，避免后续 cd 切换工作目录后相对路径失效
_moox_dir="$(cd "$(dirname "$_moox_found")" 2>/dev/null && pwd -P)"
BIN="${_moox_dir}/$(basename "$_moox_found")"

# ----------------------------------------------------------------------------
# 7. 补齐执行权限并清理 macOS Gatekeeper quarantine 属性
# ----------------------------------------------------------------------------
if [ "$_moox_os" != "windows" ]; then
  if [ ! -x "$BIN" ]; then
    if ! chmod +x "$BIN" 2>/dev/null; then
      echo "❌ 无法给 ${BIN} 添加执行权限" >&2
      ls -l "$BIN" 2>&1 | sed 's/^/   /' >&2
      echo "   可能原因：当前用户无写权限，或所在文件系统为只读/noexec 挂载。" >&2
      _moox_cleanup; return 1 2>/dev/null || exit 1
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
    _moox_cleanup; return 1 2>/dev/null || exit 1
  fi

  # 顺带给 Skill 同目录下其他平台二进制补 +x（忽略错误，避免 glob 无匹配污染 stderr）
  if [ -n "${ZSH_VERSION:-}" ]; then
    setopt localoptions no_nomatch 2>/dev/null || true
  elif [ -n "${BASH_VERSION:-}" ]; then
    shopt -s nullglob 2>/dev/null || true
  fi
  for _moox_other in "${SKILL_DIR}/bin"/moox-cli-* "${SKILL_DIR}"/moox-cli-*; do
    case "$_moox_other" in
      *.exe) continue ;;
    esac
    [ -f "$_moox_other" ] && [ ! -x "$_moox_other" ] && chmod +x "$_moox_other" 2>/dev/null || true
  done
  [ -n "${BASH_VERSION:-}" ] && shopt -u nullglob 2>/dev/null || true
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
