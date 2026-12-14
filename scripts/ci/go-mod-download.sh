#!/usr/bin/env bash
# 把根目录 go.mod 编译和测试要用的全部依赖先下载进模块缓存，之后的编译、测试不再联网下载。
# 托管运行器访问 proxy.golang.org 偶尔会断（stream error / INTERNAL_ERROR），失败时退避重试；
# 已下载的模块留在缓存里，重试只补缺的。
set -euo pipefail

attempts="${MOOX_GO_DOWNLOAD_ATTEMPTS:-5}"
for ((i = 1; i <= attempts; i++)); do
  if go mod download; then
    exit 0
  fi
  if ((i < attempts)); then
    echo "go mod download 第 ${i} 次失败，$((i * 10)) 秒后重试" >&2
    sleep $((i * 10))
  fi
done
echo "go mod download 重试 ${attempts} 次仍失败" >&2
exit 1
