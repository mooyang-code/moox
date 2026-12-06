/**
 * 非交易所密钥的额外配置校验：留空表示没有（保存为 {}）；填写时必须是一个 JSON 对象，不能是数组、字符串、数字或 null。
 * 返回要提示的错误，合法时返回空串。后端按同样的规则拒绝。
 */
export function extraConfigError(text: string): string {
  if (!text.trim()) return "";
  let value: unknown;
  try {
    value = JSON.parse(text);
  } catch {
    return "额外配置不是有效的 JSON 格式";
  }
  if (value === null || typeof value !== "object" || Array.isArray(value)) {
    return '额外配置必须是 JSON 对象，例如 {"region": "ap-guangzhou"}';
  }
  return "";
}
