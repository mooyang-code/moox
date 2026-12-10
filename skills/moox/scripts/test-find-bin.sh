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

# 1. VERSION 格式及与 install.md / cli-bootstrap.md 的 VER 一致性
version_val="$(tr -d '[:space:]' < "${SKILL_SRC}/VERSION")"
[[ "${version_val}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || fail "VERSION 格式非法：${version_val}"
install_ver="$(grep -Eo '^VER=v[0-9]+\.[0-9]+\.[0-9]+$' "${SKILL_SRC}/references/install.md" | head -n 1 | cut -d= -f2)"
[[ "${version_val}" == "${install_ver}" ]] || fail "VERSION (${version_val}) 与 install.md VER (${install_ver}) 不一致"
bootstrap_ver="$(grep -Eo '^VER=v[0-9]+\.[0-9]+\.[0-9]+$' "${SKILL_SRC}/references/cli-bootstrap.md" | head -n 1 | cut -d= -f2)"
[[ "${version_val}" == "${bootstrap_ver}" ]] || fail "VERSION (${version_val}) 与 cli-bootstrap.md VER (${bootstrap_ver}) 不一致"
bootstrap_ps_ver="$(grep -Eo '^\$Ver = "v[0-9]+\.[0-9]+\.[0-9]+"$' "${SKILL_SRC}/references/cli-bootstrap.md" | head -n 1 | cut -d'"' -f2)"
[[ "${version_val}" == "${bootstrap_ps_ver}" ]] || fail "VERSION (${version_val}) 与 cli-bootstrap.md \$Ver (${bootstrap_ps_ver}) 不一致"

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

# 6b. 默认下载源优先 CNB+ CNB 失败自动回退 GitHub + 显式 github 失败回退 CNB（zsh NO_SH_WORD_SPLIT + fr_FR.UTF-8）
MOCK_BIN="${WORK}/mock-bin"
CURL_LOG="${WORK}/curl-calls.log"
mkdir -p "${MOCK_BIN}"
cat > "${MOCK_BIN}/curl" <<EOF
#!/usr/bin/env bash
out=""
url=""
while [[ \$# -gt 0 ]]; do
  case "\$1" in
    -o) out="\$2"; shift 2 ;;
    --max-time|--connect-timeout|--retry|--retry-delay) shift 2 ;;
    -*) shift ;;
    *) url="\$1"; shift ;;
  esac
done
# 若未拆词导致 URL 含空格，直接返回失败
[[ "\$url" != *" "* ]] || exit 22
printf 'GET|%s\n' "\$url" >> "${CURL_LOG}"
case "\$url" in
  https://cnb.cool/*)
    [[ "\${MOCK_CNB_FAIL:-0}" != "1" ]] || exit 22
    ;;
  https://github.com/*)
    [[ "\${MOCK_GITHUB_FAIL:-0}" != "1" ]] || exit 22
    ;;
  *)
    exit 22
    ;;
esac
case "\$url" in
  */moox-cli_v9.9.9_darwin_arm64.tar.gz)
    cp "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz" "\$out"
    exit 0
    ;;
  */SHA256SUMS)
    cp "${MIRROR}/SHA256SUMS" "\$out"
    exit 0
    ;;
esac
exit 22
EOF
chmod +x "${MOCK_BIN}/curl"

# 6b-1: 未设置 MOOX_CLI_DOWNLOAD_SOURCE 时默认直接走 CNB（即便 github 全部挂掉也一次成功）
CNB_DEFAULT_SKILL="${WORK}/cnb-default-skill"
mkdir -p "${CNB_DEFAULT_SKILL}"
cp "${SKILL_SRC}/find_bin.sh" "${CNB_DEFAULT_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${CNB_DEFAULT_SKILL}/VERSION"
: > "${CURL_LOG}"
cnb_def_dl="$(cd "${WORK}" && env -u MOOX_CLI_DOWNLOAD_SOURCE -u MOOX_CLI_DOWNLOAD_BASE_URL MOCK_GITHUB_FAIL=1 PATH="${MOCK_BIN}:${PATH}" \
  MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 bash "${CNB_DEFAULT_SKILL}/find_bin.sh" --print 2>/dev/null)"
[[ "${cnb_def_dl}" == "$(cd "${CNB_DEFAULT_SKILL}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "默认 CNB 优先下载失败：${cnb_def_dl}"
grep -Fq 'GET|https://cnb.cool/mooyang-code/moox/-/releases/download/v9.9.9/moox-cli_v9.9.9_darwin_arm64.tar.gz' "${CURL_LOG}" || fail "默认下载未命中 CNB 地址"
! grep -Fq 'github.com' "${CURL_LOG}" || fail "CNB 可用时默认下载不应请求 github.com：$(cat "${CURL_LOG}")"

# 6b-2: 非法 MOOX_CLI_DOWNLOAD_SOURCE 必须明确报错退出
BAD_SRC_SKILL="${WORK}/bad-src-skill"
mkdir -p "${BAD_SRC_SKILL}"
cp "${SKILL_SRC}/find_bin.sh" "${BAD_SRC_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${BAD_SRC_SKILL}/VERSION"
if (cd "${WORK}" && MOOX_CLI_DOWNLOAD_SOURCE=bogus PATH="${MOCK_BIN}:${PATH}" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    bash "${BAD_SRC_SKILL}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "非法 MOOX_CLI_DOWNLOAD_SOURCE=bogus 应失败"
fi

# 6b-3: zsh 默认 NO_SH_WORD_SPLIT + 非 C Locale (fr_FR.UTF-8)：默认 CNB 失败时自动回退 GitHub 成功；显式 github 失败时回退 CNB 成功
if command -v zsh >/dev/null 2>&1; then
  ZSH_FALLBACK_GH="${WORK}/zsh-fallback-gh"
  mkdir -p "${ZSH_FALLBACK_GH}"
  cp "${SKILL_SRC}/find_bin.sh" "${ZSH_FALLBACK_GH}/find_bin.sh"
  printf 'v9.9.9\n' > "${ZSH_FALLBACK_GH}/VERSION"
  : > "${CURL_LOG}"
  zsh_gh="$(cd "${WORK}" && env -u MOOX_CLI_DOWNLOAD_SOURCE -u MOOX_CLI_DOWNLOAD_BASE_URL MOCK_CNB_FAIL=1 LC_ALL=fr_FR.UTF-8 PATH="${MOCK_BIN}:${PATH}" \
    MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    zsh -c 'source "$1" 2>/dev/null && printf "%s" "$MOOX_CLI"' _ "${ZSH_FALLBACK_GH}/find_bin.sh" || true)"
  [[ "${zsh_gh}" == "$(cd "${ZSH_FALLBACK_GH}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "默认 CNB 失败回退 GitHub 失败：${zsh_gh}"
  first_call="$(head -n 1 "${CURL_LOG}")"
  [[ "${first_call}" == *"https://cnb.cool/"* ]] || fail "默认源应先尝试 cnb.cool，实际首条请求：${first_call}"
  grep -Fq 'GET|https://github.com/mooyang-code/moox/releases/download/v9.9.9/moox-cli_v9.9.9_darwin_arm64.tar.gz' "${CURL_LOG}" || fail "CNB 失败后未回退到 github.com"

  ZSH_DL_SKILL="${WORK}/zsh-dl-skill"
  mkdir -p "${ZSH_DL_SKILL}"
  cp "${SKILL_SRC}/find_bin.sh" "${ZSH_DL_SKILL}/find_bin.sh"
  printf 'v9.9.9\n' > "${ZSH_DL_SKILL}/VERSION"
  zsh_dl="$(cd "${WORK}" && MOCK_GITHUB_FAIL=1 LC_ALL=fr_FR.UTF-8 PATH="${MOCK_BIN}:${PATH}" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    MOOX_CLI_DOWNLOAD_SOURCE=github \
    zsh -c 'source "$1" 2>/dev/null && printf "%s" "$MOOX_CLI"' _ "${ZSH_DL_SKILL}/find_bin.sh" || true)"
  [[ "${zsh_dl}" == "$(cd "${ZSH_DL_SKILL}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "zsh github->cnb 双源回退下载失败：${zsh_dl}"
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

# 8. find_bin.ps1 关键防回归静态断言（含 UTF-8 BOM 以兼容 Windows PowerShell 5.1；若本机装有 pwsh 则一并执行动态测试）
ps1_bom="$(python3 -I -c 'import sys; print(open(sys.argv[1], "rb").read(3).hex())' "${SKILL_SRC}/find_bin.ps1")"
[[ "${ps1_bom}" == "efbbbf" ]] || fail "find_bin.ps1 缺少 UTF-8 BOM（Windows PowerShell 5.1 解析中文会触发语法崩溃）：${ps1_bom}"
grep -Fq '$candidates = @(' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 缺少外层 @(...) 数组包裹"
grep -Fq '$candidates.Length -gt 0' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 应使用 .Length 判断数组非空"
grep -Fq '} $PSCommandPath' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 应使用 & { ... } \$PSCommandPath 隔离调用方作用域"
grep -Fq '[System.IO.File]::Open($item.FullName' "${SKILL_SRC}/find_bin.ps1" || fail "find_bin.ps1 打开 PE 头应传 \$item.FullName 而非相对路径"

# 8a. find_bin.sh 对带 UTF-8 BOM 的 VERSION / .version 兼容及失败退出时彻底清理 SKILL_DIR / BIN
BOM_SKILL="${WORK}/bom-skill"
mkdir -p "${BOM_SKILL}/bin"
cp "${SKILL_SRC}/find_bin.sh" "${BOM_SKILL}/find_bin.sh"
python3 -I -c 'import sys; open(sys.argv[1],"wb").write(b"\xef\xbb\xbfv9.9.9\r\n")' "${BOM_SKILL}/VERSION"
write_fake_bin "${BOM_SKILL}/bin/moox-cli-darwin-arm64" darwin-arm64
python3 -I -c 'import sys; open(sys.argv[1],"wb").write(b"\xef\xbb\xbfv9.9.9\r\n")' "${BOM_SKILL}/bin/moox-cli-darwin-arm64.version"
bom_got="$(cd "${WORK}" && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 bash "${BOM_SKILL}/find_bin.sh" --print)"
[[ "${bom_got}" == "$(cd "${BOM_SKILL}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "带 UTF-8 BOM 的 VERSION/.version 解析失败：${bom_got}"

abort_leak="$(cd "${WORK}" && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=FreeBSD MOOX_UNAME_M=riscv64 bash -c '
  source "$1" 2>/dev/null || true
  printf "%s|%s|%s" "${SKILL_DIR:-}" "${BIN:-}" "${MOOX_CLI:-}"
' _ "${BOM_SKILL}/find_bin.sh")"
[[ "${abort_leak}" == "||" ]] || fail "find_bin.sh 失败返回后残留了导出变量：${abort_leak}"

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

  # 验证在 PowerShell 会话内部 Set-Location（$PWD != [Environment]::CurrentDirectory）时，.\bin 相对路径候选不会触发 .NET FileNotFoundException
  PS_CWD_SUB="${WORK}/ps-cwd-sub"
  PS_EMPTY_SKILL="${WORK}/ps-empty-skill"
  mkdir -p "${PS_CWD_SUB}/bin" "${PS_EMPTY_SKILL}"
  cp "${SKILL_SRC}/find_bin.ps1" "${PS_EMPTY_SKILL}/find_bin.ps1"
  printf 'v9.9.9\n' > "${PS_EMPTY_SKILL}/VERSION"
  write_fake_bin "${PS_CWD_SUB}/bin/moox-cli.exe" windows-amd64
  ps_cwd_out="$(cd "${WORK}" && PROCESSOR_ARCHITECTURE=AMD64 MOOX_CLI_NO_DOWNLOAD=1 pwsh -NoProfile -Command '
    Set-Location -LiteralPath "'"${PS_CWD_SUB}"'"
    . "'"${PS_EMPTY_SKILL}"'/find_bin.ps1" 3>$null
    Write-Output "$env:MOOX_CLI"
  ')"
  [[ "${ps_cwd_out}" == "$(cd "${PS_CWD_SUB}" && pwd -P)/bin/moox-cli.exe" ]] || fail "pwsh Set-Location 后 .\bin 相对路径解析失败：${ps_cwd_out}"

  # 验证 find_bin.ps1 对非法 MOOX_CLI_DOWNLOAD_SOURCE 抛错拦截
  PS_DL_SKILL="${WORK}/ps-dl-skill"
  mkdir -p "${PS_DL_SKILL}"
  cp "${SKILL_SRC}/find_bin.ps1" "${PS_DL_SKILL}/find_bin.ps1"
  printf 'v9.9.9\n' > "${PS_DL_SKILL}/VERSION"
  if (cd "${WORK}" && PROCESSOR_ARCHITECTURE=AMD64 MOOX_CLI_DOWNLOAD_SOURCE=bogus pwsh -NoProfile -Command '. "'"${PS_DL_SKILL}"'/find_bin.ps1"' >/dev/null 2>&1); then
    fail "find_bin.ps1 非法 MOOX_CLI_DOWNLOAD_SOURCE=bogus 应报错"
  fi
fi

# 9. 独立 Skill 打包脚本（scripts/release/pack-skill.sh）契约与解压后从 CNB 自举闭环测试
DIRTY_SKILL_SRC="${WORK}/dirty-skill-src"
cp -R "${SKILL_SRC}" "${DIRTY_SKILL_SRC}"
mkdir -p "${DIRTY_SKILL_SRC}/bin" "${DIRTY_SKILL_SRC}/scripts/__pycache__"
write_fake_bin "${DIRTY_SKILL_SRC}/bin/moox-cli-darwin-arm64" darwin-arm64
write_fake_bin "${DIRTY_SKILL_SRC}/moox-cli" linux-amd64
printf 'junk' > "${DIRTY_SKILL_SRC}/.DS_Store"
printf 'pyc' > "${DIRTY_SKILL_SRC}/scripts/__pycache__/factor_py_check.cpython-312.pyc"
# 故意把源文档和 find_bin.sh 改成 CRLF 换行，验证 pack-skill.sh 自动转 LF 并成功完成 VER / $Ver 印章
python3 -I - "${DIRTY_SKILL_SRC}" <<'PY'
import os, sys
root = sys.argv[1]
for rel in ("find_bin.sh", "references/install.md", "references/cli-bootstrap.md"):
    p = os.path.join(root, rel)
    raw = open(p, "rb").read().replace(b"\r\n", b"\n").replace(b"\n", b"\r\n")
    open(p, "wb").write(raw)
PY

PACK_OUT="${WORK}/packed-skill-out"
bash "${ROOT}/scripts/release/pack-skill.sh" v9.9.9 "${PACK_OUT}" "${DIRTY_SKILL_SRC}"
[[ -s "${PACK_OUT}/moox-skill_v9.9.9.tar.gz" ]] || fail "未生成 moox-skill_v9.9.9.tar.gz"
[[ -s "${PACK_OUT}/moox-skill_v9.9.9.zip" ]] || fail "未生成 moox-skill_v9.9.9.zip"

# 校验 .tar.gz 与 .zip 内部结构、权限位、版本注入及零二进制/零测试脚本/零隐藏文件保证
python3 -I - "${PACK_OUT}/moox-skill_v9.9.9.tar.gz" "${PACK_OUT}/moox-skill_v9.9.9.zip" <<'PY'
import sys, tarfile, zipfile

tar_path, zip_path = sys.argv[1:3]

def assert_entries(names, kind):
    assert names, f"{kind} 为空"
    for n in names:
        assert n == "moox" or n.startswith("moox/"), f"{kind} 存在非 moox/ 顶层条目：{n}"
        assert "/." not in n and "__pycache__" not in n, f"{kind} 混入隐藏或缓存文件：{n}"
        assert not n.startswith("moox/bin") and "moox-cli" not in n.split("/")[-1], f"{kind} 混入 CLI 二进制：{n}"
        assert not n.startswith("moox/scripts/test-"), f"{kind} 混入仓库测试脚本：{n}"
        assert not n.startswith("moox/config"), f"{kind} 混入 config 目录：{n}"
    for req in ("moox/SKILL.md", "moox/VERSION", "moox/find_bin.sh", "moox/find_bin.ps1",
                "moox/references/install.md", "moox/references/cli-bootstrap.md", "moox/scripts/factor-expr.sh"):
        assert req in names, f"{kind} 缺少核心条目：{req}"

with tarfile.open(tar_path, "r:gz") as tf:
    members = tf.getmembers()
    assert_entries([m.name.rstrip("/") for m in members], "tar.gz")
    by_name = {m.name: m for m in members}
    assert (by_name["moox/find_bin.sh"].mode & 0o111) == 0o111, "tar.gz 中 find_bin.sh 缺少可执行权限"
    assert (by_name["moox/scripts/factor-expr.sh"].mode & 0o111) == 0o111, "tar.gz 中 scripts/factor-expr.sh 缺少可执行权限"
    ver_txt = tf.extractfile("moox/VERSION").read().decode("utf-8").strip()
    assert ver_txt == "v9.9.9", f"tar.gz VERSION 未印章为 v9.9.9：{ver_txt}"
    inst_txt = tf.extractfile("moox/references/install.md").read().decode("utf-8")
    boot_txt = tf.extractfile("moox/references/cli-bootstrap.md").read().decode("utf-8")
    assert "\nVER=v9.9.9\n" in inst_txt, "tar.gz install.md VER 未更新为 v9.9.9"
    assert "\nVER=v9.9.9\n" in boot_txt, "tar.gz cli-bootstrap.md VER 未更新为 v9.9.9"
    assert '\n$Ver = "v9.9.9"\n' in boot_txt, "tar.gz cli-bootstrap.md $Ver 未更新为 v9.9.9"
    sh_bytes = tf.extractfile("moox/find_bin.sh").read()
    assert b"\r" not in sh_bytes, "tar.gz find_bin.sh 残留了 CR 换行符"
    ps1_bytes = tf.extractfile("moox/find_bin.ps1").read()
    assert ps1_bytes.startswith(b"\xef\xbb\xbf"), "tar.gz find_bin.ps1 缺少 UTF-8 BOM"

with zipfile.ZipFile(zip_path, "r") as zf:
    infos = zf.infolist()
    assert_entries([i.filename.rstrip("/") for i in infos], "zip")
    zby = {i.filename: i for i in infos}
    find_mode = (zby["moox/find_bin.sh"].external_attr >> 16) & 0o777
    assert (find_mode & 0o111) == 0o111, f"zip 中 find_bin.sh Unix 权限位缺失：{oct(find_mode)}"
    assert zf.read("moox/VERSION").decode("utf-8").strip() == "v9.9.9", "zip VERSION 未印章为 v9.9.9"
    assert zf.read("moox/find_bin.ps1").startswith(b"\xef\xbb\xbf"), "zip find_bin.ps1 缺少 UTF-8 BOM"
PY

# 反向安全门禁：若混入敏感 .toml、moox.secrets.sh、moox.backup、无后缀私钥或伪装成脚本的 ELF 二进制，pack-skill.sh 必须拒绝打包
for bad_case in toml secret_sh backup privkey elf; do
  BAD_PACK_SRC="${WORK}/leak-${bad_case}-src"
  cp -R "${SKILL_SRC}" "${BAD_PACK_SRC}"
  case "${bad_case}" in
    toml)      printf 'secret = "x"\n' > "${BAD_PACK_SRC}/moox.secrets.toml" ;;
    secret_sh) printf '#!/bin/sh\nexport SECRET=1\n' > "${BAD_PACK_SRC}/scripts/moox.secrets.sh" ;;
    backup)    printf 'encrypted-backup' > "${BAD_PACK_SRC}/moox.backup" ;;
    privkey)   printf -- '-----BEGIN OPENSSH PRIVATE KEY-----\nfake\n-----END OPENSSH PRIVATE KEY-----\n' > "${BAD_PACK_SRC}/moox_ed25519_copy" ;;
    elf)       write_fake_bin "${BAD_PACK_SRC}/scripts/sneaky_helper" linux-amd64 ;;
  esac
  if bash "${ROOT}/scripts/release/pack-skill.sh" v9.9.9 "${WORK}/leak-out-${bad_case}" "${BAD_PACK_SRC}" >/dev/null 2>&1; then
    fail "pack-skill.sh 应拒绝危险输入场景：${bad_case}"
  fi
done

# 端到端验证：将打包出的 moox-skill_v9.9.9.tar.gz 解压到全新 Agent 技能目录，在空工作目录下首次 source 自动从 CNB 拉取 v9.9.9 CLI
# 先恢复上面 6e 测试改坏的 MIRROR/SHA256SUMS
{
  printf '%s  *%s\r\n' "$(sha256_of "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz")" "moox-cli_v9.9.9_darwin_arm64.tar.gz"
  printf '%s  %s\r\n' "$(sha256_of "${MIRROR}/moox-cli_v9.9.9_windows_amd64.zip")" "moox-cli_v9.9.9_windows_amd64.zip"
} > "${MIRROR}/SHA256SUMS"
AGENT_SKILLS_DIR="${WORK}/agent-skills"
EMPTY_USER_CWD="${WORK}/empty-user-cwd"
mkdir -p "${AGENT_SKILLS_DIR}" "${EMPTY_USER_CWD}"
tar -xzf "${PACK_OUT}/moox-skill_v9.9.9.tar.gz" -C "${AGENT_SKILLS_DIR}"
e2e_cli="$(cd "${EMPTY_USER_CWD}" && env -u MOOX_CLI_DOWNLOAD_SOURCE -u MOOX_CLI_DOWNLOAD_BASE_URL MOCK_GITHUB_FAIL=1 \
  PATH="${MOCK_BIN}:${PATH}" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
  bash -c 'source "$1" 2>/dev/null && printf "%s" "$MOOX_CLI"' _ "${AGENT_SKILLS_DIR}/moox/find_bin.sh")"
[[ "${e2e_cli}" == "$(cd "${AGENT_SKILLS_DIR}/moox" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "独立 Skill 包解压后首次从 CNB 自举 CLI 失败：${e2e_cli}"

# 10. 独立 Skill 自动更新：只对发布包生效，限频，失败不影响加载
UPD_MIRROR="${WORK}/update-mirror"
mkdir -p "${UPD_MIRROR}/latest/download" "${UPD_MIRROR}/download/v9.9.9"
cp "${PACK_OUT}/moox-skill_v9.9.9.tar.gz" "${UPD_MIRROR}/download/v9.9.9/"
printf '%s  moox-skill_v9.9.9.tar.gz\n' "$(sha256_of "${PACK_OUT}/moox-skill_v9.9.9.tar.gz")" > "${UPD_MIRROR}/latest/download/SHA256SUMS"
bash "${ROOT}/scripts/release/pack-skill.sh" v9.9.8 "${WORK}/packed-old" "${SKILL_SRC}"

# 解压一份旧版发布包；$1 是安装目录名
install_old_skill() {
  rm -rf "${WORK}/upd-$1"
  mkdir -p "${WORK}/upd-$1"
  tar -xzf "${WORK}/packed-old/moox-skill_v9.9.8.tar.gz" -C "${WORK}/upd-$1"
  printf '%s' "${WORK}/upd-$1/moox"
}

# 用指定 shell 加载；其余参数是附加环境变量
load_skill() {
  local shell="$1" skill="$2"; shift 2
  (cd "${EMPTY_USER_CWD}" && env -u MOOX_CLI_DOWNLOAD_SOURCE \
    MOOX_SKILL_UPDATE_BASE_URL="file://${UPD_MIRROR}" MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
    MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 "$@" \
    "${shell}" -c 'source "$1" && printf "%s|%s" "$(cat "$SKILL_DIR/VERSION")" "$MOOX_CLI"' _ "${skill}/find_bin.sh" 2>"${WORK}/upd.log")
}

for upd_shell in bash zsh; do
  command -v "${upd_shell}" >/dev/null 2>&1 || continue
  skill="$(install_old_skill "newer-${upd_shell}")"
  mkdir -p "${skill}/bin"
  printf 'keep\n' > "${skill}/bin/keep-me"
  out="$(load_skill "${upd_shell}" "${skill}")" || fail "${upd_shell} 自动更新时加载失败：$(cat "${WORK}/upd.log")"
  [[ "${out}" == "v9.9.9|$(cd "${skill}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "${upd_shell} 自动更新结果不符：${out}"
  grep -q '^VER=v9.9.9$' "${skill}/references/install.md" || fail "${upd_shell} 自动更新未替换 references"
  [[ -f "${skill}/bin/keep-me" ]] || fail "${upd_shell} 自动更新动了 bin/"
  [[ -x "${skill}/find_bin.sh" ]] || fail "${upd_shell} 自动更新后 find_bin.sh 丢了可执行权限"
  [[ -z "$(find "${skill}/bin" -name '.update.*')" ]] || fail "${upd_shell} 自动更新残留临时目录"
  grep -q '自动更新到 v9.9.9' "${WORK}/upd.log" || fail "${upd_shell} 自动更新没有提示"
  [[ "$(sed -n 2p "${skill}/bin/.latest-version")" == "v9.9.9" ]] || fail "${upd_shell} 未缓存远端版本号"
done

# --print 模式（边执行边读脚本）下更新自身，标准输出仍只有路径
skill="$(install_old_skill print)"
out="$(cd "${EMPTY_USER_CWD}" && MOOX_SKILL_UPDATE_BASE_URL="file://${UPD_MIRROR}" MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 bash "${skill}/find_bin.sh" --print 2>/dev/null)"
[[ "${out}" == "$(cd "${skill}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "--print 模式自动更新输出不符：${out}"

# 不应更新的场景
expect_no_update() {
  local why="$1" skill="$2"; shift 2
  load_skill bash "${skill}" "$@" >/dev/null || true
  [[ "$(cat "${skill}/VERSION")" == "v9.9.8" ]] || fail "${why} 时不应更新"
}
expect_no_update "关闭开关" "$(install_old_skill off)" MOOX_SKILL_AUTO_UPDATE=0
expect_no_update "指定版本" "$(install_old_skill pinned)" MOOX_CLI_VERSION=v9.9.9
expect_no_update "禁止下载" "$(install_old_skill offline)" MOOX_CLI_NO_DOWNLOAD=1
skill="$(install_old_skill unmarked)"
rm "${skill}/RELEASE_PACKAGE"
expect_no_update "非发布包" "${skill}"
[[ ! -e "${skill}/bin/.latest-version" ]] || fail "非发布包不应检查更新"
skill="$(install_old_skill throttled)"
mkdir -p "${skill}/bin"
printf '%s\nv9.9.8\n' "$(($(date +%s) - 10700))" > "${skill}/bin/.latest-version"
expect_no_update "版本号缓存未过期" "${skill}"
skill="$(install_old_skill expired)"
mkdir -p "${skill}/bin"
printf '%s\nv9.9.8\n' "$(($(date +%s) - 10900))" > "${skill}/bin/.latest-version"
load_skill bash "${skill}" >/dev/null || fail "缓存过期后加载失败"
[[ "$(cat "${skill}/VERSION")" == "v9.9.9" ]] || fail "缓存超过 3 小时应重新查询并更新"
expect_no_update "更新地址不通" "$(install_old_skill unreachable)" MOOX_SKILL_UPDATE_BASE_URL="file://${WORK}/no-such-dir"

# 校验和不符时沿用旧版
printf '%064d  moox-skill_v9.9.9.tar.gz\n' 0 > "${UPD_MIRROR}/latest/download/SHA256SUMS"
expect_no_update "校验和不符" "$(install_old_skill badsum)"
grep -q '自动更新到 v9.9.9 失败' "${WORK}/upd.log" || fail "校验和不符时应提示更新失败"

# 远端不高于本地时不动任何文件
printf '%s  moox-skill_v9.9.9.tar.gz\n' "$(sha256_of "${PACK_OUT}/moox-skill_v9.9.9.tar.gz")" > "${UPD_MIRROR}/latest/download/SHA256SUMS"
skill="$(install_old_skill ahead)"
printf 'v9.9.10\n' > "${skill}/VERSION"
printf 'local\n' >> "${skill}/SKILL.md"
load_skill bash "${skill}" >/dev/null || true
[[ "$(cat "${skill}/VERSION")" == "v9.9.10" && "$(tail -n 1 "${skill}/SKILL.md")" == "local" ]] || fail "远端版本较低时不应更新"

echo "PASS: skill multi-platform find_bin & standalone skill package contract"
