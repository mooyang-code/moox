#!/usr/bin/env bash
# 交易模块测试网冒烟：
#   1. 币安现货、币安合约测试网各挂一笔被动限价买单，走完提交、查询、私有流、同步、重启恢复和撤单清理；
#   2. 可选：若提供 MOOX_BINANCE_PM_SECRET_ID，则对币安统一账户执行只读 facts 与保证金率读数回归（不下单）；
#   3. OKX 模拟盘：一个 OKX 账户同时开通现货与永续（WholeAccount 单适配器、单条私有流），
#      走完永续最小单成交回报+持仓同步+保证金率读数+立即平仓（默认开启，可设 MOOX_OKX_TESTNET_EXERCISE_FILL=NO 关闭），
#      以及现货+永续双市场被动限价买单的提交、查询、单条私有流回报、同步、重启恢复与撤单清理。
# 会向测试网下真实订单，由用户或维护者执行。
#
# 要在部署了 trade 单元的主机上跑：冒烟工具按 trade 组件的配置找网关客户端的主机 ID 和主机签名私钥，
# 按 <配置目录>/../../host-gateway/config/app.yaml 找本机 host-gateway，再经它读交易所密钥。
#
# 必填环境变量：
#   MOOX_TRADE_TESTNET_CONFIRM=YES        确认允许向测试网下真实订单
#   MOOX_TRADE_TESTNET_CONFIG             已部署 trade 单元的配置文件（<单元目录>/config/app.yaml）；
#                                         仓库里的 modules/trade/config/app.yaml 没有主机 ID，不能用
#   MOOX_BINANCE_TESTNET_SECRET_ID        币安现货测试网密钥的 Secret ID
#   MOOX_BINANCE_TESTNET_SWAP_SECRET_ID   币安合约测试网密钥的 Secret ID
#   MOOX_OKX_TESTNET_SECRET_ID            OKX 模拟盘密钥的 Secret ID（单账户同时开通现货与永续）
# 可选环境变量：
#   MOOX_TRADE_TESTNET_BINARY             预编译好的 testnet-smoke 二进制路径；设置且可执行时跳过本地 go build
#   MOOX_BINANCE_PM_SECRET_ID             币安统一账户只读密钥的 Secret ID（设置时追加统一账户 facts 回归，不下单）
#   MOOX_OKX_TESTNET_EXERCISE_FILL        默认 YES：在 OKX 模拟盘永续执行最小单成交+平仓以验证成交回报、持仓同步和保证金率读数；设 NO 可跳过
#   MOOX_TRADE_TESTNET_MAX_NOTIONAL       现货测试单名义金额上限（按参考价算，默认 20）
#   MOOX_TRADE_TESTNET_SWAP_MAX_NOTIONAL  合约测试单名义金额上限（默认 250；币安 BTCUSDT 合约最小名义金额约 100）
#   MOOX_BINANCE_TESTNET_SYMBOL、MOOX_BINANCE_TESTNET_SWAP_SYMBOL、
#   MOOX_OKX_TESTNET_SYMBOL、MOOX_OKX_TESTNET_SWAP_SYMBOL  各市场的测试标的（交易所原生代码）
# 缺前置条件时输出 SKIP，以退出码 2 结束。
set -euo pipefail

skip() {
  echo "trade testnet smoke: SKIP $*" >&2
  exit 2
}

[[ "${MOOX_TRADE_TESTNET_CONFIRM:-}" == "YES" ]] ||
  skip "set MOOX_TRADE_TESTNET_CONFIRM=YES to permit real Testnet orders"
# 币安现货和合约测试网是两套域名和两把密钥：现货、合约各用各的测试网账户。
# OKX 模拟盘的一把密钥在单个 WholeAccount 适配器与单条私有流上同时开通现货和永续。
[[ -n "${MOOX_BINANCE_TESTNET_SECRET_ID:-}" ]] ||
  skip "MOOX_BINANCE_TESTNET_SECRET_ID is required (Binance spot testnet key)"
[[ -n "${MOOX_BINANCE_TESTNET_SWAP_SECRET_ID:-}" ]] ||
  skip "MOOX_BINANCE_TESTNET_SWAP_SECRET_ID is required (Binance futures testnet key)"
[[ -n "${MOOX_OKX_TESTNET_SECRET_ID:-}" ]] ||
  skip "MOOX_OKX_TESTNET_SECRET_ID is required"
[[ -n "${MOOX_TRADE_TESTNET_CONFIG:-}" ]] ||
  skip "未设置 MOOX_TRADE_TESTNET_CONFIG：请指向已部署 trade 单元的配置文件（<单元目录>/config/app.yaml）"
[[ -f "$MOOX_TRADE_TESTNET_CONFIG" ]] ||
  skip "MOOX_TRADE_TESTNET_CONFIG 指向的文件不存在：$MOOX_TRADE_TESTNET_CONFIG"

script_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
repo_root=$(cd "$script_dir/../../.." && pwd)
work_dir=$(mktemp -d "${TMPDIR:-/tmp}/moox-trade-testnet.XXXXXX")
completed=0

cleanup() {
  if [[ "$completed" == "1" ]]; then
    rm -rf "$work_dir"
  else
    echo "trade testnet smoke: retained recovery files at $work_dir" >&2
  fi
}
trap cleanup EXIT INT TERM

if [[ -n "${MOOX_TRADE_TESTNET_BINARY:-}" ]]; then
  [[ -x "$MOOX_TRADE_TESTNET_BINARY" ]] ||
    skip "MOOX_TRADE_TESTNET_BINARY 不可执行：$MOOX_TRADE_TESTNET_BINARY"
  binary="$MOOX_TRADE_TESTNET_BINARY"
else
  binary="$work_dir/testnet-smoke"
  (
    cd "$repo_root"
    go build -o "$binary" ./modules/trade/cmd/testnet-smoke
  )
fi

spot_max_notional=${MOOX_TRADE_TESTNET_MAX_NOTIONAL:-20}
# 合约最小名义金额比现货高得多（币安 BTCUSDT 合约约 100），单独给上限。
swap_max_notional=${MOOX_TRADE_TESTNET_SWAP_MAX_NOTIONAL:-250}
config=$MOOX_TRADE_TESTNET_CONFIG
# 配置里的库路径一般是相对单元目录的，网关客户端把目录缓存放在库目录下：指到临时目录，
# 不在当前目录建 data、也不碰线上 trade 的缓存。冒烟自己的库由 --database 指定，不受影响。
export MOOX_TRADE_DB_PATH="$work_dir/gateway/trade.db"

run_exchange() {
  local exchange_name=$1
  local market=$2
  local secret_id=$3
  local symbol=$4
  local max_notional=$spot_max_notional
  if [[ "$market" == "swap" ]]; then
    max_notional=$swap_max_notional
  fi
  local lower
  lower=$(printf '%s-%s' "$exchange_name" "$market" | tr '[:upper:]' '[:lower:]')
  local database="$work_dir/${lower}.db"
  local state="$work_dir/${lower}.json"
  local common=(
    --exchange "$exchange_name"
    --market "$market"
    --secret-id "$secret_id"
    --database "$database"
    --state "$state"
    --config "$config"
    --exchange-symbol "$symbol"
    --max-notional "$max_notional"
  )

  if ! "$binary" --phase submit "${common[@]}"; then
    if [[ -s "$state" ]]; then
      "$binary" --phase recover "${common[@]}" || true
    fi
    return 1
  fi
  if ! "$binary" --phase recover "${common[@]}"; then
    echo "trade testnet smoke: ${exchange_name} ${market} cleanup failed; state retained at ${state}" >&2
    return 1
  fi
}

run_okx_whole_account() {
  local secret_id=$1
  local spot_symbol=$2
  local swap_symbol=$3
  local database="$work_dir/okx.db"
  local state="$work_dir/okx-both.json"
  local common=(
    --exchange okx
    --market both
    --secret-id "$secret_id"
    --database "$database"
    --state "$state"
    --config "$config"
    --exchange-symbol "$spot_symbol"
    --swap-exchange-symbol "$swap_symbol"
    --max-notional "$spot_max_notional"
    --swap-max-notional "$swap_max_notional"
  )
  local submit_extra=()
  if [[ "${MOOX_OKX_TESTNET_EXERCISE_FILL:-YES}" != "NO" ]]; then
    submit_extra+=(--exercise-fill)
  fi

  if ! "$binary" --phase submit "${common[@]}" "${submit_extra[@]}"; then
    if [[ -s "$state" ]]; then
      "$binary" --phase recover "${common[@]}" || true
    fi
    return 1
  fi
  if ! "$binary" --phase recover "${common[@]}"; then
    echo "trade testnet smoke: okx both cleanup failed; state retained at ${state}" >&2
    return 1
  fi
}

binance_symbol=${MOOX_BINANCE_TESTNET_SYMBOL:-BTCUSDT}
binance_swap_symbol=${MOOX_BINANCE_TESTNET_SWAP_SYMBOL:-BTCUSDT}
okx_symbol=${MOOX_OKX_TESTNET_SYMBOL:-BTC-USDT}
okx_swap_symbol=${MOOX_OKX_TESTNET_SWAP_SYMBOL:-BTC-USDT-SWAP}
[[ "$binance_symbol" =~ ^[A-Z0-9]+$ ]] ||
  skip "MOOX_BINANCE_TESTNET_SYMBOL must be an uppercase native symbol"
[[ "$binance_swap_symbol" =~ ^[A-Z0-9]+$ ]] ||
  skip "MOOX_BINANCE_TESTNET_SWAP_SYMBOL must be an uppercase native symbol"
[[ "$okx_symbol" =~ ^[A-Z0-9-]+$ ]] ||
  skip "MOOX_OKX_TESTNET_SYMBOL must be an uppercase native symbol"
[[ "$okx_swap_symbol" =~ ^[A-Z0-9-]+$ ]] ||
  skip "MOOX_OKX_TESTNET_SWAP_SYMBOL must be an uppercase native symbol"

run_exchange binance spot "$MOOX_BINANCE_TESTNET_SECRET_ID" "$binance_symbol"
echo "BINANCE PASS submit/query/stream/sync/restart/cleanup"
run_exchange binance swap "$MOOX_BINANCE_TESTNET_SWAP_SECRET_ID" "$binance_swap_symbol"
echo "BINANCE SWAP PASS submit/query/stream/sync/restart/cleanup"
if [[ -n "${MOOX_BINANCE_PM_SECRET_ID:-}" ]]; then
  "$binary" --phase facts \
    --exchange binance \
    --environment PRODUCTION \
    --account-mode BINANCE_PORTFOLIO_MARGIN \
    --market both \
    --secret-id "$MOOX_BINANCE_PM_SECRET_ID" \
    --config "$config" \
    --exchange-symbol "$binance_symbol" \
    --swap-exchange-symbol "$binance_swap_symbol"
  echo "BINANCE PM PASS facts/margin"
fi
run_okx_whole_account "$MOOX_OKX_TESTNET_SECRET_ID" "$okx_symbol" "$okx_swap_symbol"
echo "OKX PASS whole-account/spot+swap/stream/fill/position/margin/restart/cleanup"
completed=1
