# OKX 私有接口样例

- `account_push.json`：官方文档 WebSocket account 频道的推送样例原文（https://www.okx.com/docs-v5/en/ ，2026-11-03 抓取），去掉了文档里的行内注释。
- orders、positions 推送还没有样例，跑测试网冒烟（`modules/trade/cmd/testnet-smoke`，入口 `modules/trade/scripts/testnet-smoke.sh`）时录到原文后补充；REST 样例见下面“REST 接口样例”一节，取自官方文档。

## 账户配置样例

- `account_config.json`：`GET /api/v5/account/config` 的官方响应样例原文（https://www.okx.com/docs-v5/en/ ，2026-11-06 抓取）。这份官方样例本身带 `perm=read_only,withdraw,trade` 和 `posMode=long_short_mode`，所以同时覆盖“有提现权限”和“双向持仓”两个阻断项；检测测试里的“正常”“acctLv=1”等情况由这份样例改写 `perm`、`posMode`、`acctLv` 得到，只改这三个字段。
- 未核对：OKX 鉴权类错误码（50100～50114）沿用 `classifyOKXCode` 里已有的集合；官方错误码表不在文档页的同一份 HTML 里，没有逐字核对。50110（IP 不在密钥白名单）按鉴权类处理，也未逐字核对。50112（与时间戳有关）在密钥检测里不当作“密钥被拒绝”，和 50102（时间戳过期）一样按“没有结论”处理，避免海外机时钟偏差时误判并暂停组合；它们的官方说明未逐字核对。

## REST 接口样例（2026-11-06 抓取，均为官方文档页 https://www.okx.com/docs-v5/en/ 的响应样例原文）

- `order_place.json`（POST /api/v5/trade/order）、`order_cancel.json`（POST /api/v5/trade/cancel-order）、`order_details.json`（GET /api/v5/trade/order）、`order_list.json`（GET /api/v5/trade/orders-pending）、`fills.json`（GET /api/v5/trade/fills-history）、`account_balance.json`（GET /api/v5/account/balance）、`account_positions.json`（GET /api/v5/account/positions）、`account_set_leverage.json`（POST /api/v5/account/set-leverage）。
- 核对结论：
  - 余额数量取 `details[].cashBal`（官方定义 Cash balance，不含未实现盈亏），`eq` 是币种权益，含未实现盈亏，不能当数量。
  - 未实现盈亏取 `details[].upl`（官方定义：该币种所有保证金与衍生品持仓的未实现盈亏之和）；账户级 `upl` 是折算 USD 的全账户值，不用。结算币是 USDT 的永续账户里，`details[USDT].upl` 等于永续持仓 `upl` 之和。
  - 官方文档 `GET /api/v5/account/balance` 与 WebSocket `account` 频道各账户模式（`acctLv`，2026-12-01 抓取 `https://www.okx.com/docs-v5/en/` 适用性表逐项核实）：
    - `acctLv=1`（Spot mode 现货模式）：不能开永续（检测阻断）；开启现货借币时顶层有 `adjEq`/`imr`/`mmr`/`mgnRatio`，`details[]` 无 `imr`/`mmr`/`mgnRatio`。
    - `acctLv=2`（Futures mode 合约/单币种保证金模式）：顶层 `adjEq`/`availEq`/`imr`/`mmr`/`mgnRatio` 恒为空串 `""`，跨币种不能互相抵押；单币种全仓保证金指标出现在 `details[结算币]` 的 `eq`、`isoEq`、`imr`、`mmr`、`mgnRatio`（有全仓持仓时返回）。有效全仓权益取 `details[结算币].eq - details[结算币].isoEq`，绝不用全账户 `totalEq`。
    - `acctLv=3`（Multi-currency margin 跨币种保证金模式）与 `acctLv=4`（Portfolio margin 组合保证金模式）：顶层返回按抵押率打折后的 `adjEq`（USD）以及 `imr`、`mmr`、`mgnRatio`（`mgnRatio = adjEq / mmr` 等价口径，≤ 1.0 触发强平）；`details[]` 里的 `imr`/`mmr`/`mgnRatio` 恒为空串 `""`。有效保证金权益取顶层 `adjEq` 记入 `ExchangeEquity`，绝不用未打折的 `totalEq`。
    - `account_balance_acct_lv2.json`、`account_balance_acct_lv3.json`、`account_balance_acct_lv4.json`：按上述官方文档字段适用性表与 `account_balance.json` 响应结构构造的三档模式样例（待后续具备 OKX 模拟盘密钥实测条件时补充真机录制原文）。
  - 官方持仓样例是 MARGIN 逐仓的，持仓测试把 `instType`、`instId`、`mgnMode` 改成永续全仓，其余字段原样。
- 未核对：官方样例没有永续（SWAP）的下单、持仓原文，永续字段按同一接口的字段说明与上面的改写样例核对；OKX 已切换为 `WholeAccount` 单适配器，同时开通现货与永续时复用一条私有 WS 连接，同时订阅 `account` + `orders(SPOT/SWAP)` + `positions(SWAP)`，并按 `(channel, instType)` 匹配订阅确认。
