#!/usr/bin/env bash
# 构建一个对外发布版本的全部产物（维护者执行；用户直接下载这些产物，不需要编译）。
# 版本号、tag、附件命名规范见 docs/部署与运维.md“发布新版本”，结束前按规范逐个核对附件名。
#
#   moox-cli_<版本>_<系统>_<架构>.tar.gz（Windows 为 .zip）  五个平台的命令行
#   moox-skill_<版本>.tar.gz / .zip                          轻量独立 Skill 包（纯文档与自举脚本，不含二进制，首次运行从 CNB 自动下载对应平台 CLI）
#   moox-bundle_<版本>_linux_amd64.tar.gz                    部署产物包：该提交的仓库文件快照 + 附件清单，不含服务器程序
#   moox-<组件>_<版本>_linux_amd64.tar.gz                    每个组件一个包（服务目录里的全部组件），
#                                                            只有 bin/ 下的二进制与配套命令行，目标机按需下载
#   moox-collector-scf_<版本>_linux_amd64                    云函数程序
#   SHA256SUMS
#
# 用法：scripts/release/build-release.sh v0.2.0 [输出目录，默认 dist/<版本>]
# 要求：工作区干净；本机有固定版本的 Go 与正在运行的 Docker（Storage 需要 CGO；admin 编译时也在 Docker 里按当前源码构建前端并内嵌）。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
die() { echo "build-release: $*" >&2; exit 1; }

VERSION="${1:-}"
[[ "${VERSION}" =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "版本号要写成 vX.Y.Z"
OUT="${2:-${ROOT}/dist/${VERSION}}"
[[ -z "$(git -C "${ROOT}" status --porcelain)" ]] || die "工作区有未提交的改动"
COMMIT="$(git -C "${ROOT}" rev-parse HEAD)"

go_version="$(tr -d '[:space:]' < "${ROOT}/.go-version")"
if [[ -d "${HOME}/.local/go${go_version}/bin" ]]; then
  export PATH="${HOME}/.local/go${go_version}/bin:${PATH}"
fi

# 发布产物去掉符号表，体积约减半；禁止 macOS tar 打入 AppleDouble 与 com.apple.provenance 扩展属性。
export GO_STRIP=1
export COPYFILE_DISABLE=1
TAR_OPTS=()
if tar --no-xattrs -cf /dev/null -T /dev/null 2>/dev/null; then
  TAR_OPTS+=(--no-xattrs)
fi

mkdir -p "${OUT}"
OUT="$(cd "${OUT}" && pwd)"
[[ -z "$(ls -A "${OUT}")" ]] || die "输出目录 ${OUT} 不是空的"
STAGE="$(mktemp -d "${TMPDIR:-/tmp}/moox-release.XXXXXX")"
trap 'rm -rf "${STAGE}"' EXIT

# 1. 服务器二进制。目标要覆盖服务目录里每个组件的 binary 与 tools（第 3 步按服务目录打包，缺文件会报出组件与文件名）：
#    admin 带 moox-admin-cli，host-gateway 带 moox-host-gateway-cli，collector、factor-mgr、storage 各带自己的 CLI。
BUNDLE="moox-${VERSION}"
mkdir -p "${STAGE}/${BUNDLE}"
git -C "${ROOT}" archive "${COMMIT}" | tar -x -C "${STAGE}/${BUNDLE}"

# 组件目标清单只有一份（scripts/build/targets.sh，storage 目标连带编出 moox-storage-cli）；发布另外要云函数程序。
source "${ROOT}/scripts/build/targets.sh"
server_targets=("${MOOX_SERVER_TARGETS[@]}" collector-scf)
VERSION="${VERSION}" GIT_COMMIT="${COMMIT:0:8}" \
  bash "${ROOT}/scripts/build/build-linux-local.sh" --out "${STAGE}/binaries" "${server_targets[@]}"

# 2. 各平台的 moox-cli
platforms=(darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64)
for platform in "${platforms[@]}"; do
  os="${platform%/*}" arch="${platform#*/}"
  dir="${STAGE}/cli-${os}-${arch}"
  TARGET_GOOS="${os}" TARGET_GOARCH="${arch}" CGO_ENABLED=0 BIN_DIR="${dir}" VERSION="${VERSION}" GIT_COMMIT="${COMMIT:0:8}" \
    bash "${ROOT}/scripts/build/build.sh" cli >&2
  name="moox-cli_${VERSION}_${os}_${arch}"
  if [[ "${os}" == "windows" ]]; then
    if command -v zip >/dev/null 2>&1; then
      (cd "${dir}" && zip -q "${OUT}/${name}.zip" moox-cli.exe)
    else
      (cd "${dir}" && python3 -I -m zipfile -c "${OUT}/${name}.zip" moox-cli.exe)
    fi
  else
    tar "${TAR_OPTS[@]}" -C "${dir}" -czf "${OUT}/${name}.tar.gz" moox-cli
  fi
done

# 3. 组件包：用本机的 moox-cli 按服务目录打包（每个组件一个包，组件到二进制的对应只从服务目录取），
#    文件排序、时间戳为 0，同一提交结果相同。输出 {"catalog_sha256": ..., "components": {<组件>: 包}} 给第 4 步写清单。
BINARIES="${STAGE}/binaries"
LOCAL_CLI="${STAGE}/cli-$(go env GOOS)-$(go env GOARCH)/moox-cli"
"${LOCAL_CLI}" setup package-components --binary-dir "${BINARIES}" --output-dir "${OUT}" \
  --version "${VERSION}" --goarch amd64 > "${STAGE}/components.json"
cp "${BINARIES}/moox-collector-scf" "${OUT}/moox-collector-scf_${VERSION}_linux_amd64"

# 4. 清单和产物包。bin/ 留空，用户把 moox-cli 解压到这里（或由 skills/moox/find_bin.sh 按当前平台自动下载）。
printf '%s\n' "${VERSION}" > "${STAGE}/${BUNDLE}/skills/moox/VERSION"
for ref_doc in "${STAGE}/${BUNDLE}/skills/moox/references"/*.md; do
  sed -E \
    -e "s/^VER=v[0-9]+\.[0-9]+\.[0-9]+$/VER=${VERSION}/" \
    -e "s/^\\\$Ver = \"v[0-9]+\.[0-9]+\.[0-9]+\"$/\$Ver = \"${VERSION}\"/" \
    "${ref_doc}" > "${ref_doc}.tmp"
  mv -f "${ref_doc}.tmp" "${ref_doc}"
done
git -C "${ROOT}" ls-files -z | python3 -I "${ROOT}/scripts/release/write-bundle-manifest.py" "${VERSION}" "${COMMIT}" \
  "${STAGE}/components.json" "${OUT}" "${OUT}/moox-collector-scf_${VERSION}_linux_amd64" "${STAGE}/${BUNDLE}/moox-bundle.json"
mkdir -p "${STAGE}/${BUNDLE}/bin"
tar "${TAR_OPTS[@]}" -C "${STAGE}" -czf "${OUT}/moox-bundle_${VERSION}_linux_amd64.tar.gz" "${BUNDLE}"
bash "${ROOT}/scripts/release/pack-skill.sh" "${VERSION}" "${OUT}" "${STAGE}/${BUNDLE}/skills/moox"

# 5. 附件名必须符合命名规范：moox-<产物>_<版本>_<系统>_<架构>.<tar.gz|zip>；
#    例外：云函数程序是唯一的裸可执行文件，独立 Skill 包是跨平台纯脚本/文档压缩包 moox-skill_<版本>.<tar.gz|zip>。
for path in "${OUT}"/*; do
  name="$(basename "${path}")"
  [[ "${name}" =~ ^moox-[a-z0-9]+(-[a-z0-9]+)*_${VERSION//./\\.}_(linux|darwin|windows)_(amd64|arm64)\.(tar\.gz|zip)$ ]] ||
    [[ "${name}" == "moox-collector-scf_${VERSION}_linux_amd64" ]] ||
    [[ "${name}" == "moox-skill_${VERSION}.tar.gz" ]] ||
    [[ "${name}" == "moox-skill_${VERSION}.zip" ]] ||
    die "附件名不符合命名规范：${name}"
done

(
  cd "${OUT}"
  if command -v shasum >/dev/null 2>&1; then
    LC_ALL=C shasum -a 256 ./*
  else
    LC_ALL=C sha256sum ./*
  fi | sed 's#  \./#  #' > "${STAGE}/SHA256SUMS"
)
mv -f "${STAGE}/SHA256SUMS" "${OUT}/SHA256SUMS"
echo "产物在 ${OUT}："
ls -lh "${OUT}"
