#!/usr/bin/env bash
# 契约与行为测试：验证 skills/moox/find_bin.sh 与 find_bin.ps1 的 5 平台识别、
# bash/zsh source 零污染兼容、魔数/Fat/版本防误选、zsh 双源回退自动下载、CRLF SHA256SUMS、
# 只读 bin 目录降级缓存、非 C Locale 兼容性及辅助脚本自举联动。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SKILL_SRC="${ROOT}/skills/moox"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/moox-find-bin-test.XXXXXX")"
trap 'chmod -R u+w "${WORK}" 2>/dev/null || true; rm -rf "${WORK}"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# 0. 禁止在 skills/moox/ 下残留已废弃的 config/ 私密目录
[[ ! -e "${SKILL_SRC}/config" ]] || fail "skills/moox/config 已废弃，不得在目录中存放本地配置或密钥"

# 构造各平台真实二进制魔数头（含 Universal Fat 与 Java .class 混淆测试样本）
write_fake_bin() {
  local path="$1" kind="$2"
  mkdir -p "$(dirname "${path}")"
  python3 -I -c '
import sys
path, kind = sys.argv[1], sys.argv[2]
headers = {
    "darwin-arm64":   bytes.fromhex("cffaedfe0c000001000000000200000000000000"),
    "darwin-amd64":   bytes.fromhex("cffaedfe07000001030000000200000000000000"),
    "darwin-fat-both": (
        bytes.fromhex("cafebabe00000002")
        + bytes.fromhex("010000070000000300004000000010000000000e")
        + bytes.fromhex("0100000c0000000000008000000010000000000e")
    ),
    "darwin-fat-x86": (
        bytes.fromhex("cafebabe00000001")
        + bytes.fromhex("010000070000000300004000000010000000000e")
    ),
    "java-class":     bytes.fromhex("cafebabe0000003d00100a0003000c07000d0700"),
    "linux-amd64":    bytes.fromhex("7f454c4602010100000000000000000002003e00") + b"\x00" * 44,
    "linux-arm64":    bytes.fromhex("7f454c460201010000000000000000000200b700") + b"\x00" * 44,
    # 标准 DOS MZ 头（0x3C 处 e_lfanew = 0x40）+ PE\0\0 签名 + COFF Machine (0x8664 AMD64 / 0x014c i386)
    "windows-amd64":  b"MZ" + b"\x00" * 58 + (0x40).to_bytes(4, "little") + b"PE\x00\x00" + (0x8664).to_bytes(2, "little") + b"\x00" * 58,
    "windows-386":    b"MZ" + b"\x00" * 58 + (0x40).to_bytes(4, "little") + b"PE\x00\x00" + (0x014c).to_bytes(2, "little") + b"\x00" * 58,
}
open(path, "wb").write(headers[kind] + b"\x00" * 32)
' "${path}" "${kind}"
}

sha256_of() {
  python3 -I -c 'import hashlib,sys; print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$1"
}

# 1. VERSION 格式及与 install.md 的 VER 一致性
version_val="$(tr -d '[:space:]' < "${SKILL_SRC}/VERSION")"
[[ "${version_val}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "VERSION 格式非法：${version_val}"
install_ver="$(grep -Eo '^VER=v[0-9]+\.[0-9]+\.[0-9]+' "${SKILL_SRC}/references/install.md" | head -n 1 | cut -d= -f2)"
[[ "${version_val}" == "${install_ver}" ]] || fail "VERSION (${version_val}) 与 install.md VER (${install_ver}) 不一致"

# 准备独立 Skill 沙箱
SKILL_BOX="${WORK}/skill-box"
mkdir -p "${SKILL_BOX}/bin"
cp "${SKILL_SRC}/find_bin.sh" "${SKILL_BOX}/find_bin.sh"
printf 'v9.9.9\n' > "${SKILL_BOX}/VERSION"

write_fake_bin "${SKILL_BOX}/bin/moox-cli-darwin-arm64" darwin-arm64
write_fake_bin "${SKILL_BOX}/bin/moox-cli-darwin-amd64" darwin-amd64
write_fake_bin "${SKILL_BOX}/bin/moox-cli-linux-amd64" linux-amd64
write_fake_bin "${SKILL_BOX}/bin/moox-cli-linux-arm64" linux-arm64
write_fake_bin "${SKILL_BOX}/bin/moox-cli-windows-amd64.exe" windows-amd64
chmod 644 "${SKILL_BOX}/bin/moox-cli-darwin-arm64" # 故意去掉 +x 验证自动补权

# 2. 直接执行必须拒绝；--print 只输出路径
if (cd "${WORK}" && bash "${SKILL_BOX}/find_bin.sh" >/dev/null 2>&1); then
  fail "直接执行 find_bin.sh 应失败"
fi

# 3. 覆盖全部 5 大平台识别（含 Linux aarch64 与 64 位 armv8l、Windows MINGW64/MSYS）
check_platform() {
  local uname_s="$1" uname_m="$2" long_bit="$3" want_plat="$4" want_file="$5"
  local got
  got="$(cd "${WORK}" && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S="${uname_s}" MOOX_UNAME_M="${uname_m}" MOOX_LINUX_LONG_BIT="${long_bit}" \
    bash "${SKILL_BOX}/find_bin.sh" --print 2>/dev/null)"
  [[ "$(basename "${got}")" == "${want_file}" ]] || fail "${uname_s}/${uname_m} 期望 ${want_file}，得到 ${got}"
  local plat
  plat="$(cd "${WORK}" && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S="${uname_s}" MOOX_UNAME_M="${uname_m}" MOOX_LINUX_LONG_BIT="${long_bit}" \
    bash -c 'source "$1" 2>/dev/null && printf "%s|%s|%s" "$MOOX_PLATFORM" "$MOOX_CLI" "$BIN"' _ "${SKILL_BOX}/find_bin.sh")"
  [[ "${plat}" == "${want_plat}|${got}|${got}" ]] || fail "${uname_s}/${uname_m} source 导出异常：${plat}"
}

check_platform Darwin arm64 "" darwin-arm64 moox-cli-darwin-arm64
[[ -x "${SKILL_BOX}/bin/moox-cli-darwin-arm64" ]] || fail "darwin-arm64 二进制应已自动补 +x"
check_platform Darwin x86_64 "" darwin-amd64 moox-cli-darwin-amd64
check_platform Linux x86_64 64 linux-amd64 moox-cli-linux-amd64
check_platform Linux aarch64 64 linux-arm64 moox-cli-linux-arm64
check_platform Linux armv8l 64 linux-arm64 moox-cli-linux-arm64
check_platform MINGW64_NT-10.0 x86_64 "" windows-amd64 moox-cli-windows-amd64.exe
check_platform MSYS_NT-10.0 x86_64 "" windows-amd64 moox-cli-windows-amd64.exe

# 不支持平台与非法版本号格式必须报错
if (cd "${WORK}" && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=FreeBSD MOOX_UNAME_M=riscv64 bash "${SKILL_BOX}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "不支持的平台 FreeBSD/riscv64 应报错"
fi
if (cd "${WORK}" && MOOX_CLI_VERSION="9.9.9" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 bash "${SKILL_BOX}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "缺少 v 前缀的 MOOX_CLI_VERSION=9.9.9 应报错"
fi

# 4. bash 与 zsh 下环境零污染校验（nullglob/failglob/nomatch 保持不变、无 _mb_/_mf_/_moox_ 变量泄漏、无 HOME + set -u、CDPATH 防御）
DECOY_CD="${WORK}/decoy-cd"
mkdir -p "${DECOY_CD}/skill-box/bin"
bash_check="$(cd /tmp && env -u HOME -u XDG_CACHE_HOME PATH="${PATH}" CDPATH="${DECOY_CD}" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Linux MOOX_UNAME_M=x86_64 bash -u -c '
  shopt -s nullglob
  shopt -s failglob
  source "$1"
  [[ "$SKILL_DIR" == "$2" ]] || exit 11
  [[ "$MOOX_SKILL_DIR" == "$2" ]] || exit 12
  shopt -q nullglob || exit 13
  shopt -q failglob || exit 14
  ! declare -F _moox_download_cli >/dev/null 2>&1 || exit 15
  leaked="$(compgen -v | grep -E "^(_moox_|_mb_|_mf_|_mr_|_mver_)" || true)"
  [[ -z "$leaked" ]] || { echo "leaked:$leaked" >&2; exit 16; }
  printf ok
' _ "${SKILL_BOX}/find_bin.sh" "$(cd "${SKILL_BOX}" && pwd -P)")"
[[ "${bash_check}" == "ok" ]] || fail "bash source 零污染校验失败：${bash_check}"

if command -v zsh >/dev/null 2>&1; then
  zsh_check="$(cd /tmp && env -u HOME -u XDG_CACHE_HOME PATH="${PATH}" CDPATH="${DECOY_CD}" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 zsh -u -c '
    setopt nomatch
    source "$1"
    [[ "$SKILL_DIR" == "$2" ]] || exit 21
    [[ "$MOOX_PLATFORM" == "darwin-arm64" ]] || exit 22
    [[ -o nomatch ]] || exit 23
    ! typeset -f _moox_download_cli >/dev/null 2>&1 || exit 24
    leaked="$(typeset + | grep -E "^(_moox_|_mb_|_mf_|_mr_|_mver_)" || true)"
    [[ -z "$leaked" ]] || { echo "leaked:$leaked" >&2; exit 25; }
    printf ok
  ' _ "${SKILL_BOX}/find_bin.sh" "$(cd "${SKILL_BOX}" && pwd -P)")"
  [[ "${zsh_check}" == "ok" ]] || fail "zsh source 零污染校验失败：${zsh_check}"
fi

# 5. 跨平台魔数、0 字节文件、Java .class 与 Universal Fat 架构 slice 防误选
CROSS_CWD="${WORK}/cross-cwd"
CROSS_SKILL="${WORK}/cross-skill"
mkdir -p "${CROSS_CWD}/bin" "${CROSS_SKILL}/bin"
cp "${SKILL_SRC}/find_bin.sh" "${CROSS_SKILL}/find_bin.sh"
write_fake_bin "${CROSS_CWD}/bin/moox-cli" linux-amd64
chmod +x "${CROSS_CWD}/bin/moox-cli"
: > "${CROSS_SKILL}/bin/moox-cli-darwin-arm64" # 0 字节残损文件，必须跳过！

if (cd "${CROSS_CWD}" && PATH="/usr/bin:/bin" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    bash "${CROSS_SKILL}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "Darwin/arm64 不应误选 0 字节文件或 Linux ELF 二进制"
fi

# Java .class (0xcafebabe) 与仅含 x86_64 的 Fat Mach-O 在 darwin-arm64 下均必须拒绝
write_fake_bin "${CROSS_CWD}/bin/moox-cli" java-class
chmod +x "${CROSS_CWD}/bin/moox-cli"
if (cd "${CROSS_CWD}" && PATH="/usr/bin:/bin" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    bash "${CROSS_SKILL}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "Darwin/arm64 不应将 Java .class 误判为 Universal Fat Mach-O"
fi

write_fake_bin "${CROSS_CWD}/bin/moox-cli" darwin-fat-x86
chmod +x "${CROSS_CWD}/bin/moox-cli"
if (cd "${CROSS_CWD}" && PATH="/usr/bin:/bin" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    bash "${CROSS_SKILL}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "Darwin/arm64 不应误选仅含 x86_64 slice 的 Fat Mach-O"
fi

# 含 x86_64 + arm64 双 slice 的真正 Universal Fat 在 darwin-arm64 下必须通过
write_fake_bin "${CROSS_CWD}/bin/moox-cli" darwin-fat-both
chmod +x "${CROSS_CWD}/bin/moox-cli"
got_fat="$(cd "${CROSS_CWD}" && PATH="/usr/bin:/bin" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
  bash "${CROSS_SKILL}/find_bin.sh" --print 2>/dev/null)"
[[ "${got_fat}" == "$(cd "${CROSS_CWD}" && pwd -P)/bin/moox-cli" ]] || fail "Darwin/arm64 应接受包含 arm64 slice 的 Universal Fat：${got_fat}"

# 6. 按需自动下载（含空格 URL、CRLF SHA256SUMS、zsh 双源回退、版本升级检测、只读已存在 bin/ 降级缓存）
MIRROR="${WORK}/my mirror"
mkdir -p "${MIRROR}/stage-mac" "${MIRROR}/stage-win"
write_fake_bin "${MIRROR}/stage-mac/moox-cli" darwin-arm64
tar -C "${MIRROR}/stage-mac" -czf "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz" moox-cli
write_fake_bin "${MIRROR}/stage-win/moox-cli.exe" windows-amd64
python3 -I -c '
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as zf:
    zf.write(sys.argv[2], "moox-cli.exe")
' "${MIRROR}/moox-cli_v9.9.9_windows_amd64.zip" "${MIRROR}/stage-win/moox-cli.exe"

# 故意写入 CRLF (\r\n) 与 * 二进制前缀，测试 macOS BSD awk 兼容性
{
  printf '%s  *%s\r\n' "$(sha256_of "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz")" "moox-cli_v9.9.9_darwin_arm64.tar.gz"
  printf '%s  %s\r\n' "$(sha256_of "${MIRROR}/moox-cli_v9.9.9_windows_amd64.zip")" "moox-cli_v9.9.9_windows_amd64.zip"
} > "${MIRROR}/SHA256SUMS"

DL_SKILL="${WORK}/dl-skill"
mkdir -p "${DL_SKILL}/bin"
cp "${SKILL_SRC}/find_bin.sh" "${DL_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${DL_SKILL}/VERSION"
# 预置旧版 v9.9.8 二进制及 .version 标记：验证升级后自动跳过旧版并下载 v9.9.9
write_fake_bin "${DL_SKILL}/bin/moox-cli-darwin-arm64" darwin-arm64
chmod +x "${DL_SKILL}/bin/moox-cli-darwin-arm64"
printf 'v9.9.8\n' > "${DL_SKILL}/bin/moox-cli-darwin-arm64.version"

# 6a. bash + 含空格 BASE_URL + IFS=$'\n\t' 自动升级到 v9.9.9
dl_mac="$(cd "${WORK}" && IFS=$'\n\t' PATH="/usr/bin:/bin" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
  MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  bash "${DL_SKILL}/find_bin.sh" --print 2>/dev/null)"
[[ "${dl_mac}" == "$(cd "${DL_SKILL}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "自动下载落盘路径不符：${dl_mac}"
[[ "$(tr -d '[:space:]' < "${DL_SKILL}/bin/moox-cli-darwin-arm64.version")" == "v9.9.9" ]] || fail "升级下载后 .version 应更新为 v9.9.9"

# 6b. zsh 默认 NO_SH_WORD_SPLIT + 非 C Locale (fr_FR.UTF-8) + 不设 BASE_URL 的真实双源回退（github 失败 -> 自动回退 cnb 成功）
if command -v zsh >/dev/null 2>&1; then
  ZSH_DL_SKILL="${WORK}/zsh-dl-skill"
  MOCK_BIN="${WORK}/mock-bin"
  mkdir -p "${ZSH_DL_SKILL}" "${MOCK_BIN}"
  cp "${SKILL_SRC}/find_bin.sh" "${ZSH_DL_SKILL}/find_bin.sh"
  printf 'v9.9.9\n' > "${ZSH_DL_SKILL}/VERSION"
  cat > "${MOCK_BIN}/curl" <<EOF
#!/usr/bin/env bash
out=""
write_fmt=""
url=""
while [[ \$# -gt 0 ]]; do
  case "\$1" in
    -o) out="\$2"; shift 2 ;;
    -w) write_fmt="\$2"; shift 2 ;;
    --max-time|--connect-timeout|--retry|--retry-delay) shift 2 ;;
    -*) shift ;;
    *) url="\$1"; shift ;;
  esac
done
# 若未拆词导致 URL 含空格，直接返回失败
[[ "\$url" != *" "* ]] || exit 22
if [[ -n "\$write_fmt" ]]; then
  case "\$url" in
    *github.com*) printf "0.200000" ; exit 0 ;;
    *cnb.cool*)   printf "0.050000" ; exit 0 ;;
  esac
fi
case "\$url" in
  https://github.com/*) exit 22 ;;
  https://cnb.cool/*/moox-cli_v9.9.9_darwin_arm64.tar.gz)
    cp "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz" "\$out"
    exit 0
    ;;
  https://cnb.cool/*/SHA256SUMS)
    cp "${MIRROR}/SHA256SUMS" "\$out"
    exit 0
    ;;
esac
exit 22
EOF
  chmod +x "${MOCK_BIN}/curl"
  zsh_dl="$(cd "${WORK}" && LC_ALL=fr_FR.UTF-8 PATH="${MOCK_BIN}:${PATH}" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    MOOX_CLI_DOWNLOAD_SOURCE=github \
    zsh -c 'source "$1" 2>/dev/null && printf "%s" "$MOOX_CLI"' _ "${ZSH_DL_SKILL}/find_bin.sh" || true)"
  [[ "${zsh_dl}" == "$(cd "${ZSH_DL_SKILL}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "zsh 双源回退下载失败：${zsh_dl}"
fi

# 6c. Windows zip 下载并落盘到 $SKILL_DIR/bin/
dl_win="$(cd "${WORK}" && PATH="/usr/bin:/bin" MOOX_UNAME_S=MINGW64_NT-10.0 MOOX_UNAME_M=x86_64 \
  MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  bash "${DL_SKILL}/find_bin.sh" --print 2>/dev/null)"
[[ "${dl_win}" == "$(cd "${DL_SKILL}" && pwd -P)/bin/moox-cli-windows-amd64.exe" ]] || fail "Windows 自动下载落盘路径不符：${dl_win}"

# 6d. 只读的已存在 $SKILL_DIR/bin 目录自动降级缓存到 XDG_CACHE_HOME
RO_SKILL="${WORK}/ro-skill"
RO_CACHE="${WORK}/xdg-cache"
mkdir -p "${RO_SKILL}/bin" "${RO_CACHE}"
cp "${SKILL_SRC}/find_bin.sh" "${RO_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${RO_SKILL}/VERSION"
chmod 555 "${RO_SKILL}/bin" "${RO_SKILL}"

dl_ro="$(cd "${WORK}" && PATH="/usr/bin:/bin" XDG_CACHE_HOME="${RO_CACHE}" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
  MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  bash "${RO_SKILL}/find_bin.sh" --print 2>/dev/null)"
chmod 755 "${RO_SKILL}" "${RO_SKILL}/bin"
[[ "${dl_ro}" == "$(cd "${RO_CACHE}" && pwd -P)/moox/cli/v9.9.9/moox-cli-darwin-arm64" ]] || fail "只读 bin 目录降级缓存路径不符：${dl_ro}"

# 6e. 篡改 SHA256SUMS 必须拒绝且不落盘
BAD_SKILL="${WORK}/bad-skill"
mkdir -p "${BAD_SKILL}"
cp "${SKILL_SRC}/find_bin.sh" "${BAD_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${BAD_SKILL}/VERSION"
printf '0000000000000000000000000000000000000000000000000000000000000000  moox-cli_v9.9.9_darwin_arm64.tar.gz\n' > "${MIRROR}/SHA256SUMS"

if (cd "${WORK}" && PATH="/usr/bin:/bin" XDG_CACHE_HOME="${WORK}/bad-cache" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
    bash "${BAD_SKILL}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "SHA256SUMS 不匹配时必须失败"
fi
[[ ! -f "${BAD_SKILL}/bin/moox-cli-darwin-arm64" ]] || fail "SHA256 校验失败后不应落盘文件"

# 7. 辅助脚本联动：factor-expr.sh 在脚本自身目录下无斜杠调用不崩溃；monitor-db-check.sh 不绕过魔数校验
FAKE_FACT="${WORK}/fake-moox-cli"
cat > "${FAKE_FACT}" <<'EOF'
#!/usr/bin/env bash
if [[ "$*" == *"--help"* ]]; then
  echo "--library"
  exit 0
fi
echo "factor-local-ok:$*"
EOF
chmod +x "${FAKE_FACT}"
fact_out="$(cd "${SKILL_SRC}/scripts" && MOOX_CLI="${FAKE_FACT}" bash factor-expr.sh functions)"
[[ "${fact_out}" == "factor-local-ok:factor local functions" ]] || fail "factor-expr.sh 在自身目录调用异常：${fact_out}"

WRONG_ARCH_DIR="${WORK}/wrong-arch-dir"
mkdir -p "${WRONG_ARCH_DIR}/bin"
# 写入与宿主机一定不匹配的假二进制（Darwin 下写 Linux ELF，Linux 下写 Darwin Mach-O）
if [[ "$(uname -s)" == "Darwin" ]]; then
  write_fake_bin "${WRONG_ARCH_DIR}/bin/moox-cli" linux-amd64
else
  write_fake_bin "${WRONG_ARCH_DIR}/bin/moox-cli" darwin-arm64
fi
chmod +x "${WRONG_ARCH_DIR}/bin/moox-cli"
: > "${WRONG_ARCH_DIR}/moox.toml"
mon_err="$(cd "${WRONG_ARCH_DIR}" && env -u MOOX_CLI PATH="/usr/bin:/bin" bash "${SKILL_SRC}/scripts/monitor-db-check.sh" --file ./moox.toml 2>&1 || true)"
[[ "${mon_err}" == *"找不到适用于当前平台的 moox-cli"* ]] || fail "monitor-db-check.sh 不应绕过 find_bin.sh 执行错误架构的 ./bin/moox-cli：${mon_err}"

# 8. find_bin.ps1 关键防回归静态断言（若本机装有 pwsh 则一并执行动态单命中与会话隔离测试）
grep -Fq '$candidates = @(' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 缺少外层 @(...) 数组包裹"
grep -Fq '$candidates.Length -gt 0' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 应使用 .Length 判断数组非空"
grep -Fq '} $PSCommandPath' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 应使用 & { ... } \$PSCommandPath 隔离调用方作用域"

if command -v pwsh >/dev/null 2>&1; then
  PS_SKILL="${WORK}/ps-skill"
  mkdir -p "${PS_SKILL}/bin"
  cp "${SKILL_SRC}/find_bin.ps1" "${PS_SKILL}/find_bin.ps1"
  printf 'v9.9.9\n' > "${PS_SKILL}/VERSION"
  # 先放 32 位 i386 PE：必须被 Test-MooxPeAmd64 拒绝
  write_fake_bin "${PS_SKILL}/bin/moox-cli-windows-amd64.exe" windows-386
  if (cd "${WORK}" && PROCESSOR_ARCHITECTURE=AMD64 MOOX_CLI_NO_DOWNLOAD=1 pwsh -NoProfile -Command '. "'"${PS_SKILL}"'/find_bin.ps1"' >/dev/null 2>&1); then
    fail "find_bin.ps1 不应接受 32 位 i386 PE"
  fi
  # 再放标准 64 位 AMD64 PE：验证单元素命中、相对路径 .\bin 命中及会话零污染
  write_fake_bin "${PS_SKILL}/bin/moox-cli-windows-amd64.exe" windows-amd64
  ps_out="$(cd "${WORK}" && PROCESSOR_ARCHITECTURE=AMD64 MOOX_CLI_NO_DOWNLOAD=1 pwsh -NoProfile -Command '
    Set-StrictMode -Version Latest
    $ErrorActionPreference = "Continue"
    . "'"${PS_SKILL}"'/find_bin.ps1" 3>$null
    if ($ErrorActionPreference -ne "Continue") { throw "polluted ErrorActionPreference" }
    if (Get-Variable -Name candidates -ErrorAction SilentlyContinue) { throw "leaked candidates variable" }
    Write-Output "$env:MOOX_PLATFORM|$env:MOOX_CLI"
  ')"
  [[ "${ps_out}" == "windows-amd64|$(cd "${PS_SKILL}" && pwd -P)/bin/moox-cli-windows-amd64.exe" ]] || fail "pwsh 执行 find_bin.ps1 单命中校验失败：${ps_out}"
fi

echo "PASS: skill multi-platform find_bin contract"
