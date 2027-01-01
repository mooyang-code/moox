#!/usr/bin/env bash
# 安装并校验固定版本的 proto/tRPC 代码生成工具（protoc、protoc-gen-go、goimports、trpc-open 及 trpc-open 配套工具），
# 且所有 Go 工具必须由仓库固定的 Go 版本（.go-version）编译，确保 PR CI（Linux）与自托管运行器（macOS）的
# make proto-check 产物逐字节一致（避免不同 Go 版本的 go/format 在 oneof 注释等处产生差异）。
set -euo pipefail

PROTOC_VERSION="36.2"
PROTOC_GEN_GO_VERSION="v1.33.0"
GOIMPORTS_VERSION="v0.24.0"
TRPC_CMDLINE_VERSION="v1.0.9"
GO_VERSION="$(go env GOVERSION)"

TOOLS_DIR="${MOOX_PROTO_TOOLS_DIR:-${HOME}/.local/moox-proto-tools}"
TOOLS_BIN="${TOOLS_DIR}/bin"
STAMP_FILE="${TOOLS_DIR}/.versions"
ASSETS_DIR="${HOME}/.trpc-cmdline-assets"
EXPECTED_STAMP="go=${GO_VERSION} protoc=${PROTOC_VERSION} protoc-gen-go=${PROTOC_GEN_GO_VERSION} goimports=${GOIMPORTS_VERSION} trpc-cmdline=${TRPC_CMDLINE_VERSION}"

go_bin_dir="$(go env GOPATH)/bin"
go_mod_cache="$(go env GOMODCACHE)"
mkdir -p "${TOOLS_BIN}" "${go_bin_dir}"

# 若配套工具已预装在 GOPATH/bin 或系统 PATH，软链进 TOOLS_BIN，确保只把 TOOLS_BIN 放到 PATH 最前即可自包含运行
# （避免 CI 把 GOPATH/bin 写进 GITHUB_PATH 时把旧 Go 版本编译的 protoc-gen-go 排到 TOOLS_BIN 前面）。
link_companion_tools() {
  local bin existing
  for bin in protoc-gen-validate protoc-gen-validate-go mockgen flatc; do
    if [[ -x "${TOOLS_BIN}/${bin}" ]]; then
      continue
    fi
    existing="$(PATH="${go_bin_dir}:${PATH}" command -v "${bin}" 2>/dev/null || true)"
    if [[ -n "${existing}" && "${existing}" != "${TOOLS_BIN}/${bin}" ]]; then
      ln -sf "${existing}" "${TOOLS_BIN}/${bin}"
    fi
  done
}

tools_ready_in_dir() {
  [[ -f "${STAMP_FILE}" ]] || return 1
  [[ "$(cat "${STAMP_FILE}")" == "${EXPECTED_STAMP}" ]] || return 1
  for bin in protoc protoc-gen-go goimports trpc-open protoc-gen-validate protoc-gen-validate-go mockgen flatc; do
    [[ -x "${TOOLS_BIN}/${bin}" ]] || return 1
  done
  [[ -f "${ASSETS_DIR}/VERSION" && "$(tr -d '[:space:]' < "${ASSETS_DIR}/VERSION")" == "${TRPC_CMDLINE_VERSION}" ]] || return 1
  return 0
}

# 自托管运行器若已在 PATH 预装完全一致的版本（含 Go 编译版本与 assets），直接复用，不走外网下载。
system_tools_match() {
  for bin in protoc protoc-gen-go goimports trpc-open protoc-gen-validate protoc-gen-validate-go mockgen flatc; do
    command -v "${bin}" >/dev/null 2>&1 || return 1
  done
  [[ "$(protoc --version 2>/dev/null || true)" == "libprotoc ${PROTOC_VERSION}" ]] || return 1
  [[ "$(protoc-gen-go --version 2>/dev/null || true)" == "protoc-gen-go ${PROTOC_GEN_GO_VERSION}" ]] || return 1
  [[ "$(trpc-open version 2>/dev/null || true)" == *"${TRPC_CMDLINE_VERSION}"* ]] || return 1
  [[ "$(go version -m "$(command -v protoc-gen-go)" 2>/dev/null | head -n 1 || true)" == *": ${GO_VERSION}" ]] || return 1
  [[ "$(go version -m "$(command -v goimports)" 2>/dev/null | head -n 1 || true)" == *": ${GO_VERSION}" ]] || return 1
  [[ -f "${ASSETS_DIR}/VERSION" && "$(tr -d '[:space:]' < "${ASSETS_DIR}/VERSION")" == "${TRPC_CMDLINE_VERSION}" ]] || return 1
  return 0
}

link_companion_tools

if tools_ready_in_dir; then
  echo "proto tools ready (cached): ${EXPECTED_STAMP}"
  exit 0
fi

if [[ "${MOOX_PROTO_TOOLS_FORCE_INSTALL:-0}" != "1" ]] && system_tools_match; then
  echo "proto tools ready (preinstalled): ${EXPECTED_STAMP}"
  exit 0
fi

install_protoc() {
  # 若本机 PATH 已有完全同版本的 protoc，直接软链复用，避免自托管运行器重复下载 GitHub Release。
  local existing_protoc
  existing_protoc="$(command -v protoc 2>/dev/null || true)"
  if [[ -n "${existing_protoc}" && "${existing_protoc}" != "${TOOLS_BIN}/protoc" && "$("${existing_protoc}" --version 2>/dev/null || true)" == "libprotoc ${PROTOC_VERSION}" ]]; then
    ln -sf "${existing_protoc}" "${TOOLS_BIN}/protoc"
    return 0
  fi

  local os arch zip_name base_url tmp_dir
  case "$(uname -s)" in
    Linux) os="linux" ;;
    Darwin) os="osx" ;;
    *) echo "unsupported OS for protoc: $(uname -s)" >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) arch="x86_64" ;;
    arm64|aarch64) arch="aarch_64" ;;
    *) echo "unsupported arch for protoc: $(uname -m)" >&2; exit 1 ;;
  esac
  zip_name="protoc-${PROTOC_VERSION}-${os}-${arch}.zip"
  base_url="https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/${zip_name}"
  tmp_dir="$(mktemp -d "${TMPDIR:-/tmp}/moox-protoc.XXXXXX")"
  trap 'rm -rf "${tmp_dir}"' RETURN

  local urls=(
    "${base_url}"
    "https://ghfast.top/${base_url}"
    "https://gh-proxy.com/${base_url}"
  )
  local downloaded=0
  for url in "${urls[@]}"; do
    echo "==> Downloading ${url}"
    if curl -fsSL --connect-timeout 15 --max-time 180 --retry 3 --retry-all-errors --retry-delay 3 -o "${tmp_dir}/${zip_name}" "${url}"; then
      downloaded=1
      break
    fi
  done
  if ((downloaded == 0)); then
    echo "下载 ${zip_name} 失败" >&2
    return 1
  fi

  python3 -c '
import os, sys, zipfile
zip_path, dst = sys.argv[1], sys.argv[2]
with zipfile.ZipFile(zip_path) as zf:
    zf.extractall(dst)
protoc_bin = os.path.join(dst, "bin", "protoc")
os.chmod(protoc_bin, 0o755)
' "${tmp_dir}/${zip_name}" "${TOOLS_DIR}"
}

go_install_retry() {
  local pkg="$1"
  local attempts="${MOOX_GO_DOWNLOAD_ATTEMPTS:-5}"
  for ((i = 1; i <= attempts; i++)); do
    if GOBIN="${TOOLS_BIN}" go install "${pkg}"; then
      return 0
    fi
    if ((i < attempts)); then
      echo "go install ${pkg} 第 ${i} 次失败，$((i * 10)) 秒后重试" >&2
      sleep $((i * 10))
    fi
  done
  echo "go install ${pkg} 重试 ${attempts} 次仍失败" >&2
  return 1
}

install_protoc
go_install_retry "google.golang.org/protobuf/cmd/protoc-gen-go@${PROTOC_GEN_GO_VERSION}"
go_install_retry "golang.org/x/tools/cmd/goimports@${GOIMPORTS_VERSION}"
go_install_retry "trpc.group/trpc-go/trpc-cmdline/trpc@${TRPC_CMDLINE_VERSION}"
mv -f "${TOOLS_BIN}/trpc" "${TOOLS_BIN}/trpc-open"
chmod 0755 "${TOOLS_BIN}/trpc-open"

# trpc-open setup 会释放 ~/.trpc-cmdline-assets 并安装未就绪的配套工具（protoc-gen-validate、mockgen、flatc）。
# 将 GOPATH 指向 TOOLS_DIR、同时保留原 GOMODCACHE，使所有配套工具一并落到 TOOLS_BIN 纳入缓存；
# TOOLS_BIN 排在 PATH 最前，保证 protoc / protoc-gen-go / goimports 始终保持上面的固定版本。
echo "==> Running trpc-open setup --force"
GOPATH="${TOOLS_DIR}" GOMODCACHE="${go_mod_cache}" PATH="${TOOLS_BIN}:${go_bin_dir}:${PATH}" trpc-open setup --force
link_companion_tools

printf '%s\n' "${EXPECTED_STAMP}" > "${STAMP_FILE}"
echo "proto tools installed: ${EXPECTED_STAMP}"
"${TOOLS_BIN}/protoc" --version
"${TOOLS_BIN}/protoc-gen-go" --version
"${TOOLS_BIN}/trpc-open" version
