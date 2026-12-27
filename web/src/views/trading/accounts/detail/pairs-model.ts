import { PairState, type Pair } from "@/api/trade";
import { hasInt64 } from "@/utils/int64";
import { formatInstant } from "@/utils/time-zone";
import { fmtSigned } from "../shared/format";

type Tone = "ok" | "warn" | "bad" | "run" | "";

const states: Record<number, { text: string; tone: Tone }> = {
  [PairState.NORMAL]: { text: "正常", tone: "ok" },
  [PairState.OPENING]: { text: "还没建仓", tone: "run" },
  [PairState.UNBALANCED]: { text: "两腿不平", tone: "bad" },
  [PairState.COOLING]: { text: "已退回，暂不加仓", tone: "warn" },
  [PairState.SUSPENDED]: { text: "有一条腿停牌", tone: "warn" },
  [PairState.CLOSING]: { text: "平仓中", tone: "run" },
  [PairState.CLOSED]: { text: "已平仓", tone: "" }
};

/** 一对的状态：文字、颜色和补充说明（冷却到什么时候）。 */
export function pairStateView(pair: Pair, zone: string): { text: string; tone: Tone; hint: string } {
  const view = states[pair.state ?? PairState.UNKNOWN] ?? { text: "取不到报价", tone: "" as Tone };
  const cooling = pair.state === PairState.COOLING && hasInt64(pair.cooling_until);
  return { ...view, hint: cooling ? `到 ${formatInstant(pair.cooling_until, zone, "minute")}` : "" };
}

/** 比例：最多 3 位小数。 */
export function ratioText(value?: string): string {
  const ratio = Number(value);
  return value && Number.isFinite(ratio) ? String(Number(ratio.toFixed(3))) : "—";
}

/** 实际比例相对目标的偏差（带符号的小数）；算不出来时为 null。 */
export function ratioGap(pair: Pair): number | null {
  const target = Number(pair.target_ratio);
  const actual = Number(pair.actual_ratio);
  if (!pair.target_ratio || !pair.actual_ratio || !(target > 0) || !Number.isFinite(actual)) return null;
  return actual / target - 1;
}

/** 其他币种的手续费与算不全的原因合成一句。 */
export function pairNote(pair: Pair): string {
  const fees = (pair.other_fees ?? []).map(item => `${item.amount} ${item.asset}`);
  return [fees.length ? `另有手续费 ${fees.join("、")}，没有折算` : "", pair.note ?? ""].filter(Boolean).join("；");
}

/** 手续费按支出显示；没有手续费写 0.00，不写成 -0.00。 */
export function feeText(fee?: string): string {
  if (fee === undefined) return "—";
  return Number(fee) ? fmtSigned(-Number(fee)) : "0.00";
}
