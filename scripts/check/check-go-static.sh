#!/usr/bin/env bash
# Go 静态检查：staticcheck 的 SA*（错误用法）与 U1000（没人用的声明），deadcode 找从程序和测试都走不到的函数。
# 两个工具用当前的 Go 现场编译，版本固定；SA1019（用了标记弃用的接口）不查。生成的 *.pb.go 不查。
set -euo pipefail

STATICCHECK=honnef.co/go/tools/cmd/staticcheck@v0.8.2
DEADCODE=golang.org/x/tools/cmd/deadcode@v0.54.0

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"
packages=(./modules/... ./packages/... ./tools/...)
work="$(mktemp -d)"
trap 'rm -rf "${work}"' EXIT

# 工具本身下载、编译失败要和“查出问题”分开：先装好再跑。
for tool in "${STATICCHECK}" "${DEADCODE}"; do
  for attempt in 1 2 3; do
    if GOBIN="${work}" go install "${tool}"; then break; fi
    if ((attempt == 3)); then echo "安装 ${tool} 失败" >&2; exit 1; fi
    sleep $((attempt * 5))
  done
done

failed=0
# 退出码不为 0 而没有列出问题，是没检查成（加载包失败、缓存目录建不了），不能当成通过。
code=0
"${work}/staticcheck" -checks 'SA*,-SA1019,U1000' "${packages[@]}" >"${work}/static.txt" || code=$?
if ((code > 1)) || { ((code)) && [[ ! -s "${work}/static.txt" ]]; }; then echo "staticcheck 没有跑成（退出码 ${code}）" >&2; exit 1; fi
if grep -v '\.pb\.go:' "${work}/static.txt" >&2; then
  echo 'staticcheck 查出上面的问题；确实需要保留时写 //lint:ignore <编号> <原因>' >&2
  failed=1
fi
"${work}/deadcode" -test "${packages[@]}" >"${work}/dead.txt"
if [[ -s "${work}/dead.txt" ]]; then
  cat "${work}/dead.txt" >&2
  echo 'deadcode 查出上面没人调用的函数，删掉或接上调用' >&2
  failed=1
fi
if ((failed)); then exit 1; fi
echo '==> Go 静态检查通过'
