#!/usr/bin/env bash
set -euo pipefail

# 校验 MooX 纯计算与回测核心包在 linux/arm64 编译产物中不含任何融合乘加指令（FMADD/FMSUB/FNMADD/FNMSUB），
# 防止 arm64 与 amd64 跨架构浮点尾数漂移。

ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT_DIR"

TARGETS=(
    ./packages/strategycore/dsl
    ./packages/strategycore/engine
    ./packages/strategycore/frame
    ./packages/strategycore/ledger
    ./packages/strategycore/pool
    ./packages/strategycore/quant
    ./packages/strategycore/sim
    ./packages/factorexpr/exec
    ./packages/factorexpr/ops
    ./packages/factorexpr/panel
    ./packages/perfmetrics
)

TMP_CACHE="$(mktemp -d "${TMPDIR:-/tmp}/moox-arm64-fma-cache.XXXXXX")"
TMP_ASM="$(mktemp "${TMPDIR:-/tmp}/moox-arm64-fma-asm.XXXXXX")"
cleanup() {
    rm -rf "$TMP_CACHE" "$TMP_ASM"
}
trap cleanup EXIT

# 使用独立临时 GOCACHE 强制仅重编译目标包（不触发 stdlib 全量重编），并输出全部生产代码汇编。
GOCACHE="$TMP_CACHE" GOOS=linux GOARCH=arm64 go build -gcflags="./packages/...=-S" "${TARGETS[@]}" 2>"$TMP_ASM"

# 匹配 arm64 标量/向量融合乘加指令（FMADDS/FMADDD/FMSUBS/FMSUBD/FNMADDS/FNMADDD/FNMSUBS/FNMSUBD/FMLAD/FMLSD 等）。
if grep -nE $'\tF(N)?M(ADD|SUB|LA|LS)[SD]?' "$TMP_ASM" >"${TMP_ASM}.hits"; then
    echo "check-arm64-no-fma: 检测到 arm64 融合乘加（FMA）指令，请用显式 float64(a * b) 隔离乘积舍入：" >&2
    head -n 40 "${TMP_ASM}.hits" >&2
    rm -f "${TMP_ASM}.hits"
    exit 1
fi
rm -f "${TMP_ASM}.hits"

echo "check-arm64-no-fma: OK (${#TARGETS[@]} packages, 0 arm64 FMA instructions)"
