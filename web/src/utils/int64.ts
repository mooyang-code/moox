/**
 * int64 字段在响应里是数字字符串，未设置时是 "0"（见 src/api/http.ts 开头的约定），
 * 字符串 "0" 是真值，不能直接拿来判断“有没有值”。凡是语义为“非零”的判断都用这里的函数。
 */
export function hasInt64(raw?: string | number | null): boolean {
  return Number(raw) > 0;
}
