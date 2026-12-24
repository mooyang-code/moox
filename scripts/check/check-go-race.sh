#!/usr/bin/env bash
# 竞态检测：只跑并发多的几处（交易、策略、行情推送）。比普通测试慢很多，由 race 工作流每天跑一次。
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
cd "${ROOT}"
go test -race -count=1 -timeout 40m ./modules/trade/internal/... ./modules/strategy/internal/... ./modules/collector/internal/stream/...
