#!/usr/bin/env bash
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)
WORK_DIR=$(mktemp -d)
NATS_URL=""
NATS_PID=""
TRADE_PID=""

cleanup() {
  if [[ -n "$TRADE_PID" ]]; then
    kill "$TRADE_PID" 2>/dev/null || true
    wait "$TRADE_PID" 2>/dev/null || true
  fi
  if [[ -n "$NATS_PID" ]]; then
    kill "$NATS_PID" 2>/dev/null || true
    wait "$NATS_PID" 2>/dev/null || true
  fi
  rm -rf "$WORK_DIR"
}
trap cleanup EXIT

# 端口探测用 bash 自带的 /dev/tcp：编译镜像和精简的 CI 环境里没有 nc。
port_open() { (exec 3<>"/dev/tcp/127.0.0.1/$1") 2>/dev/null; }

(
  cd "$ROOT/modules/eventbus"
  go build -o "$WORK_DIR/nats-server" github.com/nats-io/nats-server/v2
)
# 端口由 nats-server 自选（-p -1），实际地址从它写出的端口文件读回：CI runner 就在本机，
# 固定端口会和本地同时跑的 make verify 撞上。
"$WORK_DIR/nats-server" \
  -js -a 127.0.0.1 -p -1 --ports_file_dir "$WORK_DIR" -sd "$WORK_DIR/jetstream" \
  >"$WORK_DIR/nats.log" 2>&1 &
NATS_PID=$!
PORTS_FILE="$WORK_DIR/nats-server_${NATS_PID}.ports"

for _ in $(seq 1 120); do
  # 端口文件形如 {"nats":["nats://127.0.0.1:54321"]}；连同右引号一起匹配，不会读到写了一半的端口号。
  NATS_URL=$(grep -o '"nats://127\.0\.0\.1:[0-9]*"' "$PORTS_FILE" 2>/dev/null | tr -d '"' || true)
  if [[ -n "$NATS_URL" ]] && port_open "${NATS_URL##*:}"; then
    break
  fi
  NATS_URL=""
  if ! kill -0 "$NATS_PID" 2>/dev/null; then
    cat "$WORK_DIR/nats.log" >&2
    exit 1
  fi
  sleep 0.1
done
if [[ -z "$NATS_URL" ]]; then
  cat "$WORK_DIR/nats.log" >&2
  echo "embedded NATS did not become ready" >&2
  exit 1
fi

export MOOX_STRATEGY_TRADE_E2E_NATS_URL="$NATS_URL"
export MOOX_STRATEGY_TRADE_E2E_COORD_DIR="$WORK_DIR"

STRATEGY_TEST='TestExternalStrategyCommitPublishesLogicalAccountTarget'
TRADE_TEST='TestExternalLogicalAccountTargetIsConsumedIntoTradeStore'

(
  cd "$ROOT/modules/strategy"
  CGO_ENABLED=1 go test -c -tags=e2e_external -o "$WORK_DIR/strategy.test" ./test
)
(
  cd "$ROOT/modules/trade"
  CGO_ENABLED=1 go test -c -tags=e2e_external -o "$WORK_DIR/trade.test" ./test
)

# Trade 先建好策略控制的组合账户，Strategy 侧按启用时的只读核对（控制模式、市场）确认账户可用后再求值。
# 两个测试进程只共用隔离的本机 NATS 与这个临时协调目录，不共用数据库，也不手工构造事件。
"$WORK_DIR/trade.test" -test.v -test.timeout=60s -test.run="^${TRADE_TEST}$" \
  >"$WORK_DIR/trade-test.log" 2>&1 &
TRADE_PID=$!
for _ in $(seq 1 200); do
  if [[ -s "$WORK_DIR/trade-ready" ]]; then
    break
  fi
  if ! kill -0 "$TRADE_PID" 2>/dev/null; then
    cat "$WORK_DIR/trade-test.log" >&2
    exit 1
  fi
  sleep 0.1
done
if [[ ! -s "$WORK_DIR/trade-ready" ]]; then
  cat "$WORK_DIR/trade-test.log" >&2
  echo "Trade account/session did not become ready" >&2
  exit 1
fi
"$WORK_DIR/strategy.test" -test.v -test.timeout=30s -test.run="^${STRATEGY_TEST}$" \
  | tee "$WORK_DIR/strategy-test.log"
grep -Fq -- "--- PASS: ${STRATEGY_TEST}" "$WORK_DIR/strategy-test.log" || {
  echo "strategy external E2E target test did not run" >&2
  exit 1
}

trade_status=0
wait "$TRADE_PID" || trade_status=$?
TRADE_PID=""
cat "$WORK_DIR/trade-test.log"
if [[ "$trade_status" != 0 ]]; then
  exit "$trade_status"
fi
grep -Fq -- "--- PASS: ${TRADE_TEST}" "$WORK_DIR/trade-test.log" || {
  echo "trade external E2E target test did not run" >&2
  exit 1
}

echo "Strategy Handler -> NATS -> Trade session receipt -> Paper fill local E2E passed (upstream market data is a fixture)"
