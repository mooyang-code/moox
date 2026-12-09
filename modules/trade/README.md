# moox-trade

交易执行与交易事实：交易账户、组合（逻辑账户）、目标收敛下单、订单成交持仓、权益与资金流水、人工干预和模拟盘。实盘与测试网接币安（现货、U 本位永续、统一账户）和 OKX；A 股、港股、美股目前只有模拟盘（行情取腾讯快照，由 Trade 自己撮合）。

设计文档：[交易](../../docs/模块/交易.md)

## 构建与测试

```bash
./scripts/build/build.sh trade
go test -count=1 ./modules/trade/...
```

## 配置

`config/app.yaml`（数据库、`gateway_client`、EventBus、`runtime.live_trading_enabled`：不打开时不向生产环境下单，测试网与账户同步不受影响；`runtime.balance_difference_threshold`：余额同步时本地与交易所余额允许的最大相对差异，默认 0.05；`portfolio.drawdown_warning_threshold`：回撤标记阈值，默认 0.15；`portfolio.concentration_warning_threshold`：集中度标记阈值，默认 0.30）、`config/trpc_go.yaml`；环境变量 `MOOX_TRADE_LIVE_TRADING_ENABLED`、`MOOX_TRADE_DB_PATH` 会覆盖配置文件里的同名项；schema 在 `schema/`。交易所接口说明见 [docs/exchange-apis.md](docs/exchange-apis.md)。

交易所密钥按 ID 经进程共享的签名网关客户端读取，caller 固定为 `trade`；`gateway_client` 配置使用本机的主机签名私钥（`secrets/host.key`，本机组件共用）。配置文件必须存在，并严格拒绝未知字段、重复键及额外 YAML 文档。工作循环退出后释放客户端和数据库。本模块无需 CGO，只有服务一个二进制（没有模块自己的 CLI，操作走 `moox-cli trade`），在本机编译或交叉编译；`cmd/testnet-smoke` 是测试网冒烟工具，用 `scripts/testnet-smoke.sh` 运行，会向测试网下真实订单。

TradeConsole 使用 loopback 原生 tRPC 11200（健康端口 11210），空间标识来自网关透传的原生元数据。控制台和 Strategy 使用同一规范服务名，服务目录按方法的调用名单隔离账户授权与交易操作。
