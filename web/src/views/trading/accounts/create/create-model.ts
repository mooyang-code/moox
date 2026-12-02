import {
  AccountEnvironment,
  ControlMode,
  type CreateTradingAccountReq,
  type Exchange,
  type LiveConfig,
  type MarketType,
  type PaperConfig
} from "@/api/trade/types";
import { isTradeSessionNotReady } from "@/api/trade";
import type { Environment } from "@/components/trade-confirm/environment";
import { DEFAULT_ORDER_RETENTION_DAYS, orderRetentionError } from "../shared/order-retention";

export const createKinds: readonly { key: Environment; label: string; desc: string; open: boolean }[] = [
  { key: "paper", label: "模拟盘", desc: "用真实行情在本地撮合，不连交易所，不需要密钥。", open: true },
  { key: "testnet", label: "测试网", desc: "连交易所测试环境，用测试币验证下单流程。", open: true },
  { key: "prod", label: "生产环境", desc: "连交易所生产环境，用真实资金交易，选密钥后会先检测账户类型和权限。", open: true }
];

export interface CreateForm {
  step: 0 | 1 | 2 | 3;
  kind: Environment;
  exchange: Exchange;
  name: string;
  secretId: string;
  /** 生产环境：确认密钥没有提现权限 */
  ack: boolean;
  markets: MarketType[];
  settlementAsset: string;
  initialBalance: string;
  makerFeeRate: string;
  takerFeeRate: string;
  slippageBps: string;
  /** 模拟盘开通永续时的默认杠杆，1～20，建后不能改 */
  leverage: string;
  /** 订单保留天数，0 表示不清理 */
  orderRetentionDays: string;
  /** 费率被手工改过后，换市场不再覆盖 */
  feesEdited: boolean;
  join: "new" | "exist";
  logicalName: string;
  controlMode: typeof ControlMode.STRATEGY | typeof ControlMode.MANUAL;
  existingLogicalId: string;
  /** 实盘：加入组合时接管账户里已有的持仓和余额（例如抵扣手续费用的 BNB），不勾时账户里有资产就加不进去 */
  adoptExisting: boolean;
}

export const ASHARE: Exchange = "ashare";
export const HKEX: Exchange = "hkex";
export const USSTOCK: Exchange = "usstock";
export const STOCK: MarketType = "equity";

/**
 * 股票场所（A 股 ashare、港股 hkex、美股 usstock）：只开股票、按本币结算、只有模拟盘；模拟盘只有一个佣金比例，
 * 最低佣金、印花税等其余费用由后端按常量计算。新增股票场所在这里加一项。
 */
export interface StockExchange {
  exchange: Exchange;
  label: string;
  /** 结算资产和它的中文名 */
  settlement: string;
  currencyName: string;
  defaultBalance: string;
  defaultCommission: string;
  /** “开通的市场”下面的说明 */
  marketsExtra: string;
  /** 佣金输入框下面的费用说明 */
  feeHint: string;
  /** 选了实盘时的提示 */
  liveError: string;
}

export const stockExchanges: readonly StockExchange[] = [
  {
    exchange: ASHARE,
    label: "A 股",
    settlement: "CNY",
    currencyName: "人民币",
    defaultBalance: "50000000",
    defaultCommission: "0.00025",
    marketsExtra: "A 股只开股票，按人民币结算，整手买卖、当日买入次日可卖",
    feeHint: "佣金按成交额的比例收取，每笔最低 5 元；卖出另收 0.05% 印花税，买卖都收 0.001% 过户费。",
    liveError: "A 股实盘要通过 QMT 执行端下单，还没有接入"
  },
  {
    exchange: HKEX,
    label: "港股",
    settlement: "HKD",
    currencyName: "港元",
    defaultBalance: "10000000",
    defaultCommission: "0.0003",
    marketsExtra: "港股只开股票，按港元结算（不换算汇率），整手买卖（每手股数逐只不同）、当日买入可卖，没有涨跌停",
    feeHint:
      "佣金按成交额的比例收取，每笔最低 3 港元；买卖都另收 0.1% 印花税（向上取整到元）、0.00565% 交易费、0.0027% 和 0.00015% 两项交易征费、0.0042% 股份交收费。按 2026 年公开费率，模拟盘口径。",
    liveError: "港股只支持模拟盘，没有实盘下单通道"
  },
  {
    exchange: USSTOCK,
    label: "美股",
    settlement: "USD",
    currencyName: "美元",
    defaultBalance: "100000",
    defaultCommission: "0.0001",
    marketsExtra: "美股只开股票，按美元结算（不换算汇率），最少 1 股、当日买入可卖，没有涨跌停；只做常规时段，不含盘前盘后",
    feeHint:
      "佣金按成交额的比例收取，每笔最低 1 美元；卖出另收 SEC 费（成交额的百万分之 20.6，向上取整到分），不收 FINRA 交易活动费。模拟盘口径。",
    liveError: "美股只支持模拟盘，没有实盘下单通道"
  }
];

/** 表单选的场所是股票场所时返回它的参数，否则返回 undefined。 */
export function stockExchangeOf(form: Pick<CreateForm, "exchange">): StockExchange | undefined {
  return stockExchanges.find(stock => stock.exchange === form.exchange);
}

/** 默认费率：股票取场所的默认佣金（没指明场所时按 A 股）；只开现货和带永续的默认费率不同。 */
export function defaultFees(markets: readonly MarketType[], exchange: Exchange = ASHARE): { maker: string; taker: string } {
  if (markets.includes(STOCK)) {
    const commission = (stockExchangeOf({ exchange }) ?? stockExchanges[0]).defaultCommission;
    return { maker: commission, taker: commission };
  }
  const spotOnly = markets.length > 0 && markets.every(market => market === "spot");
  return spotOnly ? { maker: "0.001", taker: "0.001" } : { maker: "0.0002", taker: "0.0005" };
}

/**
 * 切换场所后重设和场所绑定的参数：股票场所市场固定为股票、按本币结算，用场所的默认初始资金和佣金
 * （A 股 5000 万元、0.025%；港股 1000 万港元、0.03%；美股 10 万美元、0.01%）；换回加密货币时恢复默认的永续、USDT 和费率。
 */
export function applyExchangeDefaults(form: CreateForm): void {
  const defaults = createDefaultForm(form.kind);
  const stock = stockExchangeOf(form);
  if (stock) {
    form.markets = [STOCK];
    form.settlementAsset = stock.settlement;
    form.initialBalance = stock.defaultBalance;
  } else if (form.markets.includes(STOCK)) {
    form.markets = defaults.markets;
    form.settlementAsset = defaults.settlementAsset;
    form.initialBalance = defaults.initialBalance;
  }
  const fees = defaultFees(form.markets, form.exchange);
  form.makerFeeRate = fees.maker;
  form.takerFeeRate = fees.taker;
  form.feesEdited = false;
}

export function createDefaultForm(kind: Environment = "paper"): CreateForm {
  const markets: MarketType[] = ["swap"];
  const fees = defaultFees(markets);
  return {
    step: 0,
    kind,
    exchange: "binance",
    name: "",
    secretId: "",
    ack: false,
    markets,
    settlementAsset: "USDT",
    initialBalance: "100000",
    makerFeeRate: fees.maker,
    takerFeeRate: fees.taker,
    slippageBps: "0",
    leverage: "1",
    orderRetentionDays: String(DEFAULT_ORDER_RETENTION_DAYS),
    feesEdited: false,
    join: "new",
    logicalName: "",
    controlMode: ControlMode.STRATEGY,
    existingLogicalId: "",
    adoptExisting: false
  };
}

/** 加密货币账户可开通的市场，按固定顺序。 */
const CRYPTO_MARKETS: readonly MarketType[] = ["spot", "swap"];

/**
 * 按检测出的可开通市场收窄勾选：实盘账户只能开通检测结果里有的市场。
 * available 是检测结果的可开通市场（spot、swap），为空表示没有限制（测试网跳过检测）；收窄后一个都不剩时取第一个可开通的市场。
 */
export function restrictMarkets(markets: readonly MarketType[], available: readonly string[]): MarketType[] {
  if (!available.length) return [...markets];
  const allowed = CRYPTO_MARKETS.filter(item => available.includes(item));
  const kept = markets.filter(item => allowed.includes(item));
  return kept.length || !allowed.length ? kept : [allowed[0]];
}

/** 市场勾选结果按现货、永续的固定顺序排列。 */
export function toggleMarket(markets: readonly MarketType[], market: MarketType, on: boolean): MarketType[] {
  const next = new Set(markets);
  if (on) next.add(market);
  else next.delete(market);
  return CRYPTO_MARKETS.filter(item => next.has(item));
}

const nonNegativeDecimal = /^(?:0|[1-9]\d*)(?:\.\d+)?$/;

export function stepTitles(kind: Environment): string[] {
  return ["类型", kind === "paper" ? "交易所" : "交易所与密钥", "市场与参数", "组合"];
}

/** 校验当前步骤，返回第一条错误；通过时返回空串。 */
export function validateStep(form: CreateForm, step: number): string {
  if (step === 0) {
    return createKinds.find(item => item.key === form.kind)?.open ? "" : "这个环境还没有开放";
  }
  if (step === 1) {
    const stock = stockExchangeOf(form);
    if (stock && form.kind !== "paper") return stock.liveError;
    if (!form.name.trim()) return "请输入账户名称";
    if (form.kind !== "paper" && !form.secretId) return "请选择交易所密钥";
    return "";
  }
  if (step === 2) {
    const stock = stockExchangeOf(form);
    if (stock) {
      if (form.markets.length !== 1 || form.markets[0] !== STOCK) return `${stock.label}只能开通股票市场`;
      if (form.settlementAsset.trim().toUpperCase() !== stock.settlement) {
        return `${stock.label}按${stock.currencyName}（${stock.settlement}）结算`;
      }
    } else if (form.markets.includes(STOCK)) {
      return `股票市场只能在${stockExchanges.map(stock => stock.label).join("、")}场所开通`;
    }
    if (!form.markets.length) return "至少开通一个市场";
    if (form.kind === "testnet" && form.exchange === "binance" && form.markets.length > 1)
      return "币安测试网一个账户只能开通一个市场";
    if (!form.settlementAsset.trim()) return "请输入结算资产";
    if (form.markets.includes("swap") && form.settlementAsset.trim().toUpperCase() !== "USDT") return "永续只支持 USDT 结算";
    if (form.kind === "paper") {
      if (!nonNegativeDecimal.test(form.initialBalance.trim()) || Number(form.initialBalance) <= 0) {
        return "初始资金必须大于 0";
      }
      for (const value of [form.makerFeeRate, form.takerFeeRate, form.slippageBps]) {
        if (!nonNegativeDecimal.test(value.trim())) return "费率和滑点必须是非负数字";
      }
      if (Number(form.slippageBps) >= 10000) return "滑点必须小于 10000 基点";
      if (form.markets.includes("swap")) {
        const leverage = Number(form.leverage.trim());
        if (!nonNegativeDecimal.test(form.leverage.trim()) || leverage < 1 || leverage > 20) return "杠杆要在 1～20 倍之间";
      }
      const retention = orderRetentionError(form.orderRetentionDays);
      if (retention) return retention;
    }
    if (form.kind === "prod" && !form.ack) return "请确认密钥没有提现权限";
    return "";
  }
  if (form.join === "exist" && !form.existingLogicalId) return "请选择要加入的组合";
  return "";
}

export function buildPaperRequest(form: CreateForm): CreateTradingAccountReq & { paper: PaperConfig } {
  const swap = form.markets.includes("swap");
  return {
    name: form.name.trim(),
    exchange: form.exchange,
    markets: [...form.markets],
    settlement_asset: form.settlementAsset.trim().toUpperCase(),
    margin_mode: swap ? "CROSS" : "",
    paper: {
      initial_balance: form.initialBalance.trim(),
      // 股票场所只有一个佣金比例：挂单、吃单相同
      maker_fee_rate: stockExchangeOf(form) ? form.takerFeeRate.trim() : form.makerFeeRate.trim(),
      taker_fee_rate: form.takerFeeRate.trim(),
      slippage_bps: form.slippageBps.trim(),
      // 只有开通永续时才有杠杆
      ...(swap ? { leverage: form.leverage.trim() } : {}),
      order_retention_days: Number(form.orderRetentionDays.trim())
    }
  };
}

export function buildLiveRequest(form: CreateForm): CreateTradingAccountReq & { live: LiveConfig } {
  return {
    name: form.name.trim(),
    exchange: form.exchange,
    markets: [...form.markets],
    settlement_asset: form.settlementAsset.trim().toUpperCase(),
    margin_mode: form.markets.includes("swap") ? "CROSS" : "",
    live: {
      environment: form.kind === "testnet" ? AccountEnvironment.TESTNET : AccountEnvironment.PRODUCTION,
      credential_secret_id: form.secretId
    }
  };
}

/**
 * 新建的实盘账户，运行时的会话要等周期检查才建起来：加入组合在这段时间里会返回 TRADE_SESSION_NOT_READY，
 * 只对这一种错误等几秒重试，其余错误原样抛出。
 */
export async function retryWhileSessionStarting<T>(
  call: () => Promise<T>,
  options: { attempts?: number; delayMs?: number; sleep?: (ms: number) => Promise<void> } = {}
): Promise<T> {
  const { attempts = 6, delayMs = 2000, sleep = ms => new Promise<void>(resolve => setTimeout(resolve, ms)) } = options;
  for (let attempt = 1; ; attempt++) {
    try {
      return await call();
    } catch (error) {
      if (!isTradeSessionNotReady(error) || attempt >= attempts) throw error;
      await sleep(delayMs);
    }
  }
}
