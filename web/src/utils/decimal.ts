/** 把十进制字符串的小数点移动 places 位（正数向右），按字符串处理，不经过浮点数。 */
export function shiftDecimal(value: string, places: number): string {
  const [integer, fraction = ""] = value.split(".");
  let digits = integer + fraction;
  let point = integer.length + places;
  if (point <= 0) {
    digits = "0".repeat(1 - point) + digits;
    point = 1;
  }
  if (point > digits.length) digits += "0".repeat(point - digits.length);
  const head = digits.slice(0, point).replace(/^0+(?=\d)/, "");
  const tail = digits.slice(point).replace(/0+$/, "");
  return tail ? `${head}.${tail}` : head;
}

/** 小数比例（0.05）与百分数文字（5）互换：设置在后端存小数，页面上一律填百分数。不是规整小数的输入原样返回，由校验去拒绝。 */
export function ratioToPercent(ratio: string): string {
  return /^\d+(\.\d+)?$/.test(ratio.trim()) ? shiftDecimal(ratio.trim(), 2) : ratio;
}

export function percentToRatio(percent: string): string {
  return /^\d+(\.\d+)?$/.test(percent.trim()) ? shiftDecimal(percent.trim(), -2) : percent.trim();
}
