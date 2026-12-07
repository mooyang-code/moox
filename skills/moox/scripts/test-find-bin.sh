#!/usr/bin/env bash
# 契约与行为测试：验证 skills/moox/find_bin.sh 的 5 平台识别、bash/zsh source 兼容、
# 可执行文件魔数防误选、自动下载与 SHA256SUMS 校验、只读降级缓存、权限修复及 VERSION 一致性。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
SKILL_SRC="${ROOT}/skills/moox"
WORK="$(mktemp -d "${TMPDIR:-/tmp}/moox-find-bin-test.XXXXXX")"
trap 'chmod -R u+w "${WORK}" 2>/dev/null || true; rm -rf "${WORK}"' EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }

# 构造各平台真实前 20 字节魔数头，用于校验跨平台防误选逻辑。
write_fake_bin() {
  local path="$1" kind="$2"
  mkdir -p "$(dirname "${path}")"
  python3 -I -c '
import sys
path, kind = sys.argv[1], sys.argv[2]
headers = {
    "darwin-arm64":  bytes.fromhex("cffaedfe0c000001000000000200000000000000"),
    "darwin-amd64":  bytes.fromhex("cffaedfe07000001030000000200000000000000"),
    "linux-amd64":   bytes.fromhex("7f454c4602010100000000000000000002003e00"),
    "linux-arm64":   bytes.fromhex("7f454c460201010000000000000000000200b700"),
    "windows-amd64": bytes.fromhex("4d5a90000300000004000000ffff0000b8000000"),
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

# 不支持平台必须报错
if (cd "${WORK}" && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=FreeBSD MOOX_UNAME_M=riscv64 bash "${SKILL_BOX}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "不支持的平台 FreeBSD/riscv64 应报错"
fi

# 4. bash 与 zsh 下从任意目录 source，路径解析正确且不泄漏内部函数
bash_check="$(cd /tmp && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Linux MOOX_UNAME_M=x86_64 bash -c '
  source "$1"
  [[ "$SKILL_DIR" == "$2" ]] || exit 11
  [[ "$MOOX_SKILL_DIR" == "$2" ]] || exit 12
  ! declare -F _moox_download_cli >/dev/null 2>&1 || exit 13
  printf ok
' _ "${SKILL_BOX}/find_bin.sh" "$(cd "${SKILL_BOX}" && pwd -P)")"
[[ "${bash_check}" == "ok" ]] || fail "bash source 校验失败：${bash_check}"

if command -v zsh >/dev/null 2>&1; then
  zsh_check="$(cd /tmp && MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 zsh -c '
    source "$1"
    [[ "$SKILL_DIR" == "$2" ]] || exit 21
    [[ "$MOOX_PLATFORM" == "darwin-arm64" ]] || exit 22
    ! typeset -f _moox_download_cli >/dev/null 2>&1 || exit 23
    printf ok
  ' _ "${SKILL_BOX}/find_bin.sh" "$(cd "${SKILL_BOX}" && pwd -P)")"
  [[ "${zsh_check}" == "ok" ]] || fail "zsh source 校验失败：${zsh_check}"
fi

# 5. 跨平台魔数头防误选：当前目录放了 Linux ELF 的 ./bin/moox-cli，在 macOS 下不得误选
CROSS_CWD="${WORK}/cross-cwd"
CROSS_SKILL="${WORK}/cross-skill"
mkdir -p "${CROSS_CWD}/bin" "${CROSS_SKILL}"
cp "${SKILL_SRC}/find_bin.sh" "${CROSS_SKILL}/find_bin.sh"
write_fake_bin "${CROSS_CWD}/bin/moox-cli" linux-amd64
chmod +x "${CROSS_CWD}/bin/moox-cli"

if (cd "${CROSS_CWD}" && PATH="/usr/bin:/bin" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
    bash "${CROSS_SKILL}/find_bin.sh" --print >/dev/null 2>&1); then
  fail "Darwin/arm64 不应误选 ./bin/moox-cli 中的 Linux ELF 二进制"
fi

# 同平台（Linux/amd64）则应正确命中 ./bin/moox-cli
got_cross="$(cd "${CROSS_CWD}" && PATH="/usr/bin:/bin" MOOX_CLI_NO_DOWNLOAD=1 MOOX_UNAME_S=Linux MOOX_UNAME_M=x86_64 \
  bash "${CROSS_SKILL}/find_bin.sh" --print)"
[[ "${got_cross}" == "$(cd "${CROSS_CWD}" && pwd -P)/bin/moox-cli" ]] || fail "Linux/amd64 应命中 ./bin/moox-cli，得到 ${got_cross}"

# 6. 按需自动下载（tar.gz 与 zip）+ SHA256SUMS 校验 + 篡改拒绝 + 只读目录降级缓存
MIRROR="${WORK}/mirror"
mkdir -p "${MIRROR}/stage-mac" "${MIRROR}/stage-win"
write_fake_bin "${MIRROR}/stage-mac/moox-cli" darwin-arm64
tar -C "${MIRROR}/stage-mac" -czf "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz" moox-cli
write_fake_bin "${MIRROR}/stage-win/moox-cli.exe" windows-amd64
python3 -I -c '
import sys, zipfile
with zipfile.ZipFile(sys.argv[1], "w") as zf:
    zf.write(sys.argv[2], "moox-cli.exe")
' "${MIRROR}/moox-cli_v9.9.9_windows_amd64.zip" "${MIRROR}/stage-win/moox-cli.exe"

{
  printf '%s  %s\n' "$(sha256_of "${MIRROR}/moox-cli_v9.9.9_darwin_arm64.tar.gz")" "moox-cli_v9.9.9_darwin_arm64.tar.gz"
  printf '%s  %s\n' "$(sha256_of "${MIRROR}/moox-cli_v9.9.9_windows_amd64.zip")" "moox-cli_v9.9.9_windows_amd64.zip"
} > "${MIRROR}/SHA256SUMS"

DL_SKILL="${WORK}/dl-skill"
mkdir -p "${DL_SKILL}"
cp "${SKILL_SRC}/find_bin.sh" "${DL_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${DL_SKILL}/VERSION"

# 6a. macOS tar.gz 下载并落盘到 $SKILL_DIR/bin/
dl_mac="$(cd "${WORK}" && PATH="/usr/bin:/bin" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
  MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  bash "${DL_SKILL}/find_bin.sh" --print 2>/dev/null)"
[[ "${dl_mac}" == "$(cd "${DL_SKILL}" && pwd -P)/bin/moox-cli-darwin-arm64" ]] || fail "自动下载落盘路径不符：${dl_mac}"
[[ -x "${dl_mac}" ]] || fail "下载后的二进制应可执行"

# 6b. Windows zip 下载并落盘到 $SKILL_DIR/bin/
dl_win="$(cd "${WORK}" && PATH="/usr/bin:/bin" MOOX_UNAME_S=MINGW64_NT-10.0 MOOX_UNAME_M=x86_64 \
  MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  bash "${DL_SKILL}/find_bin.sh" --print 2>/dev/null)"
[[ "${dl_win}" == "$(cd "${DL_SKILL}" && pwd -P)/bin/moox-cli-windows-amd64.exe" ]] || fail "Windows 自动下载落盘路径不符：${dl_win}"

# 6c. 只读 Skill 目录自动降级缓存到 XDG_CACHE_HOME
RO_SKILL="${WORK}/ro-skill"
RO_CACHE="${WORK}/xdg-cache"
mkdir -p "${RO_SKILL}" "${RO_CACHE}"
cp "${SKILL_SRC}/find_bin.sh" "${RO_SKILL}/find_bin.sh"
printf 'v9.9.9\n' > "${RO_SKILL}/VERSION"
chmod 555 "${RO_SKILL}"

dl_ro="$(cd "${WORK}" && PATH="/usr/bin:/bin" XDG_CACHE_HOME="${RO_CACHE}" MOOX_UNAME_S=Darwin MOOX_UNAME_M=arm64 \
  MOOX_CLI_DOWNLOAD_BASE_URL="file://${MIRROR}" \
  bash "${RO_SKILL}/find_bin.sh" --print 2>/dev/null)"
chmod 755 "${RO_SKILL}"
[[ "${dl_ro}" == "$(cd "${RO_CACHE}" && pwd -P)/moox/cli/v9.9.9/moox-cli-darwin-arm64" ]] || fail "只读 Skill 降级缓存路径不符：${dl_ro}"

# 6d. 篡改 SHA256SUMS 必须拒绝且不落盘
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

echo "PASS: skill multi-platform find_bin contract"
