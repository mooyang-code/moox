#!/usr/bin/env bash
# 构建目标清单：服务目录里每个组件一项，按构建顺序（含 CGO 的 storage 放最后）。
# build.sh 的 all 和 scripts/release/build-release.sh 都读这一份，不要再抄一遍。
# 每个目标连带构建自己的命令行（admin 带 moox-admin-cli、collector 带 moox-collector-cli、storage 带 moox-storage-cli 等），
# 单独的目标（cli、collector-scf、storage-primary 等）见 build.sh 里的分支与 docs/构建手册.md。
# 这份文件只给别的脚本 source，自己不做事。

MOOX_SERVER_TARGETS=(
  admin host-gateway eventbus egress-proxy logcenter
  collector collector-stream
  factor-mgr factor-engine archive-mgr archive-worker
  strategy trade monitor
  hostagent
  storage
)
