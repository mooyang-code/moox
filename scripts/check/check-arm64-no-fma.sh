#!/usr/bin/env bash
set -euo pipefail

# 校验 MooX 纯计算、因子与回测核心包在 linux/arm64 编译产物中不含任何融合乘加指令（FMADD/FMSUB/FNMADD/FNMSUB/FMLA/FMLS），
# 防止 arm64 与 amd64 跨架构浮点尾数漂移。
# 边界说明：本检查覆盖业务包源码的编译产物，不含 Go 标准库自身超越函数（如 math.Pow/Exp/Log/Erfc）的汇编实现。

ROOT_DIR="$(cd "$(dirname "$0")/../.." && pwd)"
cd "$ROOT_DIR"

MODULE_PREFIX="github.com/mooyang-code/moox"

TARGETS=(
    ./packages/stockrule
    ./packages/strategycore/dsl
    ./packages/strategycore/engine
    ./packages/strategycore/frame
    ./packages/strategycore/position
    ./packages/strategycore/period
    ./packages/strategycore/pool
    ./packages/strategycore/quant
    ./packages/strategycore/sim
    ./packages/factorexpr
    ./packages/factorexpr/exec
    ./packages/factorexpr/ops
    ./packages/factorexpr/panel
    ./packages/factorexpr/tool
    ./packages/perfmetrics
    ./packages/snapshot
)

TMP_CACHE="$(mktemp -d "${TMPDIR:-/tmp}/moox-arm64-fma-cache.XXXXXX")"
TMP_ASM="$(mktemp "${TMPDIR:-/tmp}/moox-arm64-fma-asm.XXXXXX")"
TMP_HITS="${TMP_ASM}.hits"
cleanup() {
    rm -rf "$TMP_CACHE" "$TMP_ASM" "$TMP_HITS"
}
trap cleanup EXIT

# 使用独立临时 GOCACHE 强制仅重编译目标包（不触发 stdlib 全量重编），并输出全部生产代码汇编。
GOCACHE="$TMP_CACHE" GOOS=linux GOARCH=arm64 go build -gcflags="./packages/...=-S" "${TARGETS[@]}" 2>"$TMP_ASM"

# 断言汇编输出非空且每个目标包均出现在编译输出中，防止 -gcflags 匹配失效时静默放行。
if [[ ! -s "$TMP_ASM" ]]; then
    echo "check-arm64-no-fma: 编译未输出任何汇编，请检查 -gcflags 与目标包列表" >&2
    exit 1
fi
for pkg in "${TARGETS[@]}"; do
    pkg_path="${MODULE_PREFIX}/${pkg#./}"
    if ! grep -Fqx "# ${pkg_path}" "$TMP_ASM"; then
        echo "check-arm64-no-fma: 汇编输出缺少目标包 ${pkg_path}，拒绝静默放行" >&2
        exit 1
    fi
done

# 匹配 arm64 标量/向量融合乘加指令（含可选 V 前缀），显式区分未命中（退出码 1）与 grep 自身报错（退出码 >= 2）。
rc=0
grep -nE $'\tV?F(N)?M(ADD|SUB|LA|LS)[SD]?' "$TMP_ASM" >"$TMP_HITS" || rc=$?
if [[ "$rc" -eq 0 ]]; then
    echo "check-arm64-no-fma: 检测到 arm64 融合乘加（FMA）指令，请用显式 float64(a * b) 隔离乘积舍入：" >&2
    head -n 40 "$TMP_HITS" >&2
    exit 1
elif [[ "$rc" -ne 1 ]]; then
    echo "check-arm64-no-fma: grep 扫描失败（退出码 ${rc}）" >&2
    exit 1
fi

echo "check-arm64-no-fma: OK (${#TARGETS[@]} packages, 0 arm64 FMA instructions)"
