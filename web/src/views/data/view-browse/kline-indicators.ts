export type KlineIndicatorPlacement = "main" | "sub";

export type KlineMainIndicatorId = "MA" | "EMA" | "BOLL";
export type KlineSubIndicatorId = "VOL" | "MACD" | "RSI" | "KDJ";
export type KlineIndicatorId = KlineMainIndicatorId | KlineSubIndicatorId;

export interface KlineIndicatorOption {
  id: KlineIndicatorId;
  label: string;
  placement: KlineIndicatorPlacement;
  calcParams?: readonly number[];
  defaultEnabled?: boolean;
  /** 是否计入副图数量上限（VOL 常驻默认且不占额外副图额度）。 */
  countsTowardSubLimit?: boolean;
  paneHeight?: number;
  paneMinHeight?: number;
}

export interface KlineIndicatorSelection {
  main: KlineMainIndicatorId[];
  sub: KlineSubIndicatorId[];
}

export interface StorageLike {
  getItem(key: string): string | null;
  setItem(key: string, value: string): void;
}

export interface PriceSample {
  open: number;
  high: number;
  low: number;
  close: number;
}

export interface VolumeSample {
  volume?: number;
}

/** 除 VOL 外最多同时开启的副图指标个数，避免主图被压扁。 */
export const MAX_EXTRA_SUB_INDICATORS = 2;

export const KLINE_INDICATOR_STORAGE_KEY = "moox:kline-indicators:v1";

export const KLINE_MAIN_INDICATORS: readonly (KlineIndicatorOption & { id: KlineMainIndicatorId; placement: "main" })[] = [
  { id: "MA", label: "MA", placement: "main", calcParams: [5, 10, 20, 60] },
  { id: "EMA", label: "EMA", placement: "main", calcParams: [12, 26] },
  { id: "BOLL", label: "BOLL", placement: "main", calcParams: [20, 2] }
];

export const KLINE_SUB_INDICATORS: readonly (KlineIndicatorOption & { id: KlineSubIndicatorId; placement: "sub" })[] = [
  {
    id: "VOL",
    label: "VOL",
    placement: "sub",
    defaultEnabled: true,
    countsTowardSubLimit: false,
    paneHeight: 112,
    paneMinHeight: 84
  },
  { id: "MACD", label: "MACD", placement: "sub", countsTowardSubLimit: true, paneHeight: 104, paneMinHeight: 80 },
  { id: "RSI", label: "RSI", placement: "sub", countsTowardSubLimit: true, paneHeight: 104, paneMinHeight: 80 },
  { id: "KDJ", label: "KDJ", placement: "sub", countsTowardSubLimit: true, paneHeight: 104, paneMinHeight: 80 }
];

export const KLINE_INDICATORS: readonly KlineIndicatorOption[] = [...KLINE_MAIN_INDICATORS, ...KLINE_SUB_INDICATORS];

const indicatorMap = new Map<string, KlineIndicatorOption>(KLINE_INDICATORS.map(item => [item.id, item]));
const mainIdSet = new Set<string>(KLINE_MAIN_INDICATORS.map(item => item.id));
const subIdSet = new Set<string>(KLINE_SUB_INDICATORS.map(item => item.id));

export function getIndicatorOption(id: KlineIndicatorId): KlineIndicatorOption {
  const option = indicatorMap.get(id);
  if (!option) throw new Error(`未知 K 线指标：${id}`);
  return option;
}

export function indicatorCreatePayload(id: KlineIndicatorId): { name: string; calcParams?: number[] } {
  const option = getIndicatorOption(id);
  return option.calcParams ? { name: option.id, calcParams: [...option.calcParams] } : { name: option.id };
}

export function defaultIndicatorSelection(): KlineIndicatorSelection {
  return {
    main: [],
    sub: KLINE_SUB_INDICATORS.filter(item => item.defaultEnabled).map(item => item.id)
  };
}

export function isMainIndicator(id: KlineIndicatorId): id is KlineMainIndicatorId {
  return mainIdSet.has(id);
}

export function extraSubIndicatorCount(sub: readonly KlineSubIndicatorId[]): number {
  let count = 0;
  for (const id of sub) {
    if (indicatorMap.get(id)?.countsTowardSubLimit) count += 1;
  }
  return count;
}

export function isIndicatorEnabled(selection: KlineIndicatorSelection, id: KlineIndicatorId): boolean {
  if (isMainIndicator(id)) return selection.main.includes(id);
  return selection.sub.includes(id);
}

export function canEnableIndicator(selection: KlineIndicatorSelection, id: KlineIndicatorId): boolean {
  if (isIndicatorEnabled(selection, id)) return true;
  if (isMainIndicator(id)) return true;
  const option = indicatorMap.get(id);
  if (!option?.countsTowardSubLimit) return true;
  return extraSubIndicatorCount(selection.sub) < MAX_EXTRA_SUB_INDICATORS;
}

export function indicatorDisabledReason(selection: KlineIndicatorSelection, id: KlineIndicatorId): string {
  if (canEnableIndicator(selection, id)) return "";
  return `除 VOL 外最多同时开启 ${MAX_EXTRA_SUB_INDICATORS} 个副图指标，请先关闭一个`;
}

export function normalizeIndicatorSelection(input: unknown): KlineIndicatorSelection {
  if (!input || typeof input !== "object" || Array.isArray(input)) return defaultIndicatorSelection();
  const raw = input as { main?: unknown; sub?: unknown };
  if (!Array.isArray(raw.main) && !Array.isArray(raw.sub)) return defaultIndicatorSelection();

  const defaults = defaultIndicatorSelection();
  const main: KlineMainIndicatorId[] = [];
  if (Array.isArray(raw.main)) {
    const seen = new Set<string>();
    for (const entry of raw.main) {
      if (typeof entry !== "string" || !mainIdSet.has(entry) || seen.has(entry)) continue;
      seen.add(entry);
      main.push(entry as KlineMainIndicatorId);
    }
  }

  const sub: KlineSubIndicatorId[] = [];
  if (Array.isArray(raw.sub)) {
    const seen = new Set<string>();
    let extraCount = 0;
    for (const entry of raw.sub) {
      if (typeof entry !== "string" || !subIdSet.has(entry) || seen.has(entry)) continue;
      const option = indicatorMap.get(entry);
      if (option?.countsTowardSubLimit) {
        if (extraCount >= MAX_EXTRA_SUB_INDICATORS) continue;
        extraCount += 1;
      }
      seen.add(entry);
      sub.push(entry as KlineSubIndicatorId);
    }
  } else {
    sub.push(...defaults.sub);
  }

  return { main, sub };
}

export function toggleIndicator(
  selection: KlineIndicatorSelection,
  id: KlineIndicatorId
): { next: KlineIndicatorSelection; enabled: boolean; blockedReason?: string } {
  if (isMainIndicator(id)) {
    const exists = selection.main.includes(id);
    const main = exists ? selection.main.filter(item => item !== id) : [...selection.main, id];
    return { next: { main, sub: [...selection.sub] }, enabled: !exists };
  }

  const exists = selection.sub.includes(id);
  if (exists) {
    return {
      next: { main: [...selection.main], sub: selection.sub.filter(item => item !== id) },
      enabled: false
    };
  }

  const blockedReason = indicatorDisabledReason(selection, id);
  if (blockedReason) {
    return { next: selection, enabled: false, blockedReason };
  }

  return {
    next: { main: [...selection.main], sub: [...selection.sub, id] },
    enabled: true
  };
}

/** 按当前开启的副图数量返回 K 线容器的最小高度（px），防止主图被副图压扁。 */
export function klineChartMinHeight(subCount: number): number {
  if (subCount >= 3) return 600;
  if (subCount === 2) return 520;
  return 420;
}

/** 按 K 线样本的小数位动态推断价格精度（2～8 位），兼顾 A 股常规价格可读性与低价币种精度。 */
export function inferPricePrecision(records: readonly PriceSample[]): number {
  let maxDecimals = 2;
  for (const record of records) {
    for (const value of [record.open, record.high, record.low, record.close]) {
      const abs = Math.abs(value);
      if (!Number.isFinite(abs) || abs === 0 || Number.isInteger(abs)) continue;
      if (abs < 1e-8) return 8;
      const fixed = abs.toFixed(8).replace(/0+$/, "");
      const dot = fixed.indexOf(".");
      if (dot >= 0) {
        const decimals = fixed.length - dot - 1;
        if (decimals > maxDecimals) maxDecimals = decimals;
      }
      if (maxDecimals >= 8) return 8;
    }
  }
  return maxDecimals;
}

/** 按 K 线样本的小数位动态推断成交量精度（0～6 位），兼顾 A 股整数成交量与高价币小额小数成交量。 */
export function inferVolumePrecision(records: readonly VolumeSample[]): number {
  let maxDecimals = 0;
  for (const record of records) {
    const value = record.volume;
    if (typeof value !== "number") continue;
    const abs = Math.abs(value);
    if (!Number.isFinite(abs) || abs === 0 || Number.isInteger(abs)) continue;
    if (abs < 1e-6) return 6;
    const fixed = abs.toFixed(6).replace(/0+$/, "");
    const dot = fixed.indexOf(".");
    if (dot >= 0) {
      const decimals = fixed.length - dot - 1;
      if (decimals > maxDecimals) maxDecimals = decimals;
    }
    if (maxDecimals >= 6) return 6;
  }
  return maxDecimals;
}

export function loadIndicatorSelection(storage?: Pick<StorageLike, "getItem"> | null): KlineIndicatorSelection {
  if (!storage) return defaultIndicatorSelection();
  try {
    const raw = storage.getItem(KLINE_INDICATOR_STORAGE_KEY);
    if (!raw) return defaultIndicatorSelection();
    return normalizeIndicatorSelection(JSON.parse(raw));
  } catch {
    return defaultIndicatorSelection();
  }
}

export function saveIndicatorSelection(selection: KlineIndicatorSelection, storage?: Pick<StorageLike, "setItem"> | null): void {
  if (!storage) return;
  try {
    storage.setItem(KLINE_INDICATOR_STORAGE_KEY, JSON.stringify(normalizeIndicatorSelection(selection)));
  } catch {
    // 隐私模式或存储配额不足时静默忽略，不影响当前弹窗使用。
  }
}
