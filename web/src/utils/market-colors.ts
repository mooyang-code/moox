/**
 * 涨、赚、多、买 与 跌、亏、空、卖 两个颜色，全站只用这里的：A 股、港股红涨绿跌，加密货币、美股绿涨红跌，跟着当前空间的市场走。
 * 样式里写 rgb(var(--moox-up))、rgb(var(--moox-down))（定义在 style/index.scss），图表这类只收颜色值的地方用 marketColors()。
 * 成功、失败、告警这类状态色固定绿、橙、红，不用它们。
 */
const GREEN = "#00b42a";
const RED = "#f53f3f";

let redUp = false;

/** 切换空间时由 App 调用；market 是空间登记的市场（CN、HK、US、crypto）。 */
export function applyMarketColors(market: string | undefined) {
  redUp = ["CN", "HK"].includes((market || "").toUpperCase());
  document.body.classList.toggle("moox-red-up", redUp);
}

export function marketColors(): { up: string; down: string } {
  return redUp ? { up: RED, down: GREEN } : { up: GREEN, down: RED };
}
